"""Hybrid RAG retriever: query rewrite, FAQ bridge merging, PGVector recall, and BGE reranking."""
from __future__ import annotations

import asyncio
import json
import logging
import math
import re
import time
from collections.abc import Awaitable, Sequence
from dataclasses import dataclass, field, replace
from typing import Any

from psycopg import Error as PsycopgError

from app.agent.prompts import DEFAULT_PROMPTS
from app.clients.bge_models import BgeModelsClient
from app.clients.llm import LLMClient, parse_json_object_loose
from app.config import AppConfig
from app.rag.pgvector_store import ChildScoreHit, PgVectorStore, fuse_child_scores

logger = logging.getLogger("omnidesk.rag.retriever")

_WS_RE = re.compile(r"\s+")
_AMBIGUOUS_PRONOUN_RE = re.compile(r"(它|这个|那个|这种|刚才|上面|那如果|怎么弄|如何处理|支持吗|限制呢|多少钱)")


@dataclass(slots=True)
class FaqCandidateInput:
    """Normalized FAQ gray-zone candidate passed from Go gateway."""

    faq_id: str
    product: str = ""
    question: str = ""
    answer_short: str = ""
    answer_detail: str = ""
    source_url: str = ""
    source_article: str = ""
    score: float = 0.0


@dataclass(slots=True)
class RetrievedHit:
    """Single retrieved knowledge document or bridged FAQ item."""

    doc_id: str
    title: str
    url: str
    product: str
    snippet: str
    score: float


@dataclass(slots=True)
class RetrievalOutcome:
    """Complete hybrid retrieval result backing `SearchKnowledgeResponse` and `search_knowledge` tool."""

    hits: list[RetrievedHit] = field(default_factory=list)
    rewritten_queries: list[str] = field(default_factory=list)
    rerank_status: str = "NOT_APPLICABLE"
    elapsed_ms: int = 0
    rerank_ms: int = 0
    index_signature: str = ""
    retrieved_contexts_json: str = "[]"
    faq_bridged: bool = False
    unavailable: bool = False
    effective_strategy: str = "DIRECT"


def normalize_source_doc_id(doc_id: str) -> str:
    """Ensure `doc:` or `faq:` prefix without duplicating prefixes, stripping `#pN` chunk suffix."""
    raw = (doc_id or "").strip()
    if not raw:
        return ""
    hash_pos = raw.find("#")
    if hash_pos > 0:
        raw = raw[:hash_pos]
    if raw.startswith("faq:") or raw.startswith("doc:"):
        return raw
    return f"doc:{raw}"


def format_faq_candidate_body(item: FaqCandidateInput) -> str:
    """Format a gray-zone FAQ candidate into standard rerankable & citable RAG evidence text."""
    short_ans = (item.answer_short or "").strip()
    detail_ans = (item.answer_detail or "").strip()
    if not short_ans and not detail_ans:
        return ""
    parts: list[str] = []
    if item.question and item.question.strip():
        parts.append(f"常见问题：{item.question.strip()}")
    if short_ans:
        parts.append(f"标准答案：{short_ans}")
    if detail_ans and detail_ans != short_ans:
        parts.append(f"详细说明：{detail_ans}")
    return "\n".join(parts)


def merge_branches_rrf(branches: Sequence[Sequence[RetrievedHit]]) -> list[RetrievedHit]:
    """Merge multi-query and FAQ bridge hit lists via Reciprocal Rank Fusion (`1 / (1 + rank)`)."""
    non_empty = [b for b in branches if b]
    if not non_empty:
        return []
    if len(non_empty) == 1:
        return list(non_empty[0])

    merged: dict[str, RetrievedHit] = {}
    for branch in non_empty:
        seen_ids: set[str] = set()
        seen_texts: set[str] = set()
        for hit in branch:
            text = _WS_RE.sub(" ", hit.snippet).strip()
            if not hit.doc_id or not text or hit.doc_id in seen_ids or text in seen_texts:
                continue
            seen_ids.add(hit.doc_id)
            seen_texts.add(text)
            if text not in merged:
                merged[text] = replace(hit, score=0.0)
            merged[text].score += 1.0 / (1 + len(seen_ids))
    return sorted(merged.values(), key=lambda hit: (-hit.score, hit.doc_id))


def cover_multiple_products(
    ranked_hits: Sequence[RetrievedHit],
    requested_products: set[str],
    top_k: int,
) -> list[RetrievedHit]:
    """Ensure top-1 coverage for each explicitly mentioned product before filling remaining `top_k` slots."""
    if top_k <= 0:
        return []
    if len(requested_products) <= 1 or len(ranked_hits) <= top_k:
        return list(ranked_hits[:top_k])
    covered: set[str] = set()
    selected_indices: set[int] = set()
    for idx, hit in enumerate(ranked_hits):
        if hit.product in requested_products and hit.product not in covered:
            covered.add(hit.product)
            selected_indices.add(idx)
            if len(selected_indices) >= top_k:
                break
    for idx in range(len(ranked_hits)):
        if len(selected_indices) >= top_k:
            break
        selected_indices.add(idx)
    return [ranked_hits[idx] for idx in range(len(ranked_hits)) if idx in selected_indices]


def serialize_retrieved_contexts(hits: Sequence[RetrievedHit]) -> str:
    """Serialize hits to `retrieved_contexts_json` matching `RagEvalContextSnippetBO` JSON format."""
    payload = [
        {
            "docId": h.doc_id,
            "product": h.product,
            "title": h.title,
            "sourceUrl": h.url,
            "text": h.snippet,
            "score": round(h.score, 6) if math.isfinite(h.score) else 0.0,
        }
        for h in hits
    ]
    return json.dumps(payload, ensure_ascii=False)


def _faq_candidate(raw: object) -> FaqCandidateInput:
    if isinstance(raw, FaqCandidateInput):
        return raw

    def get(key: str) -> object:
        return raw.get(key) if isinstance(raw, dict) else getattr(raw, key, None)

    def text(key: str) -> str:
        value = get(key)
        return value if isinstance(value, str) else ""

    score = get("score")
    return FaqCandidateInput(
        faq_id=text("faq_id"), question=text("question"), product=text("product"),
        answer_short=text("answer_short"), answer_detail=text("answer_detail"),
        source_url=text("source_url"), source_article=text("source_article"),
        score=float(score) if isinstance(score, (float, int)) and math.isfinite(score) else 0.0,
    )


def coerce_faq_candidates(raw_candidates: Sequence[Any] | None) -> list[FaqCandidateInput]:
    """Normalize protobuf or dict input without stringifying nested objects."""
    return [_faq_candidate(raw) for raw in raw_candidates or ()]


@dataclass(slots=True)
class _QueryPlan:
    strategy: str
    queries: list[str]
    hyde_passage: str = ""


def _outcome(
    hits: Sequence[RetrievedHit], plan: _QueryPlan, started: float, signature: str,
    *, failed: bool = False, status: str = "NOT_APPLICABLE", rerank_ms: int = 0,
) -> RetrievalOutcome:
    final = [replace(hit, doc_id=normalize_source_doc_id(hit.doc_id)) for hit in hits]
    return RetrievalOutcome(
        hits=final,
        rewritten_queries=plan.queries,
        rerank_status=status,
        elapsed_ms=int((time.perf_counter() - started) * 1000),
        rerank_ms=rerank_ms,
        index_signature=signature,
        retrieved_contexts_json=serialize_retrieved_contexts(final),
        faq_bridged=any(h.doc_id.startswith("faq:") for h in final),
        unavailable=failed and not final,
        effective_strategy=plan.strategy,
    )


def _product_scope(query: str, products: set[str]) -> str | None:
    explicit = {p for p in products if p and p in query}
    matches = explicit or {p for p in products if p.startswith("飞书") and len(p) > 2 and p[2:] in query}
    return next(iter(matches)) if len(matches) == 1 else None


async def _recall_branch(
    name: str, request: Awaitable[list[ChildScoreHit]],
) -> list[ChildScoreHit] | None:
    try:
        return await request
    except (PsycopgError, OSError, RuntimeError) as exc:
        logger.warning("Recall branch unavailable", extra={"branch": name, "error_type": type(exc).__name__})
        return None


class KnowledgeRetriever:
    """End-to-end async RAG retriever combining query rewrite, PGVector hybrid search, FAQ bridge, and reranker."""

    def __init__(
        self,
        config: AppConfig,
        bge_client: BgeModelsClient,
        pg_store: PgVectorStore,
        llm_client: LLMClient | None = None,
    ) -> None:
        self.config = config
        self.bge_client = bge_client
        self.pg_store = pg_store
        self.llm_client = llm_client

    async def rewrite_queries(
        self,
        query: str,
        previous_question: str = "",
        *,
        rewrite_prompt: str | None = None,
    ) -> list[str]:
        """Rewrite user question into 1-2 standalone search queries, falling back gracefully on timeout/offline."""
        clean_q = (query or "").strip()
        if not clean_q:
            return []
        clean_prev = (previous_question or "").strip()

        needs_rewrite = self.config.rag_query_rewrite_enabled and (
            bool(clean_prev) or len(clean_q) <= 10 or bool(_AMBIGUOUS_PRONOUN_RE.search(clean_q))
        )
        if needs_rewrite and self.llm_client is not None and self.llm_client.is_chat_configured:
            sys_prompt = (rewrite_prompt or DEFAULT_PROMPTS["QUERY_REWRITE"]).strip()
            user_content = (
                f"上文用户问题：{clean_prev}\n当前用户问题：{clean_q}"
                if clean_prev
                else f"当前用户问题：{clean_q}"
            )
            outcome = await self.llm_client.complete_chat(
                [
                    {"role": "system", "content": sys_prompt},
                    {"role": "user", "content": user_content},
                ],
                temperature=0.1,
                max_tokens=160,
                enable_thinking=False,
                timeout=3.0,
            )
            if outcome.ok and outcome.text:
                parsed = parse_json_object_loose(outcome.text)
                if parsed:
                    queries = list(dict.fromkeys(
                        value.strip()[:120] for key in ("query", "alternative")
                        if isinstance((value := parsed.get(key)), str) and value.strip()
                    ))
                    if queries:
                        return queries

        # Deterministic contextual expansion if previous_question exists and query is short/pronoun-heavy
        if clean_prev and (len(clean_q) <= 12 or _AMBIGUOUS_PRONOUN_RE.search(clean_q)):
            combined = f"{clean_prev} {clean_q}".strip()[:140]
            if combined != clean_q:
                return [clean_q, combined]
        return [clean_q]

    async def _generate_hyde_passage(self, query: str, hyde_prompt: str | None = None) -> str:
        if self.llm_client is None or not self.llm_client.is_chat_configured:
            return ""
        sys_prompt = (hyde_prompt or DEFAULT_PROMPTS["HYDE_GENERATE"]).strip()
        outcome = await self.llm_client.complete_chat(
            [
                {"role": "system", "content": sys_prompt},
                {"role": "user", "content": query.strip()},
            ],
            temperature=0.2,
            max_tokens=140,
            enable_thinking=False,
            timeout=3.5,
        )
        return outcome.text.strip() if outcome.ok and outcome.text else ""

    async def _plan(
        self, query: str, previous: str, strategy: str, step_back: str, rewrite: bool,
        prompts: dict[str, str],
    ) -> _QueryPlan:
        if strategy == "STEP_BACK" and step_back and step_back != query:
            return _QueryPlan(strategy, [query, step_back])
        if strategy == "HYDE":
            passage = await self._generate_hyde_passage(query, prompts.get("HYDE_GENERATE"))
            return _QueryPlan(strategy if passage else "DIRECT", [query], passage)
        if rewrite:
            queries = await self.rewrite_queries(query, previous, rewrite_prompt=prompts.get("QUERY_REWRITE"))
            return _QueryPlan("DIRECT", queries or [query])
        return _QueryPlan("DIRECT", [query])

    async def _recall_single_query(
        self, query_text: str, scoped_product: str | None, limit: int,
    ) -> tuple[list[RetrievedHit], bool]:
        emb = await self.bge_client.embed_one(query_text)
        if emb is None:
            return [], True
        # A failed route is distinct from a successful empty list. Either route can recover a parent.
        async with asyncio.TaskGroup() as group:
            dense = group.create_task(_recall_branch(
                "dense", self.pg_store.search_dense(emb.dense, product=scoped_product),
            ))
            sparse = group.create_task(_recall_branch(
                "sparse", self.pg_store.search_sparse(emb.sparse, product=scoped_product),
            )) if emb.sparse else None
        dense_hits = dense.result()
        sparse_hits = sparse.result() if sparse else []
        failed = dense_hits is None or sparse_hits is None
        cfg = self.config
        fused = fuse_child_scores(
            dense_hits or [], sparse_hits or [], dense_weight=cfg.rag_dense_weight,
            sparse_weight=cfg.rag_sparse_weight, sparse_norm_floor=cfg.rag_sparse_norm_floor,
            second_child_bonus=cfg.rag_second_child_bonus,
        )[:limit * 2]
        if not fused:
            return [], failed
        try:
            parents = await self.pg_store.find_parents_by_ids([item.parent_id for item in fused])
        except (PsycopgError, OSError, RuntimeError) as exc:
            logger.warning("Parent lookup failed", extra={"error_type": type(exc).__name__})
            return [], True

        hits: list[RetrievedHit] = []
        seen: set[str] = set()
        for item in fused:
            parent = parents.get(item.parent_id)
            if parent is None:
                continue
            normalized = _WS_RE.sub(" ", parent.content).strip()
            if not normalized or normalized in seen:
                continue
            seen.add(normalized)
            hits.append(RetrievedHit(
                parent.parent_id, parent.title, parent.source_url, parent.product, parent.content, item.score,
            ))
            if len(hits) >= limit:
                break
        return hits, failed

    @staticmethod
    def _build_faq_hits(
        faq_candidates: Sequence[FaqCandidateInput],
        product_filter: str | None,
        limit: int = 3,
    ) -> list[RetrievedHit]:
        hits: list[RetrievedHit] = []
        for item in faq_candidates[: max(limit * 2, limit)]:
            if not item.faq_id:
                continue
            if product_filter and item.product and item.product != product_filter:
                continue
            body = format_faq_candidate_body(item)
            if not body:
                continue
            hits.append(
                RetrievedHit(
                    doc_id="faq:" + item.faq_id.removeprefix("faq:"),
                    title=item.question or item.source_article or item.faq_id,
                    url=item.source_url or "",
                    product=item.product or "",
                    snippet=body,
                    score=item.score if math.isfinite(item.score) else 0.0,
                )
            )
            if len(hits) >= limit:
                break
        return hits

    async def _rerank(
        self, query: str, candidates: list[RetrievedHit], limit: int,
    ) -> tuple[list[RetrievedHit], str, int]:
        requested = {
            hit.product for hit in candidates if hit.product and _product_scope(query, {hit.product})
        }
        start = time.perf_counter()
        ranked = await self.bge_client.rerank(
            query, [hit.snippet for hit in candidates],
            top_n=len(candidates) if len(requested) > 1 else limit,
        )
        elapsed = int((time.perf_counter() - start) * 1000)
        ordered: list[RetrievedHit] = []
        used: set[int] = set()
        for row in ranked or ():
            if row.index in used or not 0 <= row.index < len(candidates) or not math.isfinite(row.relevance_score):
                continue
            used.add(row.index)
            ordered.append(replace(candidates[row.index], score=row.relevance_score))
        selected = cover_multiple_products(ordered or candidates, requested, limit)
        return selected, "OK" if ordered else "FALLBACK", elapsed

    async def search(
        self,
        query: str,
        *,
        previous_question: str = "",
        product: str = "",
        top_k: int | None = None,
        faq_candidates: Sequence[Any] | None = None,
        strategy: str = "DIRECT",
        scope: str = "ALL",
        sub_queries: Sequence[str] | None = None,
        step_back_query: str = "",
        system_prompts: dict[str, str] | None = None,
        enable_rewrite: bool = True,
    ) -> RetrievalOutcome:
        started = time.perf_counter()
        query = query.strip()
        if not query:
            return RetrievalOutcome()
        limit = max(1, top_k or self.config.rag_top_k)
        scope = scope.strip().upper()
        strategy = strategy.strip().upper()
        if strategy not in {"DECOMPOSE", "STEP_BACK", "HYDE"}:
            strategy = "DIRECT"

        async with asyncio.TaskGroup() as group:
            products_task = group.create_task(self.pg_store.list_products())
            signature_task = group.create_task(self.pg_store.get_active_signature())
        known = products_task.result()
        explicit = product.strip() or None
        if known and explicit not in known:
            explicit = None
        signature = signature_task.result() or self.pg_store.current_target_signature(self.bge_client)
        faqs = [] if scope == "DOC_ONLY" else coerce_faq_candidates(faq_candidates)
        if scope == "FAQ_ONLY":
            hits = self._build_faq_hits(faqs, explicit, limit)
            return _outcome(hits, _QueryPlan(strategy, [query]), started, signature)

        if strategy == "DECOMPOSE":
            parts = list(dict.fromkeys(q.strip() for q in sub_queries or () if q and q.strip()))[:3]
            if len(parts) > 1:
                async with asyncio.TaskGroup() as group:
                    tasks = [
                        group.create_task(self.search(
                            q, product=explicit or "", top_k=limit, faq_candidates=faqs,
                            scope=scope, enable_rewrite=False,
                        ))
                        for q in parts
                    ]
                results = [task.result() for task in tasks]
                merged = merge_branches_rrf([result.hits for result in results])
                statuses = {result.rerank_status for result in results}
                status = next((s for s in ("OK", "FALLBACK") if s in statuses), "NOT_APPLICABLE")
                return _outcome(
                    merged[:limit], _QueryPlan(strategy, parts), started, signature,
                    status=status, rerank_ms=max(result.rerank_ms for result in results),
                    failed=all(result.unavailable for result in results),
                )

        plan = await self._plan(
            query, previous_question, strategy, step_back_query.strip(), enable_rewrite, system_prompts or {},
        )
        scoped = explicit or _product_scope(query, known)
        candidate_limit = max(limit, self.config.rag_candidate_top_k)
        # Only the retriever sees the hypothetical passage. Never rank or cite it as evidence.
        recall_queries = [*plan.queries]
        if plan.hyde_passage:
            recall_queries.append(plan.hyde_passage)
        async with asyncio.TaskGroup() as group:
            recalls = [
                group.create_task(self._recall_single_query(q, scoped, candidate_limit))
                for q in recall_queries
            ]
        branches = [task.result() for task in recalls]
        faq_hits = self._build_faq_hits(faqs, scoped)
        candidates = merge_branches_rrf([*(hits for hits, _ in branches), faq_hits])
        if scoped:
            candidates = [hit for hit in candidates if not hit.product or hit.product == scoped]
        candidates = candidates[:self.config.rag_rerank_max_candidates]
        if not candidates:
            return _outcome([], plan, started, signature, failed=any(failed for _, failed in branches))
        selected, status, elapsed = await self._rerank(query, candidates, limit)
        return _outcome(selected, plan, started, signature, status=status, rerank_ms=elapsed)
