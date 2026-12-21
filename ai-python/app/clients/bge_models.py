"""Async httpx client for the local BGE model server (:18080)."""
from __future__ import annotations

import asyncio
import logging
import math
from collections.abc import Callable
from dataclasses import dataclass
from typing import Any, TypeVar

import httpx

from app.clients import _LazyResource
from app.config import AppConfig

logger = logging.getLogger("omnidesk.clients.bge")


@dataclass(slots=True)
class EmbeddingResult:
    """Single text embedding containing L2-normalized dense vector and pruned sparse terms."""

    dense: list[float]
    sparse: list[tuple[int, float]]

    @property
    def sparse_dict(self) -> dict[int, float]:
        return dict(self.sparse)


@dataclass(slots=True)
class RerankHit:
    """Single reranked document index and normalized relevance score."""

    index: int
    relevance_score: float


@dataclass(slots=True)
class BertIntentResult:
    """Binary intent classification result from :18080/v1/classify."""

    label: str
    domain_score: float
    general_score: float
    model: str = ""
    elapsed_ms: int = 0


_Result = TypeVar("_Result")


def _number(value: object) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float, str)):
        raise ValueError("Expected numeric model output")
    number = float(value)
    if not math.isfinite(number):
        raise ValueError("Non-finite model output")
    return number


def _index(value: object) -> int:
    if isinstance(value, str) and value.isdecimal():
        value = int(value)
    if type(value) is not int or not 0 <= value <= 2**31 - 1:
        raise ValueError("Invalid model index")
    return value


def _probability(value: object) -> float:
    return max(0.0, min(1.0, _number(value)))


def normalize_dense_vector(raw_vec: list[Any], expected_dim: int = 1024) -> list[float]:
    if not isinstance(raw_vec, list) or (expected_dim > 0 and len(raw_vec) != expected_dim):
        raise ValueError("dense dimension mismatch")
    vector = [_number(v) for v in raw_vec]
    norm = math.hypot(*vector)
    if not math.isfinite(norm):
        raise ValueError("Invalid dense vector norm")
    return [v / norm for v in vector] if norm else vector


def filter_sparse_terms(
    raw_terms: list[dict[str, Any]] | None,
    min_weight: float = 0.05,
    max_terms: int = 256,
) -> list[tuple[int, float]]:
    """Keep the strongest weight per token, with stable truncation at the cutoff."""
    terms: dict[int, float] = {}
    for entry in raw_terms or ():
        if not isinstance(entry, dict):
            continue
        try:
            token, weight = _index(entry.get("index")), _number(entry.get("value"))
        except (ValueError, OverflowError):
            continue
        if weight >= min_weight and weight > terms.get(token, -math.inf):
            terms[token] = weight
    ordered = sorted(terms.items(), key=lambda pair: (-pair[1], pair[0]))
    return ordered[:max_terms] if max_terms > 0 else ordered


def _parse_intent(body: dict[str, Any]) -> BertIntentResult:
    domain = _probability(body["domain_score"])
    general = _probability(body.get("general_score", 1 - domain))
    label = body.get("label") or ("DOMAIN_KNOWLEDGE" if domain >= general else "GENERAL")
    model = body.get("model", "")
    if not isinstance(label, str) or not isinstance(model, str):
        raise ValueError("Invalid intent response")
    return BertIntentResult(label.strip().upper(), domain, general, model, _index(body.get("elapsed_ms", 0)))


class BgeModelsClient:
    """Reuse one connection pool. Only ingestion retries transient failures."""

    def __init__(
        self,
        config: AppConfig,
        http_client: httpx.AsyncClient | None = None,
    ) -> None:
        self.config = config
        self.base_url = config.rag_models_base_url.rstrip("/")
        self._external = http_client
        self._pool = _LazyResource(
            lambda: httpx.AsyncClient(base_url=self.base_url),
            lambda client: client.aclose(),
        )

    async def close(self) -> None:
        await self._pool.close()

    def embedding_fingerprint(self) -> str:
        return (
            f"bge-m3/{self.config.rag_embed_model}/{self.config.rag_embed_dim}"
            f"/{self.config.rag_sparse_min_weight}/{self.config.rag_sparse_max_terms}"
        )

    async def _request(
        self, path: str, timeout: float, parse: Callable[[dict[str, Any]], _Result],
        payload: dict[str, object] | None = None, *, attempts: int = 1,
    ) -> _Result | None:
        client = self._external or await self._pool.get()
        for attempt in range(attempts):
            try:
                response = await client.request(
                    "GET" if payload is None else "POST", path, json=payload,
                    timeout=httpx.Timeout(timeout, connect=min(2.0, timeout)),
                )
                response.raise_for_status()
            except httpx.HTTPError as exc:
                status = exc.response.status_code if isinstance(exc, httpx.HTTPStatusError) else None
                retryable = status is None or status == 429 or status >= 500
                if retryable and attempt + 1 < attempts:
                    await asyncio.sleep(0.5 * 2**attempt)
                    continue
                logger.warning("BGE request failed", extra={
                    "endpoint": path, "status": status, "error_type": type(exc).__name__,
                })
                return None
            try:
                body = response.json()
                if not isinstance(body, dict):
                    raise ValueError("Model response must be an object")
                return parse(body)
            except (ValueError, KeyError, OverflowError) as exc:
                logger.warning("Invalid BGE response", extra={"endpoint": path, "error_type": type(exc).__name__})
                return None
        return None

    async def health(self, timeout: float = 1.5) -> dict[str, Any] | None:
        return await self._request("/health", timeout, lambda data: data)

    async def embed_one(
        self,
        text: str,
        *,
        return_dense: bool = True,
        return_sparse: bool = True,
        timeout: float | None = None,
    ) -> EmbeddingResult | None:
        if not text or not text.strip():
            return None
        results = await self.embed(text, return_dense=return_dense, return_sparse=return_sparse, timeout=timeout)
        return results[0] if results else None

    async def embed(
        self,
        texts: list[str] | str,
        *,
        return_dense: bool = True,
        return_sparse: bool = True,
        timeout: float | None = None,
        is_ingest: bool = False,
    ) -> list[EmbeddingResult] | None:
        """Preserve input order across length buckets and out-of-order model responses."""
        cfg = self.config
        raw = [texts] if isinstance(texts, str) else texts
        items = [text if isinstance(text, str) and text.strip() else " " for text in raw]
        batch_size = max(1, cfg.rag_embed_batch_size)
        deadline = timeout or (cfg.rag_embed_ingest_timeout_seconds if is_ingest else cfg.rag_embed_timeout_seconds)
        order = list(range(len(items)))
        if len(items) > batch_size:
            order.sort(key=lambda i: len(items[i]))
        results: dict[int, EmbeddingResult] = {}

        def parse_batch(body: dict[str, Any]) -> dict[int, EmbeddingResult]:
            data = body["data"]
            if not isinstance(data, list) or len(data) != len(indices):
                raise ValueError("Embedding count mismatch")
            batch: dict[int, EmbeddingResult] = {}
            for pos, item in enumerate(data):
                if not isinstance(item, dict):
                    raise ValueError("Invalid embedding")
                idx = _index(item.get("index", pos))
                if idx >= len(indices) or indices[idx] in batch:
                    raise ValueError("Invalid or duplicate embedding index")
                terms = item.get("sparse_embedding") or []
                if return_sparse and not isinstance(terms, list):
                    raise ValueError("Invalid sparse embedding")
                batch[indices[idx]] = EmbeddingResult(
                    normalize_dense_vector(item["embedding"], cfg.rag_embed_dim) if return_dense else [],
                    filter_sparse_terms(terms, cfg.rag_sparse_min_weight, cfg.rag_sparse_max_terms)
                    if return_sparse else [],
                )
            return batch

        for start in range(0, len(items), batch_size):
            indices = order[start:start + batch_size]
            payload: dict[str, object] = {
                "model": cfg.rag_embed_model,
                "input": [items[i] for i in indices],
                "return_dense": return_dense,
                "return_sparse": return_sparse,
            }
            batch = await self._request("/v1/embeddings", deadline, parse_batch, payload, attempts=3 if is_ingest else 1)
            if batch is None:
                return None
            results.update(batch)
        return [results[i] for i in range(len(items))]

    async def rerank(
        self,
        query: str,
        documents: list[str],
        *,
        top_n: int | None = None,
        timeout: float | None = None,
    ) -> list[RerankHit] | None:
        if not query.strip() or not documents:
            return []
        payload: dict[str, object] = {
            "model": self.config.rag_rerank_model, "query": query.strip(), "documents": documents,
        }
        limit = top_n if top_n and top_n > 0 else None
        if limit:
            payload["top_n"] = limit

        def parse(body: dict[str, Any]) -> list[RerankHit]:
            if not isinstance(body["results"], list):
                raise ValueError("Invalid rerank results")
            scores: dict[int, float] = {}
            for row in body["results"]:
                if not isinstance(row, dict):
                    continue
                try:
                    idx = _index(row.get("index"))
                    score = _probability(row.get("relevance_score"))
                except (ValueError, OverflowError):
                    continue
                if idx < len(documents):
                    scores[idx] = max(score, scores.get(idx, 0.0))
            hits = [RerankHit(index, score) for index, score in scores.items()]
            return sorted(hits, key=lambda h: (-h.relevance_score, h.index))[:limit]

        return await self._request("/v1/rerank", timeout or self.config.rag_rerank_timeout_seconds, parse, payload)

    async def classify_intent(
        self,
        text: str,
        previous_question: str = "",
        *,
        timeout: float | None = None,
    ) -> BertIntentResult | None:
        if not text.strip():
            return None
        return await self._request(
            "/v1/classify", timeout or self.config.intent_bert_timeout_seconds, _parse_intent,
            {"text": text.strip(), "previous_question": previous_question.strip()},
        )
