"""Async httpx client for the local BGE model server (:18080)."""
from __future__ import annotations

import asyncio
from dataclasses import dataclass
import logging
import math
from typing import Any

import httpx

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


def normalize_dense_vector(raw_vec: list[Any], expected_dim: int = 1024) -> list[float]:
    """Validate dimension and L2-normalize a dense float vector."""
    if not isinstance(raw_vec, list) or (expected_dim > 0 and len(raw_vec) != expected_dim):
        raise ValueError(f"dense dimension mismatch: expected={expected_dim} actual={len(raw_vec) if isinstance(raw_vec, list) else -1}")
    vec = [float(v) for v in raw_vec]
    norm_sq = 0.0
    for val in vec:
        if not math.isfinite(val):
            raise ValueError("non-finite float in dense vector")
        norm_sq += val * val
    if norm_sq > 0.0:
        norm = math.sqrt(norm_sq)
        vec = [val / norm for val in vec]
    return vec


def filter_sparse_terms(
    raw_terms: list[dict[str, Any]] | None,
    min_weight: float = 0.05,
    max_terms: int = 256,
) -> list[tuple[int, float]]:
    """Filter sparse lexical weights by `min_weight` and retain top `max_terms` sorted descending."""
    if not raw_terms:
        return []
    dedup: dict[int, float] = {}
    for entry in raw_terms:
        if not isinstance(entry, dict):
            continue
        raw_idx = entry.get("index")
        raw_val = entry.get("value")
        if raw_idx is None or raw_val is None:
            continue
        try:
            token_id = int(raw_idx)
            weight = float(raw_val)
        except (TypeError, ValueError):
            continue
        if token_id >= 0 and math.isfinite(weight) and weight >= min_weight:
            prev = dedup.get(token_id)
            if prev is None or weight > prev:
                dedup[token_id] = weight
    if not dedup:
        return []
    ordered = sorted(dedup.items(), key=lambda item: (-item[1], item[0]))
    if max_terms > 0:
        ordered = ordered[:max_terms]
    return ordered


class BgeModelsClient:
    """Resilient async client for `/v1/embeddings`, `/v1/rerank`, and `/v1/classify`."""

    def __init__(
        self,
        config: AppConfig,
        http_client: httpx.AsyncClient | None = None,
    ) -> None:
        self.config = config
        self.base_url = config.rag_models_base_url.rstrip("/")
        self._external_client = http_client is not None
        self._client = http_client or httpx.AsyncClient(
            base_url=self.base_url,
            timeout=httpx.Timeout(config.rag_embed_timeout_seconds, connect=2.0),
        )

    async def close(self) -> None:
        if not self._external_client:
            await self._client.aclose()

    def embedding_fingerprint(self) -> str:
        """Deterministic embedding parameter fingerprint stored in `rag_index_meta`."""
        return (
            f"bge-m3/{self.config.rag_embed_model}/{self.config.rag_embed_dim}"
            f"/{self.config.rag_sparse_min_weight}/{self.config.rag_sparse_max_terms}"
        )

    async def health(self, timeout: float = 1.5) -> dict[str, Any] | None:
        """Probe `:18080/health`; returns None if offline."""
        try:
            resp = await self._client.get("/health", timeout=timeout)
            if resp.status_code == 200:
                data = resp.json()
                return data if isinstance(data, dict) else {"status": "ok"}
            return None
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.debug("BGE model server health probe offline errorType=%s", type(exc).__name__)
            return None

    async def embed_one(
        self,
        text: str,
        *,
        return_dense: bool = True,
        return_sparse: bool = True,
        timeout: float | None = None,
    ) -> EmbeddingResult | None:
        """Encode a single query text; returns None if the model server is offline."""
        if not text or not text.strip():
            return None
        results = await self.embed(
            [text],
            return_dense=return_dense,
            return_sparse=return_sparse,
            timeout=timeout,
            is_ingest=False,
        )
        if not results:
            return None
        return results[0]

    async def embed(
        self,
        texts: list[str] | str,
        *,
        return_dense: bool = True,
        return_sparse: bool = True,
        timeout: float | None = None,
        is_ingest: bool = False,
    ) -> list[EmbeddingResult] | None:
        """Batch-encode texts with length bucketing; returns None when model service is unreachable."""
        items = [texts] if isinstance(texts, str) else list(texts)
        if not items:
            return []
        if any(not isinstance(t, str) or not t.strip() for t in items):
            items = [t if (isinstance(t, str) and t.strip()) else " " for t in items]

        effective_timeout = timeout or (
            self.config.rag_embed_ingest_timeout_seconds
            if is_ingest
            else self.config.rag_embed_timeout_seconds
        )
        batch_size = max(1, self.config.rag_embed_batch_size)
        max_attempts = 3 if is_ingest else 1

        if len(items) <= batch_size:
            return await self._request_embed_batch(
                items,
                return_dense=return_dense,
                return_sparse=return_sparse,
                timeout=effective_timeout,
                max_attempts=max_attempts,
            )

        # Length-sorted batching reduces transformer padding waste across large document ingests.
        order = sorted(range(len(items)), key=lambda idx: len(items[idx]))
        ordered_results: list[EmbeddingResult | None] = [None] * len(items)
        for start in range(0, len(order), batch_size):
            slice_indices = order[start : start + batch_size]
            batch_texts = [items[i] for i in slice_indices]
            encoded = await self._request_embed_batch(
                batch_texts,
                return_dense=return_dense,
                return_sparse=return_sparse,
                timeout=effective_timeout,
                max_attempts=max_attempts,
            )
            if encoded is None or len(encoded) != len(batch_texts):
                return None
            for offset, orig_idx in enumerate(slice_indices):
                ordered_results[orig_idx] = encoded[offset]

        if any(r is None for r in ordered_results):
            return None
        return [r for r in ordered_results if r is not None]

    async def _request_embed_batch(
        self,
        batch_texts: list[str],
        *,
        return_dense: bool,
        return_sparse: bool,
        timeout: float,
        max_attempts: int,
    ) -> list[EmbeddingResult] | None:
        payload = {
            "model": self.config.rag_embed_model,
            "input": batch_texts,
            "return_dense": return_dense,
            "return_sparse": return_sparse,
        }
        for attempt in range(1, max_attempts + 1):
            try:
                resp = await self._client.post("/v1/embeddings", json=payload, timeout=timeout)
                if resp.status_code != 200:
                    if attempt < max_attempts and (resp.status_code == 429 or resp.status_code >= 500):
                        await asyncio.sleep(0.5 * attempt)
                        continue
                    logger.warning(
                        "BGE embeddings returned non-200 status=%d count=%d",
                        resp.status_code,
                        len(batch_texts),
                    )
                    return None
                body = resp.json()
                data = body.get("data") if isinstance(body, dict) else None
                if not isinstance(data, list) or len(data) != len(batch_texts):
                    logger.warning("BGE embeddings count mismatch expected=%d", len(batch_texts))
                    return None
                parsed: list[EmbeddingResult | None] = [None] * len(batch_texts)
                for pos, raw_item in enumerate(data):
                    if not isinstance(raw_item, dict):
                        return None
                    idx = int(raw_item.get("index", pos))
                    if idx < 0 or idx >= len(batch_texts) or parsed[idx] is not None:
                        return None
                    dense = (
                        normalize_dense_vector(raw_item.get("embedding", []), self.config.rag_embed_dim)
                        if return_dense
                        else []
                    )
                    sparse = (
                        filter_sparse_terms(
                            raw_item.get("sparse_embedding"),
                            min_weight=self.config.rag_sparse_min_weight,
                            max_terms=self.config.rag_sparse_max_terms,
                        )
                        if return_sparse
                        else []
                    )
                    parsed[idx] = EmbeddingResult(dense=dense, sparse=sparse)
                return [item for item in parsed if item is not None]
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                if attempt < max_attempts:
                    await asyncio.sleep(0.5 * attempt)
                    continue
                logger.warning(
                    "BGE embeddings call failed (offline or error) count=%d errorType=%s",
                    len(batch_texts),
                    type(exc).__name__,
                )
                return None
        return None

    async def rerank(
        self,
        query: str,
        documents: list[str],
        *,
        top_n: int | None = None,
        timeout: float | None = None,
    ) -> list[RerankHit] | None:
        """Rerank candidate documents via `:18080/v1/rerank`; returns None if offline/error."""
        if not query or not query.strip() or not documents:
            return []
        payload: dict[str, Any] = {
            "model": self.config.rag_rerank_model,
            "query": query.strip(),
            "documents": documents,
        }
        if top_n is not None and top_n >= 1:
            payload["top_n"] = top_n
        effective_timeout = timeout or self.config.rag_rerank_timeout_seconds
        try:
            resp = await self._client.post("/v1/rerank", json=payload, timeout=effective_timeout)
            if resp.status_code != 200:
                logger.warning("BGE rerank returned status=%d docs=%d", resp.status_code, len(documents))
                return None
            body = resp.json()
            raw_results = body.get("results") if isinstance(body, dict) else None
            if not isinstance(raw_results, list):
                return None
            hits: list[RerankHit] = []
            for item in raw_results:
                if not isinstance(item, dict):
                    continue
                idx = int(item.get("index", -1))
                score = float(item.get("relevance_score", 0.0))
                if 0 <= idx < len(documents) and math.isfinite(score):
                    hits.append(RerankHit(index=idx, relevance_score=max(0.0, min(1.0, score))))
            hits.sort(key=lambda h: (-h.relevance_score, h.index))
            if top_n is not None and top_n >= 1:
                hits = hits[:top_n]
            return hits
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.warning(
                "BGE rerank call failed (offline or timeout) docs=%d errorType=%s",
                len(documents),
                type(exc).__name__,
            )
            return None

    async def classify_intent(
        self,
        text: str,
        previous_question: str = "",
        *,
        timeout: float | None = None,
    ) -> BertIntentResult | None:
        """Call `:18080/v1/classify` for fast binary BERT classification; returns None if 503/offline."""
        if not text or not text.strip():
            return None
        payload = {
            "text": text.strip(),
            "previous_question": (previous_question or "").strip(),
        }
        effective_timeout = timeout or self.config.intent_bert_timeout_seconds
        try:
            resp = await self._client.post("/v1/classify", json=payload, timeout=effective_timeout)
            if resp.status_code != 200:
                logger.debug("BGE intent classify unavailable status=%d", resp.status_code)
                return None
            body = resp.json()
            if not isinstance(body, dict):
                return None
            label = str(body.get("label", "")).strip().upper()
            domain_score = float(body.get("domain_score", 0.5))
            general_score = float(body.get("general_score", 1.0 - domain_score))
            if not math.isfinite(domain_score) or not math.isfinite(general_score):
                return None
            return BertIntentResult(
                label=label or ("DOMAIN_KNOWLEDGE" if domain_score >= general_score else "GENERAL"),
                domain_score=max(0.0, min(1.0, domain_score)),
                general_score=max(0.0, min(1.0, general_score)),
                model=str(body.get("model", "")),
                elapsed_ms=int(body.get("elapsed_ms", 0)),
            )
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.debug("BGE intent classify offline errorType=%s", type(exc).__name__)
            return None
