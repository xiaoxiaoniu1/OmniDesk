"""RAGAS 0.4.4 batch evaluation runner with white-box metric audit and deterministic judge fingerprint."""
from __future__ import annotations

import asyncio
from collections.abc import Sequence
import contextvars
from dataclasses import dataclass, field
import hashlib
import importlib.metadata
import json
import logging
import math
import os
from pathlib import Path
import time
from typing import Any

import httpx

from app import proto_gen as _proto_gen  # noqa: F401
from app.config import AppConfig
from omnidesk.ai.v1 import ai_engine_pb2

os.environ.setdefault("RAGAS_DO_NOT_TRACK", "true")

logger = logging.getLogger("omnidesk.eval.ragas")

ALL_METRICS: tuple[str, ...] = (
    "faithfulness",
    "response_relevancy",
    "context_precision",
    "context_recall",
    "factual_correctness",
)
REFERENCE_METRICS: frozenset[str] = frozenset(
    {"context_precision", "context_recall", "factual_correctness"}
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
        return "0.4.4"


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
    if metrics is not None:
        payload["metrics"] = list(metrics)
    payload["fingerprint"] = fingerprint(
        {k: v for k, v in payload.items() if k not in ("metrics", "fingerprint")}
    )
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

    @staticmethod
    def _extract_vectors(payload: dict[str, Any]) -> list[list[float]]:
        items = payload.get("data") or []
        ordered = sorted(items, key=lambda item: item.get("index", 0))
        return [list(item["embedding"]) for item in ordered]

    def embed_query(self, text: str) -> list[float]:
        return self.embed_documents([text])[0]

    def embed_documents(self, texts: list[str]) -> list[list[float]]:
        if not texts:
            return []
        with httpx.Client(timeout=self.timeout) as client:
            resp = client.post(
                self.url,
                json={"model": self.model, "input": texts, "return_dense": True, "return_sparse": False},
            )
            resp.raise_for_status()
            return self._extract_vectors(resp.json())

    async def aembed_query(self, text: str) -> list[float]:
        vectors = await self.aembed_documents([text])
        return vectors[0]

    async def aembed_documents(self, texts: list[str]) -> list[list[float]]:
        if not texts:
            return []
        async with httpx.AsyncClient(timeout=self.timeout) as client:
            resp = await client.post(
                self.url,
                json={"model": self.model, "input": texts, "return_dense": True, "return_sparse": False},
            )
            resp.raise_for_status()
            return self._extract_vectors(resp.json())

    def embed_text(self, text: str, **kwargs: Any) -> list[float]:
        return self.embed_query(text)

    async def aembed_text(self, text: str, **kwargs: Any) -> list[float]:
        return await self.aembed_query(text)

    def embed_texts(self, texts: list[str], **kwargs: Any) -> list[list[float]]:
        return self.embed_documents(texts)

    async def aembed_texts(self, texts: list[str], **kwargs: Any) -> list[list[float]]:
        return await self.aembed_documents(texts)


def build_ragas_embeddings(url: str, model: str, timeout: float = 15.0, cache: Any = None) -> Any:
    """Build a RAGAS 0.4.x `BaseRagasEmbedding`-compatible BGE-M3 HTTP embedding instance."""
    try:
        from ragas.embeddings.base import BaseRagasEmbedding

        class RagasBgeM3Embeddings(BgeM3HttpEmbeddings, BaseRagasEmbedding):
            def __init__(self, url: str, model: str, timeout: float = 15.0, cache: Any = None) -> None:
                BgeM3HttpEmbeddings.__init__(self, url=url, model=model, timeout=timeout)
                BaseRagasEmbedding.__init__(self, cache=cache)

        return RagasBgeM3Embeddings(url=url, model=model, timeout=timeout, cache=cache)
    except Exception:
        return BgeM3HttpEmbeddings(url=url, model=model, timeout=timeout)


def build_scorers(llm: Any, embeddings: Any, requested_metrics: Sequence[str]) -> dict[str, Any]:
    """Assemble RAGAS 0.4.4 collection metrics with white-box audit hooks for Faithfulness & FactualCorrectness."""
    from ragas.metrics.collections import (
        AnswerRelevancy,
        ContextPrecision,
        ContextRecall,
        FactualCorrectness,
        Faithfulness,
    )

    class AuditedFaithfulness(Faithfulness):
        async def _create_statements(self, question: str, response: str):
            statements = await super()._create_statements(question, response)
            audit = METRIC_AUDIT.get()
            if audit is not None:
                audit["statements"] = statements
            return statements

        async def _create_verdicts(self, statements, context):
            verdicts = await super()._create_verdicts(statements, context)
            audit = METRIC_AUDIT.get()
            if audit is not None:
                audit["verdicts"] = verdicts.model_dump()
            return verdicts

    class AuditedCorrectness(FactualCorrectness):
        async def _verify_claims(self, claims, reference):
            verdicts = await super()._verify_claims(claims, reference)
            audit = METRIC_AUDIT.get()
            if audit is not None:
                audit.setdefault("verifications", []).append(verdicts.model_dump())
            return verdicts

    scorers: dict[str, Any] = {}
    for metric in requested_metrics:
        if metric == "faithfulness":
            scorers[metric] = AuditedFaithfulness(llm=llm)
        elif metric == "response_relevancy":
            scorers[metric] = AnswerRelevancy(llm=llm, embeddings=embeddings)
        elif metric == "context_precision":
            scorers[metric] = ContextPrecision(llm=llm)
        elif metric == "context_recall":
            scorers[metric] = ContextRecall(llm=llm)
        elif metric == "factual_correctness":
            scorers[metric] = AuditedCorrectness(llm=llm, mode="f1", atomicity="low", coverage="high")
    return scorers


def metric_arguments(metric_name: str, sample: EvalSampleData) -> dict[str, Any] | None:
    """Assemble metric input kwargs or return None if preconditions (reference / retrieved_contexts) are missing."""
    clean_contexts = [ctx for ctx in sample.retrieved_contexts if isinstance(ctx, str) and ctx.strip()]
    has_ref = bool(sample.reference and sample.reference.strip())
    is_faq_direct = sample.actual_channel == "FAQ_DIRECT" or sample.status == "FAQ"

    if metric_name in REFERENCE_METRICS and not has_ref:
        return None
    if metric_name in CONTEXT_METRICS and (not clean_contexts or is_faq_direct):
        return None

    if metric_name == "faithfulness":
        return {
            "user_input": sample.user_input,
            "response": sample.response,
            "retrieved_contexts": clean_contexts,
        }
    if metric_name == "response_relevancy":
        return {
            "user_input": sample.user_input,
            "response": sample.response,
        }
    if metric_name in ("context_precision", "context_recall"):
        return {
            "user_input": sample.user_input,
            "retrieved_contexts": clean_contexts,
            "reference": sample.reference.strip(),
        }
    if metric_name == "factual_correctness":
        return {
            "response": sample.response,
            "reference": sample.reference.strip(),
        }
    return None


async def score_samples_with_scorers(
    samples: Sequence[EvalSampleData],
    scorers: dict[str, Any],
    *,
    timeout_seconds: float = 120.0,
    concurrency: int = 2,
) -> list[SampleEvalOutcome]:
    """Score a batch of samples concurrently, isolating per-metric errors without leaking secrets or raw text."""
    eff_concurrency = max(1, min(8, int(concurrency or 2)))
    eff_timeout = max(1.0, float(timeout_seconds or 120.0))
    semaphore = asyncio.Semaphore(eff_concurrency)
    metric_names = list(scorers.keys())

    async def score_one(sample: EvalSampleData) -> SampleEvalOutcome:
        outcome = SampleEvalOutcome(id=sample.id)
        eff_behavior = (sample.expected_behavior or "ANSWER").strip().upper()
        eff_status = (sample.status or "GENERATED").strip().upper()

        if eff_status in {"RETRIEVAL_ERROR", "MODEL_TIMEOUT", "MODEL_ERROR", "FALLBACK"}:
            outcome.review = "GENERATION_FAILURE"
            outcome.null_metrics = list(metric_names)
            return outcome
        if eff_behavior != "ANSWER" or eff_status == "NO_EVIDENCE":
            outcome.review = "MANUAL"
            outcome.null_metrics = list(metric_names)
            return outcome
        if eff_status not in {"GENERATED", "FAQ"} or not sample.response.strip():
            outcome.review = "GENERATION_FAILURE"
            outcome.null_metrics = list(metric_names)
            return outcome

        async with semaphore:
            for name, scorer in scorers.items():
                args = metric_arguments(name, sample)
                if args is None:
                    outcome.null_metrics.append(name)
                    continue
                started = time.monotonic()
                audit: dict[str, Any] = {}
                token = METRIC_AUDIT.set(audit)
                try:
                    raw = await asyncio.wait_for(scorer.ascore(**args), eff_timeout)
                    val = float(getattr(raw, "value", raw))
                    if not math.isfinite(val) or not (0.0 <= val <= 1.0):
                        raise ValueError("invalid metric range")
                    outcome.scores[name] = round(val, 6)
                except asyncio.CancelledError:
                    raise
                except Exception as exc:
                    outcome.null_metrics.append(name)
                    outcome.errors[name] = type(exc).__name__
                    logger.warning(
                        "RAGAS metric scoring error sampleId=%s metric=%s errorType=%s",
                        sample.id,
                        name,
                        type(exc).__name__,
                    )
                finally:
                    METRIC_AUDIT.reset(token)
                    if audit:
                        outcome.metric_details[name] = audit
                outcome.metric_seconds[name] = round(time.monotonic() - started, 3)

        return outcome

    return list(await asyncio.gather(*(score_one(s) for s in samples)))


class RagasRunner:
    """Stateful RAGAS 0.4.4 evaluation runner managing disk caches and gRPC request/response conversion."""

    def __init__(
        self,
        config: AppConfig,
        *,
        settings_override: dict[str, Any] | None = None,
        scorers_factory: Any = None,
    ) -> None:
        self.config = config
        self.settings = settings_override or judge_settings_from_config(config)
        self._scorers_factory = scorers_factory
        self._caches: dict[str, Any] = {}

    @property
    def judge_fingerprint(self) -> str:
        return judge_signature(self.settings)["fingerprint"]

    @property
    def is_judge_configured(self) -> bool:
        key = str(self.settings.get("api_key") or "").strip()
        return bool(key) and not key.startswith("${")

    def _get_cache(self, fp_key: str) -> Any:
        cached = self._caches.get(fp_key)
        if cached is not None:
            return cached
        from ragas.cache import DiskCacheBackend

        cache_path = Path(self.settings["cache_dir"]) / fp_key
        cache_path.mkdir(parents=True, exist_ok=True)
        backend = DiskCacheBackend(str(cache_path))
        self._caches[fp_key] = backend
        return backend

    @staticmethod
    def _coerce_sample(raw: ai_engine_pb2.EvalSampleInput | dict[str, Any]) -> EvalSampleData:
        if isinstance(raw, dict):
            return EvalSampleData(
                id=str(raw.get("id") or ""),
                user_input=str(raw.get("user_input") or ""),
                response=str(raw.get("response") or ""),
                retrieved_contexts=list(raw.get("retrieved_contexts") or []),
                reference=str(raw.get("reference") or ""),
                expected_behavior=str(raw.get("expected_behavior") or "ANSWER"),
                status=str(raw.get("status") or "GENERATED"),
                actual_channel=str(raw.get("actual_channel") or "RAG_DOC"),
            )
        return EvalSampleData(
            id=raw.id,
            user_input=raw.user_input,
            response=raw.response,
            retrieved_contexts=list(raw.retrieved_contexts),
            reference=raw.reference,
            expected_behavior=raw.expected_behavior or "ANSWER",
            status=raw.status or "GENERATED",
            actual_channel=raw.actual_channel or "RAG_DOC",
        )

    async def score_batch(
        self,
        request: ai_engine_pb2.ScoreRagBatchRequest,
        *,
        scorers_override: dict[str, Any] | None = None,
    ) -> ai_engine_pb2.ScoreRagBatchResponse:
        raw_metrics = list(request.metrics) if request.metrics else list(ALL_METRICS)
        requested = [m for m in raw_metrics if m in ALL_METRICS]
        if not requested:
            raise ValueError("At least one supported RAGAS metric must be selected")

        samples = [self._coerce_sample(s) for s in request.samples]
        sig = judge_signature(self.settings, requested)
        timeout_sec = request.timeout_seconds if request.timeout_seconds > 0 else 120.0
        concurrency = request.concurrency if request.concurrency > 0 else 2

        if scorers_override is not None:
            active_scorers = {m: scorers_override[m] for m in requested if m in scorers_override}
            outcomes = await score_samples_with_scorers(
                samples,
                active_scorers,
                timeout_seconds=timeout_sec,
                concurrency=concurrency,
            )
        elif self._scorers_factory is not None:
            active_scorers = self._scorers_factory(requested)
            outcomes = await score_samples_with_scorers(
                samples,
                active_scorers,
                timeout_seconds=timeout_sec,
                concurrency=concurrency,
            )
        else:
            if not self.is_judge_configured:
                raise RuntimeError("RAGAS_JUDGE_API_KEY is not configured")
            import instructor
            from openai import AsyncOpenAI
            from ragas.llms import llm_factory

            cache = self._get_cache(sig["fingerprint"])
            mode = instructor.Mode.JSON if self.settings["mode"] == "json" else instructor.Mode.MD_JSON
            llm_kwargs = judge_llm_kwargs(self.settings, mode, cache)
            embeddings = build_ragas_embeddings(
                url=self.settings["embedding_url"],
                model=self.settings["embedding_model"],
            )

            async with AsyncOpenAI(
                api_key=self.settings["api_key"],
                base_url=self.settings["base_url"],
                timeout=60.0,
                max_retries=1,
            ) as client:
                llm = llm_factory(self.settings["model"], client=client, **llm_kwargs)
                scorers = build_scorers(llm, embeddings, requested)
                outcomes = await score_samples_with_scorers(
                    samples,
                    scorers,
                    timeout_seconds=timeout_sec,
                    concurrency=concurrency,
                )

        pb_results: list[ai_engine_pb2.EvalSampleScore] = []
        for out in outcomes:
            details_payload: dict[str, Any] = dict(out.metric_details)
            if out.metric_seconds:
                details_payload["_metric_seconds"] = out.metric_seconds
            pb_results.append(
                ai_engine_pb2.EvalSampleScore(
                    id=out.id,
                    scores=out.scores,
                    null_metrics=out.null_metrics,
                    errors=out.errors,
                    metric_details_json=json.dumps(details_payload, ensure_ascii=False),
                    review=out.review,
                )
            )

        return ai_engine_pb2.ScoreRagBatchResponse(
            judge_config_json=json.dumps(sig, ensure_ascii=False),
            judge_fingerprint=sig["fingerprint"],
            results=pb_results,
        )
