"""Async OpenAI SDK wrapper with DeepSeek thinking, fallback key rotation, and Ark Vision chain."""
from __future__ import annotations

import asyncio
import inspect
import json
import logging
import time
from collections.abc import AsyncIterable, Awaitable, Callable
from contextlib import AsyncExitStack
from dataclasses import dataclass, field
from typing import Any, TypedDict

import httpx
from openai import APIConnectionError, APIStatusError, APITimeoutError, AsyncOpenAI, OpenAIError

from app.clients import _LazyResource
from app.config import AppConfig

logger = logging.getLogger("omnidesk.clients.llm")


@dataclass(slots=True)
class ToolCallSpec:
    """Normalized OpenAI tool call parsed from complete or SSE-streamed chunks."""

    id: str
    name: str
    arguments: str
    type: str = "function"


@dataclass(slots=True)
class ChatStreamPiece:
    """Incremental delta emitted during an LLM streaming call."""

    text_delta: str = ""
    reasoning_delta: str = ""
    cumulative_text: str = ""
    cumulative_reasoning: str = ""
    finish_reason: str = ""


@dataclass(slots=True)
class ChatTurnOutcome:
    """Completed or aborted outcome of a single LLM chat turn."""

    ok: bool
    text: str = ""
    reasoning: str = ""
    tool_calls: list[ToolCallSpec] = field(default_factory=list)
    finish_reason: str = ""
    error_code: str = ""
    candidate_name: str = ""


def _read(obj: object, key: str) -> Any:
    """The SDK returns models, while OpenAI-compatible endpoints can supply dict extensions."""
    return obj.get(key) if isinstance(obj, dict) else getattr(obj, key, None)


def _text(obj: object, key: str) -> str:
    value = _read(obj, key)
    return value if isinstance(value, str) else ""


def _reasoning(obj: object) -> str:
    for source in (obj, _read(obj, "model_extra")):
        value = _text(source, "reasoning_content") or _text(source, "reasoningContent")
        if value:
            return value
    return ""


def _choice(response: object) -> object | None:
    choices = _read(response, "choices")
    return choices[0] if choices else None


class ToolCallAccumulator:
    """Join interleaved function deltas by provider index or explicit call id."""

    def __init__(self) -> None:
        self._slots: dict[int, ToolCallSpec] = {}
        self._by_id: dict[str, ToolCallSpec] = {}

    @property
    def has_any(self) -> bool:
        return bool(self._slots)

    def absorb(self, raw_tool_calls: Any) -> None:
        for pos, call in enumerate(raw_tool_calls or ()):
            if call is None:
                continue
            index = _read(call, "index")
            call_id = _text(call, "id")
            function = _read(call, "function")
            name = _text(function, "name")
            arguments = _text(function, "arguments")
            slot = self._by_id.get(call_id)
            if slot is None:
                if not isinstance(index, int):
                    if call_id or name:
                        index = max(self._slots, default=-1) + 1
                    elif len(raw_tool_calls) == 1 and self._slots:
                        index = next(reversed(self._slots))
                    else:
                        index = pos
                if index not in self._slots:
                    self._slots[index] = ToolCallSpec("", "", "", _text(call, "type") or "function")
                slot = self._slots[index]
            if call_id:
                slot.id = call_id
                self._by_id[call_id] = slot
            if name and not slot.name:
                slot.name = name
            # Some endpoints repeat cumulative arguments instead of sending deltas.
            if arguments.startswith(slot.arguments) and len(arguments) > len(slot.arguments):
                slot.arguments = arguments
            elif arguments != slot.arguments or not arguments.strip().endswith("}"):
                slot.arguments += arguments

    def finish(self) -> list[ToolCallSpec]:
        return [
            ToolCallSpec(slot.id or f"call_{idx + 1}", slot.name.strip(), slot.arguments.strip() or "{}", slot.type)
            for idx, slot in sorted(self._slots.items()) if slot.name.strip()
        ]


@dataclass(slots=True)
class _ChatCandidate:
    name: str
    model: str
    timeout: float
    client: _LazyResource[AsyncOpenAI]
    cooldown_until: float = 0.0


class _Options(TypedDict, total=False):
    messages: list[dict[str, Any]]
    temperature: float
    max_tokens: int
    tools: list[dict[str, Any]]
    response_format: dict[str, Any]
    extra_body: dict[str, dict[str, str]]
    stream: bool


def _options(
    messages: list[dict[str, Any]], temperature: float, max_tokens: int | None,
    tools: list[dict[str, Any]] | None, thinking: bool | None,
) -> _Options:
    kwargs: _Options = {"messages": messages, "temperature": temperature}
    if max_tokens and max_tokens > 0:
        kwargs["max_tokens"] = max_tokens
    if tools:
        kwargs["tools"] = tools
    if thinking is not None:
        kwargs["extra_body"] = {"thinking": {"type": "enabled" if thinking else "disabled"}}
    return kwargs


@dataclass(slots=True)
class _StreamState:
    text: str = ""
    reasoning: str = ""
    finish: str = ""
    calls: ToolCallAccumulator = field(default_factory=ToolCallAccumulator)

    @property
    def started(self) -> bool:
        return bool(self.text or self.reasoning or self.calls.has_any)

    def consume(self, chunk: object, allow_tools: bool) -> ChatStreamPiece | None:
        choice = _choice(chunk)
        self.finish = _text(choice, "finish_reason").strip().upper() or self.finish
        delta = _read(choice, "delta")
        if allow_tools:
            self.calls.absorb(_read(delta, "tool_calls"))
        text, reasoning = _text(delta, "content"), _reasoning(delta)
        if not (text or reasoning):
            return None
        if reasoning.startswith(self.reasoning):
            reasoning = reasoning[len(self.reasoning):]
        self.text += text
        self.reasoning += reasoning
        return ChatStreamPiece(text, reasoning, self.text, self.reasoning, self.finish)

    def result(self) -> ChatTurnOutcome:
        calls = self.calls.finish()
        complete = self.finish in {"STOP", "END_TURN"}
        if self.calls.has_any:
            complete = bool(calls) and (complete or self.finish in {"TOOL_CALLS", "FUNCTION_CALL"})
        elif self.finish == "LENGTH":
            complete = bool(self.text.strip())
        if not complete:
            return ChatTurnOutcome(False, error_code="STREAM_INTERRUPTED", finish_reason=self.finish)
        return ChatTurnOutcome(True, self.text, self.reasoning, calls, self.finish)


def _completion(response: object) -> ChatTurnOutcome:
    choice = _choice(response)
    message = _read(choice, "message")
    if message is None:
        return ChatTurnOutcome(False, error_code="EMPTY_RESPONSE")
    calls = ToolCallAccumulator()
    calls.absorb(_read(message, "tool_calls"))
    return ChatTurnOutcome(
        ok=True, text=_text(message, "content"), reasoning=_reasoning(message),
        tool_calls=calls.finish(), finish_reason=_text(choice, "finish_reason").upper() or "STOP",
    )


_MODEL_ERRORS = (OpenAIError, httpx.HTTPError, OSError, json.JSONDecodeError)
_TIMEOUTS = (TimeoutError, APITimeoutError, httpx.TimeoutException)
_OnPiece = Callable[[ChatStreamPiece], Awaitable[None] | None]


async def _close(resource: object) -> None:
    close = getattr(resource, "aclose", None) or getattr(resource, "close", None)
    if callable(close):
        result = close()
        if inspect.isawaitable(result):
            await result


async def _consume_stream(
    stream: AsyncIterable[object], state: _StreamState, on_piece: _OnPiece | None,
    allow_tools: bool, stop_after: int,
) -> ChatTurnOutcome:
    try:
        async for chunk in stream:
            piece = state.consume(chunk, allow_tools)
            if piece is not None and on_piece is not None:
                result = on_piece(piece)
                if inspect.isawaitable(result):
                    await result
            if stop_after > 0 and not state.calls.has_any and len(state.text) >= stop_after:
                return ChatTurnOutcome(True, "READY", state.reasoning, finish_reason="PLANNING_EARLY_STOP")
        return state.result()
    finally:
        try:
            await _close(stream)
        except _MODEL_ERRORS as exc:
            logger.warning("LLM stream cleanup failed", extra={"error_type": type(exc).__name__})


class LLMClient:
    """Production async LLM client with primary+fallback key rotation and Volcengine Ark Vision."""

    def __init__(
        self,
        config: AppConfig,
        *,
        client_factory: Callable[[str, str, float], Any] | None = None,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self.config = config
        self._clock = clock
        self._cooldown_seconds = max(0.0, config.llm_fallback_cooldown_seconds)

        def resource(key: str, url: str, timeout: float) -> _LazyResource[AsyncOpenAI]:
            def create() -> AsyncOpenAI:
                if client_factory is not None:
                    return client_factory(key, url, timeout)
                return AsyncOpenAI(api_key=key, base_url=url, timeout=timeout, max_retries=0)

            return _LazyResource(create, _close)

        keys = config.llm_fallback_api_keys if config.llm_fallback_enabled else []
        self._candidate_count = 1 + len(keys)
        self._candidates: list[_ChatCandidate] = []
        if config.llm_api_key:
            self._candidates.append(_ChatCandidate(
                "deepseek-primary", config.llm_model, config.llm_timeout_seconds,
                resource(config.llm_api_key, config.llm_base_url, config.llm_timeout_seconds),
            ))
        for idx, key in enumerate(keys, 1):
            if key:
                self._candidates.append(_ChatCandidate(
                    f"fallback-{idx}", config.llm_fallback_model, config.llm_fallback_timeout_seconds,
                    resource(key, config.llm_fallback_base_url, config.llm_fallback_timeout_seconds),
                ))
        self._vision_models = [m.strip() for m in config.vision_llm_models if m.strip()]
        self._vision_client = (
            resource(config.vision_llm_api_key, config.vision_llm_base_url, config.vision_llm_timeout_seconds)
            if config.vision_llm_api_key and self._vision_models else None
        )

    @property
    def candidate_count(self) -> int:
        return self._candidate_count

    @property
    def is_chat_configured(self) -> bool:
        return bool(self._candidates)

    @property
    def is_vision_configured(self) -> bool:
        return self._vision_client is not None

    async def close(self) -> None:
        async with AsyncExitStack() as stack:
            for candidate in self._candidates:
                stack.push_async_callback(candidate.client.close)
            if self._vision_client is not None:
                stack.push_async_callback(self._vision_client.close)

    async def _chat(
        self, options: _Options, timeout: float | None,
        on_piece: _OnPiece | None = None, stop_after: int = 0,
    ) -> ChatTurnOutcome:
        """Do not replay a request after any reasoning, text or tool delta."""
        now = self._clock()
        ordered = sorted(self._candidates, key=lambda candidate: candidate.cooldown_until > now)
        outcome = ChatTurnOutcome(False, error_code="MODEL_UNCONFIGURED")
        for candidate in ordered:
            state = _StreamState()
            client = await candidate.client.get()
            observed_cooldown = candidate.cooldown_until
            try:
                async with asyncio.timeout(timeout or candidate.timeout):
                    response = await client.chat.completions.create(model=candidate.model, **options)
                    if options.get("stream"):
                        outcome = await _consume_stream(response, state, on_piece, bool(options.get("tools")), stop_after)
                    else:
                        outcome = _completion(response)
            except _MODEL_ERRORS as exc:
                code = "STREAM_INTERRUPTED" if state.started else "MODEL_ERROR"
                outcome = ChatTurnOutcome(False, error_code="MODEL_TIMEOUT" if isinstance(exc, _TIMEOUTS) else code)
            outcome.candidate_name = candidate.name
            if outcome.ok:
                if candidate.cooldown_until == observed_cooldown:
                    candidate.cooldown_until = 0.0
                return outcome
            candidate.cooldown_until = self._clock() + self._cooldown_seconds
            logger.warning("Chat request failed", extra={
                "candidate": candidate.name, "error_code": outcome.error_code, "started": state.started,
            })
            if state.started:
                break
        return outcome

    async def complete_chat(
        self,
        messages: list[dict[str, Any]],
        *,
        temperature: float = 0.1,
        max_tokens: int | None = None,
        tools: list[dict[str, Any]] | None = None,
        enable_thinking: bool | None = False,
        response_format: dict[str, Any] | None = None,
        timeout: float | None = None,
    ) -> ChatTurnOutcome:
        options = _options(messages, temperature, max_tokens, tools, enable_thinking)
        if response_format:
            options["response_format"] = response_format
        return await self._chat(options, timeout)

    async def stream_turn(
        self,
        messages: list[dict[str, Any]],
        *,
        temperature: float = 0.3,
        max_tokens: int | None = None,
        tools: list[dict[str, Any]] | None = None,
        enable_thinking: bool | None = None,
        early_stop_plain_chars: int = 0,
        timeout: float | None = None,
        on_piece: Callable[[ChatStreamPiece], Awaitable[None] | None] | None = None,
    ) -> ChatTurnOutcome:
        options = _options(messages, temperature, max_tokens, tools, enable_thinking)
        options["stream"] = True
        return await self._chat(options, timeout, on_piece, early_stop_plain_chars)

    async def analyze_media(
        self,
        media_urls: list[str],
        prompt: str,
        *,
        media_type: str = "IMAGE",
        system_prompt: str | None = None,
        max_tokens: int = 1024,
        timeout: float | None = None,
    ) -> str:
        """Analyze image(s) or video via Volcengine Ark multimodal model fallback chain."""
        if not media_urls:
            raise ValueError("media_urls must not be empty")
        if self._vision_client is None or not self._vision_models:
            raise RuntimeError("Vision LLM is not configured (VISION_LLM_API_KEY / VISION_LLM_MODELS)")

        kind = "video_url" if media_type.strip().upper() == "VIDEO" else "image_url"
        parts: list[dict[str, Any]] = [{"type": kind, kind: {"url": url}} for url in media_urls]
        parts.append({"type": "text", "text": prompt.strip() or "请说明画面中的客观现象。"})
        messages: list[dict[str, Any]] = []
        if system_prompt and system_prompt.strip():
            messages.append({"role": "system", "content": system_prompt.strip()})
        messages.append({"role": "user", "content": parts})

        client = await self._vision_client.get()
        for idx, model in enumerate(self._vision_models):
            try:
                async with asyncio.timeout(timeout or self.config.vision_llm_timeout_seconds):
                    response = await client.chat.completions.create(
                        model=model, messages=messages, max_tokens=max_tokens,
                    )
                content = _text(_read(_choice(response), "message"), "content").strip()
                if not content:
                    raise RuntimeError("Vision model returned empty content")
                return content
            except _MODEL_ERRORS as exc:
                retryable = isinstance(exc, (APIConnectionError, httpx.TransportError, TimeoutError))
                if isinstance(exc, APIStatusError):
                    retryable = exc.status_code in {403, 404, 429, 500, 502, 503, 504} or (
                        "InvalidEndpointOrModel" in str(exc.body)
                    )
                if not retryable or idx + 1 == len(self._vision_models):
                    raise
                logger.info("Trying next vision model", extra={"error_type": type(exc).__name__})
        raise RuntimeError("No vision models available")

    async def inspect_attachment(
        self,
        signed_url: str,
        media_type: str,
        focus_question: str,
        *,
        system_prompt: str | None = None,
        timeout: float | None = None,
    ) -> str:
        """Inspect a single image or video attachment for a focused visual question."""
        label = "视频" if media_type.strip().upper() == "VIDEO" else "图片"
        prompt = (
            f"请聚焦回答以下关于本{label}的局部核查问题，只陈述画面清晰可见的内容，简洁准确，不要编造：\n"
            f"{focus_question.strip()}"
        )
        content = await self.analyze_media(
            [signed_url],
            prompt,
            media_type=media_type,
            system_prompt=system_prompt,
            timeout=timeout,
        )
        return content.strip() or "画面中未识别出与该细节相关的清晰信息。"


def parse_json_object_loose(raw: str) -> dict[str, Any] | None:
    """Extract and parse a JSON object from raw model text (tolerating code fences)."""
    if not raw or not raw.strip():
        return None
    cleaned = raw.strip()
    start = cleaned.find("{")
    end = cleaned.rfind("}")
    if start < 0 or end <= start:
        return None
    try:
        parsed = json.loads(cleaned[start : end + 1])
        return parsed if isinstance(parsed, dict) else None
    except json.JSONDecodeError:
        return None
