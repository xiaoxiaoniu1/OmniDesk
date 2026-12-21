"""RAGAS 0.4.4 batch evaluation runner with white-box metric audit and deterministic judge fingerprint."""
from __future__ import annotations

import asyncio
import contextvars
import hashlib
import importlib.metadata
import json
import logging
import math
import time
from collections.abc import AsyncIterator, Awaitable, Callable, Mapping, Sequence
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any, Protocol, TypeVar

import httpx
from pydantic import BaseModel

from app import proto_gen as _proto_gen  # noqa: F401
from app.config import AppConfig
from omnidesk.ai.v1 import ai_engine_pb2

if TYPE_CHECKING:
    from ragas.cache import DiskCacheBackend

logger = logging.getLogger("omnidesk.eval.ragas")

# Default names are persisted by Go. Explicit requests also support the native
# answer names. FactualCorrectness and AnswerCorrectness use different formulas.
ALL_METRICS: tuple[str, ...] = (
    "faithfulness",
    "response_relevancy",
    "context_precision",
    "context_recall",
    "factual_correctness",
)
_SUPPORTED = frozenset(ALL_METRICS) | {"answer_relevancy", "answer_correctness"}
REFERENCE_METRICS: frozenset[str] = frozenset(
    {"context_precision", "context_recall", "factual_correctness", "answer_correctness"}
)
CONTEXT_METRICS: frozenset[str] = frozenset(
    {"faithfulness", "context_precision", "context_recall"}
)

METRIC_AUDIT: contextvars.ContextVar[dict[str, Any] | None] = contextvars.ContextVar(
    "metric_audit",
    default=None,
)


@dataclass(slots=True)
class EvalSampleData:
    """Normalized evaluation sample input."""

    id: str
    user_input: str
    response: str = ""
    retrieved_contexts: list[str] = field(default_factory=list)
    reference: str = ""
    expected_behavior: str = "ANSWER"
    status: str = "GENERATED"
    actual_channel: str = "RAG_DOC"


@dataclass(slots=True)
class SampleEvalOutcome:
    """Single sample evaluation result prior to protobuf serialization."""

    id: str
    scores: dict[str, float] = field(default_factory=dict)
    null_metrics: list[str] = field(default_factory=list)
    errors: dict[str, str] = field(default_factory=dict)
    metric_details: dict[str, Any] = field(default_factory=dict)
    metric_seconds: dict[str, float] = field(default_factory=dict)
    review: str = "PENDING"


def fingerprint(value: Any) -> str:
    """Compute canonical sorted-key SHA-256 fingerprint for cache bucketing & comparability checks."""
    encoded = json.dumps(value, ensure_ascii=False, sort_keys=True).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def resolve_ragas_version() -> str:
    try:
        return importlib.metadata.version("ragas")
    except importlib.metadata.PackageNotFoundError:
        return "unavailable"


def judge_settings_from_config(config: AppConfig) -> dict[str, Any]:
    """Build independent judge settings dictionary from `AppConfig` (never borrowing chat/vision keys)."""
    mode = (config.ragas_judge_mode or "json").strip().lower()
    if mode not in ("json", "md_json"):
        mode = "json"
    return {
        "api_key": config.ragas_judge_api_key or "",
        "base_url": config.ragas_judge_base_url,
        "model": config.ragas_judge_model,
        "mode": mode,
        "temperature": 0,
        "disable_thinking": bool(config.ragas_judge_disable_thinking),
        "embedding_url": config.rag_embedding_url,
        "embedding_model": config.rag_embed_model,
        "cache_dir": Path(config.ragas_cache_dir),
        "ragas_version": resolve_ragas_version(),
    }


def judge_signature(
    settings: dict[str, Any],
    metrics: Sequence[str] | None = None,
) -> dict[str, Any]:
    """Generate public secret-free judge signature & SHA-256 fingerprint matching `tools/rag-eval/server.py`."""
    payload: dict[str, Any] = {
        "model": settings["model"],
        "base_url": settings["base_url"],
        "temperature": settings["temperature"],
        "mode": settings["mode"],
        "disable_thinking": settings["disable_thinking"],
        "ragas": settings["ragas_version"],
        "embedding_model": settings["embedding_model"],
        "factual_correctness": {"mode": "f1", "atomicity": "low", "coverage": "high"},
    }
    payload["fingerprint"] = fingerprint(payload)
    if metrics is not None:
        payload["metrics"] = list(metrics)
    return payload


def should_disable_thinking(settings: dict[str, Any]) -> bool:
    """Disable CoT thinking for Volcengine Ark / Doubao judge models so JSON output stays clean and fast."""
    if not settings.get("disable_thinking", True):
        return False
    base = str(settings.get("base_url", "")).lower()
    model = str(settings.get("model", "")).lower()
    return "volces.com" in base or "doubao" in model


def judge_llm_kwargs(settings: dict[str, Any], mode: Any, cache: Any = None) -> dict[str, Any]:
    llm_kwargs: dict[str, Any] = {
        "mode": mode,
        "temperature": settings["temperature"],
        "max_tokens": 4096,
        "cache": cache,
    }
    if should_disable_thinking(settings):
        llm_kwargs["extra_body"] = {"thinking": {"type": "disabled"}}
    return llm_kwargs


class BgeM3HttpEmbeddings:
    """HTTP adapter backed by `:18080/v1/embeddings` (`BAAI/bge-m3`) for RAGAS `AnswerRelevancy`."""

    def __init__(self, url: str, model: str, timeout: float = 15.0) -> None:
        self.url = url
        self.model = model
        self.timeout = timeout
        self._client: httpx.AsyncClient | None = None

    def _payload(self, texts: list[str]) -> dict[str, object]:
        return {"model": self.model, "input": texts, "return_dense": True, "return_sparse": False}

    @staticmethod
    def _vectors(response: httpx.Response, count: int) -> list[list[float]]:
        response.raise_for_status()
        items = response.json()["data"]
        ordered = sorted(items, key=lambda item: item.get("index", 0))
        if len(ordered) != count or any(item.get("index", i) != i for i, item in enumerate(ordered)):
            raise ValueError("Embedding response does not match input order")
        vectors = [[float(value) for value in item["embedding"]] for item in ordered]
        if any(not v or len(v) != len(vectors[0]) or not all(map(math.isfinite, v)) for v in vectors):
            raise ValueError("Invalid embedding vector")
        return vectors

    def embed_query(self, text: str) -> list[float]:
        return self.embed_documents([text])[0]

    def embed_documents(self, texts: list[str]) -> list[list[float]]:
        if not texts:
            return []
        response = httpx.post(self.url, json=self._payload(texts), timeout=self.timeout)
        return self._vectors(response, len(texts))

    async def aembed_query(self, text: str) -> list[float]:
        return (await self.aembed_documents([text]))[0]

    async def aembed_documents(self, texts: list[str]) -> list[list[float]]:
        if not texts:
            return []
        if self._client is None:
            async with httpx.AsyncClient(timeout=self.timeout) as client:
                response = await client.post(self.url, json=self._payload(texts))
        else:
            response = await self._client.post(self.url, json=self._payload(texts), timeout=self.timeout)
        return self._vectors(response, len(texts))

    def embed_text(self, text: str, **kwargs: Any) -> list[float]:
        return self.embed_query(text)

    async def aembed_text(self, text: str, **kwargs: Any) -> list[float]:
        return await self.aembed_query(text)

    def embed_texts(self, texts: list[str], **kwargs: Any) -> list[list[float]]:
        return self.embed_documents(texts)

    async def aembed_texts(self, texts: list[str], **kwargs: Any) -> list[list[float]]:
        return await self.aembed_documents(texts)


def build_ragas_embeddings(url: str, model: str, timeout: float = 15.0, cache: Any = None) -> Any:
    """Use the native 0.4.4 embedding interface, including its optional cache."""
    from ragas.embeddings.base import BaseRagasEmbedding

    class RagasBgeM3Embeddings(BgeM3HttpEmbeddings, BaseRagasEmbedding):
        def __init__(self) -> None:
            BgeM3HttpEmbeddings.__init__(self, url, model, timeout)
            BaseRagasEmbedding.__init__(self, cache=cache)

    return RagasBgeM3Embeddings()


_Output = TypeVar("_Output", bound=BaseModel)


def build_scorers(llm: Any, embeddings: Any, requested_metrics: Sequence[str]) -> dict[str, Any]:
    """Capture structured judge outputs without overriding native scoring algorithms."""
    from ragas.llms.base import InstructorBaseRagasLLM
    from ragas.metrics.collections import (
        AnswerCorrectness, AnswerRelevancy, ContextPrecision, ContextRecall, FactualCorrectness, Faithfulness,
    )
    from ragas.metrics.collections.answer_correctness.util import ClassificationWithReason
    from ragas.metrics.collections.answer_relevancy.util import AnswerRelevanceOutput
    from ragas.metrics.collections.context_precision.util import ContextPrecisionOutput
    from ragas.metrics.collections.context_recall.util import ContextRecallOutput
    from ragas.metrics.collections.factual_correctness.util import NLIStatementOutput as Verification
    from ragas.metrics.collections.faithfulness.util import NLIStatementOutput, StatementGeneratorOutput

    class AuditedJudge(InstructorBaseRagasLLM):
        def generate(self, prompt: str, response_model: type[_Output]) -> _Output:
            return llm.generate(prompt, response_model)

        async def agenerate(self, prompt: str, response_model: type[_Output]) -> _Output:
            result: _Output = await llm.agenerate(prompt, response_model)
            audit = METRIC_AUDIT.get()
            if audit is None:
                return result
            data = result.model_dump(mode="json")
            if response_model is StatementGeneratorOutput:
                audit["statements"] = data["statements"]
            elif response_model is NLIStatementOutput:
                audit["verdicts"] = data
            elif response_model is Verification:
                audit.setdefault("verifications", []).append(data)
            elif response_model is AnswerRelevanceOutput:
                audit.setdefault("questions", []).append(data)
            elif response_model is ContextPrecisionOutput:
                audit.setdefault("verdicts", []).append(data)
            elif response_model is ContextRecallOutput:
                audit["classifications"] = data["classifications"]
            elif response_model is ClassificationWithReason:
                audit["classification"] = data
            return result

    judge = AuditedJudge()
    factories = {
        "faithfulness": lambda: Faithfulness(llm=judge),
        "response_relevancy": lambda: AnswerRelevancy(llm=judge, embeddings=embeddings),
        "context_precision": lambda: ContextPrecision(llm=judge),
        "context_recall": lambda: ContextRecall(llm=judge),
        "factual_correctness": lambda: FactualCorrectness(llm=judge, mode="f1", atomicity="low", coverage="high"),
        "answer_correctness": lambda: AnswerCorrectness(llm=judge, embeddings=embeddings),
    }
    factories["answer_relevancy"] = factories["response_relevancy"]
    return {name: factories[name]() for name in requested_metrics if name in factories}


def metric_arguments(metric_name: str, sample: EvalSampleData) -> dict[str, Any] | None:
    """Skip inapplicable dimensions instead of inventing a zero score."""
    reference = sample.reference.strip()
    if metric_name in REFERENCE_METRICS and not reference:
        return None
    inputs = {"user_input": sample.user_input, "response": sample.response}
    if metric_name in {"response_relevancy", "answer_relevancy"}:
        return inputs
    if metric_name == "answer_correctness":
        return {**inputs, "reference": reference}
    if metric_name == "factual_correctness":
        return {"response": sample.response, "reference": reference}

    if metric_name not in CONTEXT_METRICS:
        return None
    if sample.status.strip().upper() == "FAQ" or sample.actual_channel.strip().upper() == "FAQ_DIRECT":
        return None
    contexts = [ctx for ctx in sample.retrieved_contexts if isinstance(ctx, str) and ctx.strip()]
    if not contexts:
        return None
    if metric_name == "faithfulness":
        return {**inputs, "retrieved_contexts": contexts}
    return {"user_input": sample.user_input, "retrieved_contexts": contexts, "reference": reference}


class _Scorer(Protocol):
    def ascore(self, **kwargs: Any) -> Awaitable[object]: ...


def _review(sample: EvalSampleData) -> str:
    status = (sample.status or "GENERATED").strip().upper()
    if status in {"RETRIEVAL_ERROR", "MODEL_TIMEOUT", "MODEL_ERROR", "FALLBACK"}:
        return "GENERATION_FAILURE"
    if (sample.expected_behavior or "ANSWER").strip().upper() != "ANSWER" or status == "NO_EVIDENCE":
        return "MANUAL"
    if status not in {"GENERATED", "FAQ"} or not sample.response.strip():
        return "GENERATION_FAILURE"
    return "PENDING"


async def _score_metric(
    scorer: _Scorer, args: dict[str, Any], audit: dict[str, Any], timeout: float,
) -> float:
    token = METRIC_AUDIT.set(audit)
    try:
        async with asyncio.timeout(timeout):
            raw = await scorer.ascore(**args)
        value = float(getattr(raw, "value", raw))
        if not math.isfinite(value) or not 0 <= value <= 1:
            raise ValueError("Metric outside [0, 1]")
        return round(value, 6)
    finally:
        METRIC_AUDIT.reset(token)


async def _score_one(
    sample: EvalSampleData, out: SampleEvalOutcome, scorers: Mapping[str, _Scorer], timeout: float,
) -> None:
    out.review = _review(sample)
    if out.review != "PENDING":
        out.null_metrics.extend(scorers)
        return

    for name, scorer in scorers.items():
        args = metric_arguments(name, sample)
        if args is None:
            out.null_metrics.append(name)
            continue
        audit: dict[str, Any] = {}
        start = time.monotonic()
        # Only the external scorer and score conversion are isolated. Never
        # translate cancellation, shutdown or interrupts into an absent score.
        (result,) = await asyncio.gather(_score_metric(scorer, args, audit, timeout), return_exceptions=True)
        out.metric_seconds[name] = round(time.monotonic() - start, 3)
        if isinstance(result, Exception):
            out.null_metrics.append(name)
            out.errors[name] = type(result).__name__
            logger.warning("RAGAS metric failed", extra={"metric": name, "error_type": type(result).__name__})
        elif isinstance(result, BaseException):
            raise result
        else:
            out.scores[name] = result
        if audit:
            # A malformed diagnostic must not make the complete protobuf response unserializable.
            try:
                json.dumps(audit, allow_nan=False)
            except (ValueError, TypeError, RecursionError):
                out.metric_details[name] = {"audit_error": "InvalidAudit"}
            else:
                out.metric_details[name] = audit


async def score_samples_with_scorers(
    samples: Sequence[EvalSampleData],
    scorers: dict[str, Any],
    *,
    timeout_seconds: float = 120.0,
    concurrency: int = 2,
) -> list[SampleEvalOutcome]:
    """Bound active samples and allocated tasks. Each worker scores a sample's metrics in order."""
    if not math.isfinite(timeout_seconds):
        raise ValueError("Invalid score timeout")
    timeout = timeout_seconds if timeout_seconds > 0 else 120.0
    workers = min(len(samples), 8, max(1, int(concurrency or 2)))
    outcomes = [SampleEvalOutcome(id=sample.id) for sample in samples]
    pending = zip(samples, outcomes, strict=True)

    async def worker() -> None:
        for sample, outcome in pending:
            await _score_one(sample, outcome, scorers, timeout)

    tasks = [asyncio.create_task(worker()) for _ in range(workers)]
    try:
        await asyncio.gather(*tasks)
    finally:
        for task in tasks:
            if not task.done():
                task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
    return outcomes


def _serialize(outcome: SampleEvalOutcome) -> ai_engine_pb2.EvalSampleScore:
    details = dict(outcome.metric_details)
    if outcome.metric_seconds:
        details["_metric_seconds"] = outcome.metric_seconds
    return ai_engine_pb2.EvalSampleScore(
        id=outcome.id, scores=outcome.scores, null_metrics=outcome.null_metrics,
        errors=outcome.errors, review=outcome.review, metric_details_json=json.dumps(details, allow_nan=False),
    )


class RagasRunner:
    """One cache per judge fingerprint, one set of HTTP pools per batch."""

    def __init__(
        self,
        config: AppConfig,
        *,
        settings_override: dict[str, Any] | None = None,
        scorers_factory: Any = None,
    ) -> None:
        self.config = config
        self.settings = settings_override or judge_settings_from_config(config)
        self._scorers_factory: Callable[[list[str]], Mapping[str, _Scorer]] | None = scorers_factory
        self._caches: dict[str, DiskCacheBackend] = {}
        self._cache_lock = asyncio.Lock()

    @property
    def judge_fingerprint(self) -> str:
        return judge_signature(self.settings)["fingerprint"]

    @property
    def is_judge_configured(self) -> bool:
        key = str(self.settings.get("api_key") or "").strip()
        return bool(key) and not key.startswith("${")

    def _get_cache(self, fp_key: str) -> DiskCacheBackend:
        if fp_key not in self._caches:
            from ragas.cache import DiskCacheBackend

            cache_path = Path(self.settings["cache_dir"]) / fp_key
            cache_path.mkdir(parents=True, exist_ok=True)
            self._caches[fp_key] = DiskCacheBackend(str(cache_path))
        return self._caches[fp_key]

    @staticmethod
    def _coerce_sample(raw: ai_engine_pb2.EvalSampleInput | dict[str, Any]) -> EvalSampleData:
        data = raw if isinstance(raw, dict) else {field.name: value for field, value in raw.ListFields()}
        return EvalSampleData(
            id=str(data.get("id") or ""),
            user_input=str(data.get("user_input") or ""),
            response=str(data.get("response") or ""),
            retrieved_contexts=list(data.get("retrieved_contexts") or ()),
            reference=str(data.get("reference") or ""),
            expected_behavior=str(data.get("expected_behavior") or "ANSWER"),
            status=str(data.get("status") or "GENERATED"),
            actual_channel=str(data.get("actual_channel") or "RAG_DOC"),
        )

    @asynccontextmanager
    async def _scorers(
        self, requested: list[str], override: dict[str, Any] | None, fp_key: str,
    ) -> AsyncIterator[dict[str, _Scorer]]:
        provided: Mapping[str, _Scorer] | None = override
        if provided is None and self._scorers_factory is not None:
            provided = self._scorers_factory(requested)
        if provided is not None:
            yield {key: provided[key] for key in requested if key in provided}
            return
        if not self.is_judge_configured:
            raise RuntimeError("RAGAS_JUDGE_API_KEY is not configured")
        async with self._cache_lock:
            cache = self._caches.get(fp_key)
            if cache is None:
                cache = await asyncio.to_thread(self._get_cache, fp_key)

        import instructor
        from openai import AsyncOpenAI
        from ragas.llms import llm_factory

        settings = self.settings
        mode = instructor.Mode.JSON if settings["mode"] == "json" else instructor.Mode.MD_JSON
        async with (
            AsyncOpenAI(api_key=settings["api_key"], base_url=settings["base_url"], timeout=60.0, max_retries=1) as client,
            httpx.AsyncClient() as http,
        ):
            llm = llm_factory(settings["model"], client=client, **judge_llm_kwargs(settings, mode, cache))
            embeddings: BgeM3HttpEmbeddings = build_ragas_embeddings(settings["embedding_url"], settings["embedding_model"])
            embeddings._client = http
            yield build_scorers(llm, embeddings, requested)

    async def score_batch(
        self,
        request: ai_engine_pb2.ScoreRagBatchRequest,
        *,
        scorers_override: dict[str, Any] | None = None,
    ) -> ai_engine_pb2.ScoreRagBatchResponse:
        names = request.metrics or ALL_METRICS
        requested = list(dict.fromkeys(name for name in names if name in _SUPPORTED))
        if not requested:
            raise ValueError("At least one supported RAGAS metric must be selected")
        signature = judge_signature(self.settings, requested)
        samples = [self._coerce_sample(item) for item in request.samples]
        async with self._scorers(requested, scorers_override, signature["fingerprint"]) as scorers:
            outcomes = await score_samples_with_scorers(
                samples, scorers, timeout_seconds=request.timeout_seconds,
                concurrency=request.concurrency if request.concurrency > 0 else 2,
            )
        return ai_engine_pb2.ScoreRagBatchResponse(
            judge_config_json=json.dumps(signature, ensure_ascii=False), judge_fingerprint=signature["fingerprint"],
            results=[_serialize(outcome) for outcome in outcomes],
        )
