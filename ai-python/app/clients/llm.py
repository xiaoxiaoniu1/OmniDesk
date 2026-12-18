"""Async OpenAI SDK wrapper with DeepSeek thinking, fallback key rotation, and Ark Vision chain."""
from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Awaitable, Callable
from dataclasses import dataclass, field
import json
import logging
import time
from typing import Any

from openai import APIStatusError, AsyncOpenAI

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


class ToolCallAccumulator:
    """Accumulates SSE delta tool_calls into complete `ToolCallSpec` entries."""

    def __init__(self) -> None:
        self._slots: list[dict[str, Any]] = []
        self._by_index: dict[int, dict[str, Any]] = {}
        self._by_id: dict[str, dict[str, Any]] = {}

    @property
    def has_any(self) -> bool:
        return bool(self._slots)

    def absorb(self, raw_tool_calls: Any) -> None:
        if not raw_tool_calls:
            return
        for pos, tc in enumerate(raw_tool_calls):
            if tc is None:
                continue
            idx = getattr(tc, "index", None)
            if idx is None and isinstance(tc, dict):
                idx = tc.get("index")
            call_id = (getattr(tc, "id", None) if not isinstance(tc, dict) else tc.get("id")) or ""
            call_type = (getattr(tc, "type", None) if not isinstance(tc, dict) else tc.get("type")) or "function"
            fn = getattr(tc, "function", None) if not isinstance(tc, dict) else tc.get("function")
            name = ""
            args = ""
            if fn is not None:
                name = (getattr(fn, "name", None) if not isinstance(fn, dict) else fn.get("name")) or ""
                args = (getattr(fn, "arguments", None) if not isinstance(fn, dict) else fn.get("arguments")) or ""

            slot: dict[str, Any] | None = None
            if call_id and call_id in self._by_id:
                slot = self._by_id[call_id]
            elif isinstance(idx, int) and idx in self._by_index:
                slot = self._by_index[idx]
            elif call_id or name or isinstance(idx, int):
                eff_idx = idx if isinstance(idx, int) else len(self._slots)
                eff_id = call_id or f"call_{len(self._slots) + 1}"
                slot = {
                    "id": eff_id,
                    "type": call_type,
                    "name": name,
                    "arguments": "",
                }
                self._slots.append(slot)
                self._by_index[eff_idx] = slot
                if call_id:
                    self._by_id[call_id] = slot
            elif self._slots:
                slot = self._slots[-1] if (len(raw_tool_calls) == 1 or pos >= len(self._slots)) else self._slots[pos]

            if slot is not None:
                if call_id and slot["id"].startswith("call_") and call_id != slot["id"]:
                    slot["id"] = call_id
                    self._by_id[call_id] = slot
                if name and not slot["name"]:
                    slot["name"] = name
                if args:
                    existing: str = slot["arguments"]
                    if not existing:
                        slot["arguments"] = args
                    elif args.startswith(existing) and len(args) > len(existing):
                        slot["arguments"] = args
                    elif existing == args and existing.strip().startswith("{") and existing.strip().endswith("}"):
                        pass
                    else:
                        slot["arguments"] = existing + args

    def finish(self) -> list[ToolCallSpec]:
        results: list[ToolCallSpec] = []
        for slot in self._slots:
            name = str(slot.get("name") or "").strip()
            if not name:
                continue
            raw_args = str(slot.get("arguments") or "").strip()
            results.append(
                ToolCallSpec(
                    id=str(slot.get("id") or f"call_{len(results) + 1}"),
                    name=name,
                    arguments=raw_args if raw_args else "{}",
                    type=str(slot.get("type") or "function"),
                )
            )
        return results


@dataclass
class _ChatCandidate:
    """Single OpenAI-compatible chat model candidate with failure cooldown tracking."""

    name: str
    model: str
    base_url: str
    api_key: str
    timeout: float
    client: AsyncOpenAI
    cooldown_until: float = 0.0

    def is_cooling_down(self, now: float) -> bool:
        return self.cooldown_until > now

    def mark_failed(self, now: float, cooldown_seconds: float) -> None:
        if cooldown_seconds > 0:
            self.cooldown_until = now + cooldown_seconds

    def clear_cooldown(self) -> None:
        self.cooldown_until = 0.0


def _extract_reasoning_delta(obj: Any) -> str:
    """Extract `reasoning_content` from DeepSeek / Volcengine Ark delta or message object."""
    if obj is None:
        return ""
    if isinstance(obj, dict):
        val = obj.get("reasoning_content") or obj.get("reasoningContent")
        return str(val) if val else ""
    direct = getattr(obj, "reasoning_content", None)
    if direct:
        return str(direct)
    extra = getattr(obj, "model_extra", None)
    if isinstance(extra, dict):
        val = extra.get("reasoning_content") or extra.get("reasoningContent")
        if val:
            return str(val)
    return ""


def _is_explicit_stop(finish_reason: str) -> bool:
    return finish_reason.upper() in ("STOP", "END_TURN")


def _is_explicit_tool_finish(finish_reason: str) -> bool:
    return finish_reason.upper() in ("TOOL_CALLS", "FUNCTION_CALL", "STOP", "END_TURN")


def _is_vision_model_missing(exc: Exception) -> bool:
    """Check whether Vision failure indicates missing/unauthorized model so next fallback model should run."""
    if isinstance(exc, APIStatusError):
        if exc.status_code in (403, 404, 429, 500, 502, 503, 504):
            return True
        body_text = str(getattr(exc, "body", "") or exc)
        if "InvalidEndpointOrModel" in body_text or "NotFound" in body_text:
            return True
    msg = str(exc)
    return "InvalidEndpointOrModel" in msg or "404" in msg or isinstance(exc, (TimeoutError, asyncio.TimeoutError))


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
        factory = client_factory or (
            lambda api_key, base_url, timeout: AsyncOpenAI(
                api_key=api_key or "EMPTY",
                base_url=base_url,
                timeout=timeout,
                max_retries=0,
            )
        )

        self._candidates: list[_ChatCandidate] = []
        primary_client = factory(config.llm_api_key, config.llm_base_url, config.llm_timeout_seconds)
        self._candidates.append(
            _ChatCandidate(
                name="deepseek-primary",
                model=config.llm_model,
                base_url=config.llm_base_url,
                api_key=config.llm_api_key,
                timeout=config.llm_timeout_seconds,
                client=primary_client,
            )
        )

        if config.llm_fallback_enabled and config.llm_fallback_api_keys:
            for idx, key in enumerate(config.llm_fallback_api_keys):
                fb_client = factory(key, config.llm_fallback_base_url, config.llm_fallback_timeout_seconds)
                self._candidates.append(
                    _ChatCandidate(
                        name=f"fallback-{idx + 1}",
                        model=config.llm_fallback_model,
                        base_url=config.llm_fallback_base_url,
                        api_key=key,
                        timeout=config.llm_fallback_timeout_seconds,
                        client=fb_client,
                    )
                )

        self._vision_models = [m for m in config.vision_llm_models if m.strip()]
        self._vision_client = (
            factory(config.vision_llm_api_key, config.vision_llm_base_url, config.vision_llm_timeout_seconds)
            if config.vision_llm_api_key
            else None
        )

    @property
    def candidate_count(self) -> int:
        return len(self._candidates)

    @property
    def is_chat_configured(self) -> bool:
        return any(bool(c.api_key) for c in self._candidates)

    @property
    def is_vision_configured(self) -> bool:
        return self._vision_client is not None and bool(self._vision_models)

    async def close(self) -> None:
        for cand in self._candidates:
            close_fn = getattr(cand.client, "close", None)
            if callable(close_fn):
                res = close_fn()
                if asyncio.iscoroutine(res):
                    await res
        if self._vision_client is not None:
            close_fn = getattr(self._vision_client, "close", None)
            if callable(close_fn):
                res = close_fn()
                if asyncio.iscoroutine(res):
                    await res

    def _ordered_candidates(self) -> list[_ChatCandidate]:
        configured = [c for c in self._candidates if c.api_key]
        pool = configured if configured else self._candidates
        if len(pool) <= 1 or self._cooldown_seconds <= 0:
            return pool
        now = self._clock()
        ready = [c for c in pool if not c.is_cooling_down(now)]
        cooling = [c for c in pool if c.is_cooling_down(now)]
        return ready + cooling

    @staticmethod
    def _thinking_extra_body(enable_thinking: bool | None) -> dict[str, Any] | None:
        if enable_thinking is None:
            return None
        return {"thinking": {"type": "enabled" if enable_thinking else "disabled"}}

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
        """Non-streaming chat completion with automatic fallback candidate rotation."""
        ordered = self._ordered_candidates()
        last_error_code = "MODEL_UNCONFIGURED"
        for idx, cand in enumerate(ordered):
            if not cand.api_key:
                continue
            kwargs: dict[str, Any] = {
                "model": cand.model,
                "messages": messages,
                "temperature": temperature,
            }
            if max_tokens is not None and max_tokens > 0:
                kwargs["max_tokens"] = max_tokens
            if tools:
                kwargs["tools"] = tools
            if response_format:
                kwargs["response_format"] = response_format
            extra_body = self._thinking_extra_body(enable_thinking)
            if extra_body:
                kwargs["extra_body"] = extra_body

            eff_timeout = timeout or cand.timeout
            try:
                resp = await asyncio.wait_for(
                    cand.client.chat.completions.create(**kwargs),
                    timeout=eff_timeout,
                )
                cand.clear_cooldown()
                choice = resp.choices[0] if getattr(resp, "choices", None) else None
                if choice is None or choice.message is None:
                    return ChatTurnOutcome(ok=False, error_code="EMPTY_RESPONSE", candidate_name=cand.name)
                msg = choice.message
                acc = ToolCallAccumulator()
                if getattr(msg, "tool_calls", None):
                    acc.absorb(msg.tool_calls)
                finish_reason = str(getattr(choice, "finish_reason", "") or "STOP").upper()
                return ChatTurnOutcome(
                    ok=True,
                    text=str(getattr(msg, "content", "") or ""),
                    reasoning=_extract_reasoning_delta(msg),
                    tool_calls=acc.finish(),
                    finish_reason=finish_reason,
                    candidate_name=cand.name,
                )
            except asyncio.CancelledError:
                raise
            except (TimeoutError, asyncio.TimeoutError):
                last_error_code = "MODEL_TIMEOUT"
                cand.mark_failed(self._clock(), self._cooldown_seconds)
                if idx + 1 < len(ordered):
                    logger.warning(
                        "LLM sync timeout, rotating candidate=%s next=%s",
                        cand.name,
                        ordered[idx + 1].name,
                    )
            except Exception as exc:
                last_error_code = "MODEL_ERROR"
                cand.mark_failed(self._clock(), self._cooldown_seconds)
                if idx + 1 < len(ordered):
                    logger.warning(
                        "LLM sync error, rotating candidate=%s next=%s errorType=%s",
                        cand.name,
                        ordered[idx + 1].name,
                        type(exc).__name__,
                    )
                else:
                    logger.warning(
                        "LLM sync exhausted all candidates candidate=%s errorType=%s",
                        cand.name,
                        type(exc).__name__,
                    )
        return ChatTurnOutcome(ok=False, error_code=last_error_code)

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
        """Stream a chat turn, rotating fallback keys if pre-token error occurs and enforcing explicit finish_reason."""
        ordered = self._ordered_candidates()
        last_error_code = "MODEL_UNCONFIGURED"

        for idx, cand in enumerate(ordered):
            if not cand.api_key:
                continue
            emitted_any = False
            text_parts: list[str] = []
            reasoning_buf = ""
            tool_acc = ToolCallAccumulator()
            finish_reason = ""
            early_stopped = False

            kwargs: dict[str, Any] = {
                "model": cand.model,
                "messages": messages,
                "temperature": temperature,
                "stream": True,
            }
            if max_tokens is not None and max_tokens > 0:
                kwargs["max_tokens"] = max_tokens
            if tools:
                kwargs["tools"] = tools
            extra_body = self._thinking_extra_body(enable_thinking)
            if extra_body:
                kwargs["extra_body"] = extra_body

            eff_timeout = timeout or cand.timeout
            deadline = self._clock() + eff_timeout
            stream_obj: Any = None
            try:
                stream_obj = await asyncio.wait_for(
                    cand.client.chat.completions.create(**kwargs),
                    timeout=max(0.1, deadline - self._clock()),
                )
                iterator: AsyncIterator[Any] = stream_obj.__aiter__()
                while True:
                    remaining = deadline - self._clock()
                    if remaining <= 0:
                        raise asyncio.TimeoutError("LLM stream deadline exceeded")
                    try:
                        chunk = await asyncio.wait_for(iterator.__anext__(), timeout=remaining)
                    except StopAsyncIteration:
                        break

                    choices = getattr(chunk, "choices", None)
                    if not choices:
                        continue
                    choice = choices[0]
                    raw_finish = getattr(choice, "finish_reason", None)
                    if raw_finish:
                        finish_reason = str(raw_finish).strip().upper()

                    delta = getattr(choice, "delta", None)
                    if delta is None:
                        continue

                    if tools and getattr(delta, "tool_calls", None):
                        tool_acc.absorb(delta.tool_calls)
                        emitted_any = True

                    t_piece = str(getattr(delta, "content", "") or "")
                    r_piece = _extract_reasoning_delta(delta)

                    if t_piece:
                        text_parts.append(t_piece)
                        emitted_any = True
                    if r_piece:
                        emitted_any = True
                        if not reasoning_buf or r_piece.startswith(reasoning_buf):
                            reasoning_buf = r_piece
                        else:
                            reasoning_buf += r_piece

                    if emitted_any:
                        cand.clear_cooldown()

                    if on_piece is not None and (t_piece or r_piece):
                        cum_text = "".join(text_parts)
                        cb_res = on_piece(
                            ChatStreamPiece(
                                text_delta=t_piece,
                                reasoning_delta=r_piece,
                                cumulative_text=cum_text,
                                cumulative_reasoning=reasoning_buf,
                                finish_reason=finish_reason,
                            )
                        )
                        if asyncio.iscoroutine(cb_res):
                            await cb_res

                    if (
                        early_stop_plain_chars > 0
                        and not tool_acc.has_any
                        and sum(len(p) for p in text_parts) >= early_stop_plain_chars
                    ):
                        early_stopped = True
                        break

                # Close stream cleanly if early-stopped
                if stream_obj is not None:
                    close_stream = getattr(stream_obj, "close", None)
                    if callable(close_stream):
                        res = close_stream()
                        if asyncio.iscoroutine(res):
                            await res

                full_text = "".join(text_parts)
                tool_calls = tool_acc.finish() if tools else []

                if early_stopped and not tool_calls:
                    return ChatTurnOutcome(
                        ok=True,
                        text="READY",
                        reasoning=reasoning_buf,
                        tool_calls=[],
                        finish_reason="PLANNING_EARLY_STOP",
                        candidate_name=cand.name,
                    )

                if tool_calls:
                    if finish_reason == "LENGTH":
                        logger.warning("Tool call truncated by LENGTH candidate=%s", cand.name)
                        return ChatTurnOutcome(
                            ok=False,
                            error_code="STREAM_INTERRUPTED",
                            finish_reason=finish_reason,
                            candidate_name=cand.name,
                        )
                    if _is_explicit_tool_finish(finish_reason):
                        return ChatTurnOutcome(
                            ok=True,
                            text=full_text,
                            reasoning=reasoning_buf,
                            tool_calls=tool_calls,
                            finish_reason=finish_reason,
                            candidate_name=cand.name,
                        )
                    logger.warning(
                        "Tool call stream missing explicit finish_reason=%r candidate=%s",
                        finish_reason,
                        cand.name,
                    )
                    return ChatTurnOutcome(
                        ok=False,
                        error_code="STREAM_INTERRUPTED",
                        finish_reason=finish_reason,
                        candidate_name=cand.name,
                    )

                if _is_explicit_stop(finish_reason):
                    return ChatTurnOutcome(
                        ok=True,
                        text=full_text,
                        reasoning=reasoning_buf,
                        tool_calls=[],
                        finish_reason=finish_reason,
                        candidate_name=cand.name,
                    )
                if finish_reason == "LENGTH" and full_text.strip():
                    return ChatTurnOutcome(
                        ok=True,
                        text=full_text,
                        reasoning=reasoning_buf,
                        tool_calls=[],
                        finish_reason=finish_reason,
                        candidate_name=cand.name,
                    )

                # Stream EOF without valid finish_reason! If nothing was emitted yet and fallback exists, rotate.
                cand.mark_failed(self._clock(), self._cooldown_seconds)
                if not emitted_any and idx + 1 < len(ordered):
                    logger.warning(
                        "LLM stream ended empty without finish_reason, rotating candidate=%s next=%s",
                        cand.name,
                        ordered[idx + 1].name,
                    )
                    continue

                logger.warning(
                    "LLM stream interrupted mid-way finishReason=%r candidate=%s",
                    finish_reason,
                    cand.name,
                )
                return ChatTurnOutcome(
                    ok=False,
                    error_code="STREAM_INTERRUPTED",
                    finish_reason=finish_reason,
                    candidate_name=cand.name,
                )

            except asyncio.CancelledError:
                if stream_obj is not None:
                    close_stream = getattr(stream_obj, "close", None)
                    if callable(close_stream):
                        try:
                            res = close_stream()
                            if asyncio.iscoroutine(res):
                                await res
                        except Exception:
                            pass
                raise
            except (TimeoutError, asyncio.TimeoutError):
                last_error_code = "MODEL_TIMEOUT"
                cand.mark_failed(self._clock(), self._cooldown_seconds)
                if not emitted_any and idx + 1 < len(ordered):
                    logger.warning(
                        "LLM stream timeout before emission, rotating candidate=%s next=%s",
                        cand.name,
                        ordered[idx + 1].name,
                    )
                    continue
                return ChatTurnOutcome(ok=False, error_code="MODEL_TIMEOUT", candidate_name=cand.name)
            except Exception as exc:
                last_error_code = "MODEL_ERROR"
                cand.mark_failed(self._clock(), self._cooldown_seconds)
                if not emitted_any and idx + 1 < len(ordered):
                    logger.warning(
                        "LLM stream error before emission, rotating candidate=%s next=%s errorType=%s",
                        cand.name,
                        ordered[idx + 1].name,
                        type(exc).__name__,
                    )
                    continue
                logger.warning(
                    "LLM stream aborted candidate=%s emitted=%s errorType=%s",
                    cand.name,
                    emitted_any,
                    type(exc).__name__,
                )
                return ChatTurnOutcome(
                    ok=False,
                    error_code="STREAM_INTERRUPTED" if emitted_any else "MODEL_ERROR",
                    candidate_name=cand.name,
                )

        return ChatTurnOutcome(ok=False, error_code=last_error_code)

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

        is_video = media_type.strip().upper() == "VIDEO"
        block_type = "video_url" if is_video else "image_url"
        content_parts: list[dict[str, Any]] = [
            {"type": block_type, block_type: {"url": url}} for url in media_urls
        ]
        content_parts.append(
            {
                "type": "text",
                "text": prompt.strip() if prompt and prompt.strip() else "请说明画面中的客观现象。",
            }
        )

        messages: list[dict[str, Any]] = []
        if system_prompt and system_prompt.strip():
            messages.append({"role": "system", "content": system_prompt.strip()})
        messages.append({"role": "user", "content": content_parts})

        eff_timeout = timeout or self.config.vision_llm_timeout_seconds
        last_exc: Exception | None = None

        for idx, model_name in enumerate(self._vision_models):
            try:
                resp = await asyncio.wait_for(
                    self._vision_client.chat.completions.create(
                        model=model_name,
                        messages=messages,
                        max_tokens=max_tokens,
                    ),
                    timeout=eff_timeout,
                )
                choice = resp.choices[0] if getattr(resp, "choices", None) else None
                text = str(getattr(choice.message, "content", "") or "").strip() if choice and choice.message else ""
                if not text:
                    raise RuntimeError("Vision model returned empty content")
                logger.info("Vision multimodal completed type=%s model=%s count=%d", media_type, model_name, len(media_urls))
                return text
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                last_exc = exc
                if idx + 1 < len(self._vision_models) and _is_vision_model_missing(exc):
                    logger.info(
                        "Vision model unavailable, falling back model=%s next=%s errorType=%s",
                        model_name,
                        self._vision_models[idx + 1],
                        type(exc).__name__,
                    )
                    continue
                raise

        if last_exc is not None:
            raise last_exc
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
