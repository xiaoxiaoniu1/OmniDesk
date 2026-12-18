"""Hybrid RAG retriever: query rewrite, FAQ bridge merging, PGVector recall, and BGE reranking."""
from __future__ import annotations

import asyncio
from collections.abc import Sequence
from dataclasses import dataclass, field
import json
import logging
import re
import time
from typing import Any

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

    merged: dict[str, tuple[RetrievedHit, float]] = {}
    for branch in non_empty:
        seen_ids: set[str] = set()
        rank = 0
        for hit in branch:
            if not hit.doc_id or not hit.snippet or hit.doc_id in seen_ids:
                continue
            seen_ids.add(hit.doc_id)
            rank += 1
            rrf_delta = 1.0 / (1.0 + rank)
            norm_key = _WS_RE.sub(" ", hit.snippet).strip()
            existing = merged.get(norm_key)
            if existing is None:
                merged[norm_key] = (hit, rrf_delta)
            else:
                merged[norm_key] = (existing[0], existing[1] + rrf_delta)

    ranked = [
        RetrievedHit(
            doc_id=hit.doc_id,
            title=hit.title,
            url=hit.url,
            product=hit.product,
            snippet=hit.snippet,
            score=score,
        )
        for hit, score in merged.values()
    ]
    ranked.sort(key=lambda h: (-h.score, h.doc_id))
    return ranked


def cover_multiple_products(
    ranked_hits: Sequence[RetrievedHit],
    requested_products: set[str],
    top_k: int,
) -> list[RetrievedHit]:
    """Ensure top-1 coverage for each explicitly mentioned product before filling remaining `top_k` slots."""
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
            "score": round(float(h.score), 6),
        }
        for h in hits
    ]
    return json.dumps(payload, ensure_ascii=False)


def coerce_faq_candidates(raw_candidates: Sequence[Any] | None) -> list[FaqCandidateInput]:
    """Convert protobuf `FaqBridgeCandidate` objects or dicts into `FaqCandidateInput`."""
    if not raw_candidates:
        return []
    items: list[FaqCandidateInput] = []
    for raw in raw_candidates:
        if isinstance(raw, FaqCandidateInput):
            items.append(raw)
        elif isinstance(raw, dict):
            items.append(
                FaqCandidateInput(
                    faq_id=str(raw.get("faq_id") or ""),
                    product=str(raw.get("product") or ""),
                    question=str(raw.get("question") or ""),
                    answer_short=str(raw.get("answer_short") or ""),
                    answer_detail=str(raw.get("answer_detail") or ""),
                    source_url=str(raw.get("source_url") or ""),
                    source_article=str(raw.get("source_article") or ""),
                    score=float(raw.get("score") or 0.0),
                )
            )
        else:
            items.append(
                FaqCandidateInput(
                    faq_id=str(getattr(raw, "faq_id", "") or ""),
                    product=str(getattr(raw, "product", "") or ""),
                    question=str(getattr(raw, "question", "") or ""),
                    answer_short=str(getattr(raw, "answer_short", "") or ""),
                    answer_detail=str(getattr(raw, "answer_detail", "") or ""),
                    source_url=str(getattr(raw, "source_url", "") or ""),
                    source_article=str(getattr(raw, "source_article", "") or ""),
                    score=float(getattr(raw, "score", 0.0) or 0.0),
                )
            )
    return items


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
                    primary = str(parsed.get("query") or "").strip()
                    alt = str(parsed.get("alternative") or "").strip() if parsed.get("alternative") else ""
                    queries: list[str] = []
                    if primary:
                        queries.append(primary[:120])
                    if alt and alt != primary:
                        queries.append(alt[:120])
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

    async def _infer_product_scope(self, scope_text: str) -> str | None:
        if not scope_text:
            return None
        known = await self.pg_store.list_products()
        if not known:
            return None
        explicit = [p for p in known if p in scope_text]
        if len(explicit) == 1:
            return explicit[0]
        if len(explicit) > 1:
            return None
        short_matched = [
            p for p in known if p.startswith("飞书") and len(p) > 2 and p[2:] in scope_text
        ]
        return short_matched[0] if len(short_matched) == 1 else None

    async def _recall_single_query(
        self,
        query_text: str,
        scoped_product: str | None,
        limit: int,
    ) -> tuple[list[RetrievedHit], bool]:
        """Embed a single query, run dense + sparse PGVector recall, fuse child scores, and fetch parent chunks."""
        emb = await self.bge_client.embed_one(query_text)
        if emb is None:
            return [], True

        try:
            dense_task = self.pg_store.search_dense(emb.dense, product=scoped_product)
            sparse_task = (
                self.pg_store.search_sparse(emb.sparse, product=scoped_product)
                if emb.sparse
                else asyncio.sleep(0, result=[])
            )
            dense_hits, sparse_res = await asyncio.gather(dense_task, sparse_task, return_exceptions=True)
            if isinstance(dense_hits, BaseException):
                if isinstance(dense_hits, asyncio.CancelledError):
                    raise dense_hits
                logger.warning("PGVector dense recall failed errorType=%s", type(dense_hits).__name__)
                return [], True
            sparse_hits: list[ChildScoreHit] = []
            if isinstance(sparse_res, BaseException):
                if isinstance(sparse_res, asyncio.CancelledError):
                    raise sparse_res
                logger.warning("PGVector sparse recall degraded to dense-only errorType=%s", type(sparse_res).__name__)
            else:
                sparse_hits = list(sparse_res)

            if not dense_hits and not sparse_hits:
                return [], False

            fused_parents = fuse_child_scores(
                dense_hits,
                sparse_hits,
                dense_weight=self.config.rag_dense_weight,
                sparse_weight=self.config.rag_sparse_weight,
                sparse_norm_floor=self.config.rag_sparse_norm_floor,
                second_child_bonus=self.config.rag_second_child_bonus,
            )
            target_pids = [p.parent_id for p in fused_parents[: max(limit * 2, limit)]]
            parent_map = await self.pg_store.find_parents_by_ids(target_pids)

            hits: list[RetrievedHit] = []
            seen_texts: set[str] = set()
            for cand in fused_parents:
                record = parent_map.get(cand.parent_id)
                if record is None:
                    continue
                norm_content = _WS_RE.sub(" ", record.content).strip()
                if not norm_content or norm_content in seen_texts:
                    continue
                seen_texts.add(norm_content)
                hits.append(
                    RetrievedHit(
                        doc_id=record.parent_id,
                        title=record.title,
                        url=record.source_url,
                        product=record.product,
                        snippet=record.content,
                        score=cand.score,
                    )
                )
                if len(hits) >= limit:
                    break
            return hits, False
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.warning("PGVector single-query recall failed errorType=%s", type(exc).__name__)
            return [], True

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
                    doc_id=f"faq:{item.faq_id}",
                    title=item.question or item.source_article or item.faq_id,
                    url=item.source_url or "",
                    product=item.product or "",
                    snippet=body,
                    score=float(item.score or 0.0),
                )
            )
            if len(hits) >= limit:
                break
        return hits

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
        """Execute full hybrid search (rewrite/strategy + PGVector recall + FAQ bridge + BGE rerank)."""
        started = time.perf_counter()
        clean_query = (query or "").strip()
        if not clean_query:
            return RetrievalOutcome()

        eff_top_k = max(1, int(top_k or self.config.rag_top_k))
        norm_scope = (scope or "ALL").strip().upper()
        norm_strategy = (strategy or "DIRECT").strip().upper()
        if norm_strategy not in ("DIRECT", "DECOMPOSE", "STEP_BACK", "HYDE"):
            norm_strategy = "DIRECT"

        explicit_prod = (product or "").strip() or None
        if explicit_prod is not None:
            known_products = await self.pg_store.list_products()
            if known_products and explicit_prod not in known_products:
                # Guard against invalid hallucinated product filter causing silent 0 hits
                explicit_prod = None

        scoped_prod = explicit_prod or await self._infer_product_scope(clean_query)
        coerced_faqs = coerce_faq_candidates(faq_candidates)
        include_faq = norm_scope != "DOC_ONLY" and bool(coerced_faqs)

        index_sig = (await self.pg_store.get_active_signature()) or self.pg_store.current_target_signature(
            self.bge_client
        )

        # Pure FAQ_ONLY shortcut
        if norm_scope == "FAQ_ONLY":
            faq_only_hits = self._build_faq_hits(coerced_faqs, explicit_prod, limit=eff_top_k)
            elapsed_ms = int((time.perf_counter() - started) * 1000)
            return RetrievalOutcome(
                hits=faq_only_hits,
                rewritten_queries=[clean_query],
                rerank_status="NOT_APPLICABLE",
                elapsed_ms=elapsed_ms,
                rerank_ms=0,
                index_signature=index_sig,
                retrieved_contexts_json=serialize_retrieved_contexts(faq_only_hits),
                faq_bridged=bool(faq_only_hits),
                unavailable=False,
                effective_strategy=norm_strategy,
            )

        # Handle DECOMPOSE multi-subquery fan-out
        if norm_strategy == "DECOMPOSE" and sub_queries:
            valid_subs = [s.strip() for s in sub_queries if s and s.strip()][:3]
            if len(valid_subs) >= 2:
                sub_outcomes = await asyncio.gather(
                    *(
                        self.search(
                            sub_q,
                            product=explicit_prod or "",
                            top_k=eff_top_k,
                            faq_candidates=coerced_faqs if include_faq else None,
                            strategy="DIRECT",
                            scope=norm_scope,
                            enable_rewrite=False,
                        )
                        for sub_q in valid_subs
                    )
                )
                merged_sub = merge_branches_rrf([o.hits for o in sub_outcomes])[: max(4, eff_top_k + 2)]
                final_sub = [
                    RetrievedHit(
                        doc_id=normalize_source_doc_id(h.doc_id),
                        title=h.title,
                        url=h.url,
                        product=h.product,
                        snippet=h.snippet,
                        score=h.score,
                    )
                    for h in merged_sub
                ]
                elapsed_ms = int((time.perf_counter() - started) * 1000)
                max_rerank_ms = max((o.rerank_ms for o in sub_outcomes), default=0)
                last_status = next((o.rerank_status for o in sub_outcomes if o.rerank_status == "OK"), "NOT_APPLICABLE")
                all_unavail = (not final_sub) and all(o.unavailable for o in sub_outcomes)
                return RetrievalOutcome(
                    hits=final_sub,
                    rewritten_queries=valid_subs,
                    rerank_status=last_status,
                    elapsed_ms=elapsed_ms,
                    rerank_ms=max_rerank_ms,
                    index_signature=index_sig,
                    retrieved_contexts_json=serialize_retrieved_contexts(final_sub),
                    faq_bridged=any(h.doc_id.startswith("faq:") for h in final_sub),
                    unavailable=all_unavail,
                    effective_strategy="DECOMPOSE",
                )
            norm_strategy = "DIRECT"

        # Determine recall queries for DIRECT / STEP_BACK / HYDE
        prompts = system_prompts or {}
        recorded_queries: list[str]
        recall_queries: list[str]
        if norm_strategy == "STEP_BACK" and step_back_query and step_back_query.strip() and step_back_query.strip() != clean_query:
            sb_q = step_back_query.strip()
            recall_queries = [clean_query, sb_q]
            recorded_queries = [clean_query, sb_q]
        elif norm_strategy == "HYDE":
            hyde_doc = await self._generate_hyde_passage(clean_query, prompts.get("HYDE_GENERATE"))
            if hyde_doc:
                # HyDE golden rule: hyde_doc is ONLY used for recall, NEVER recorded as evidence or rerank query!
                recall_queries = [clean_query, hyde_doc]
                recorded_queries = [clean_query]
            else:
                norm_strategy = "DIRECT"
                recall_queries = [clean_query]
                recorded_queries = [clean_query]
        elif enable_rewrite:
            rewritten = await self.rewrite_queries(
                clean_query,
                previous_question=previous_question,
                rewrite_prompt=prompts.get("QUERY_REWRITE"),
            )
            recall_queries = rewritten if rewritten else [clean_query]
            recorded_queries = list(recall_queries)
        else:
            recall_queries = [clean_query]
            recorded_queries = [clean_query]

        # Run hybrid PGVector recall across recall_queries concurrently
        cand_limit = max(eff_top_k, self.config.rag_candidate_top_k)
        recall_results = await asyncio.gather(
            *(self._recall_single_query(rq, scoped_prod, cand_limit) for rq in recall_queries)
        )
        doc_branches = [hits for hits, _ in recall_results]
        any_failed = any(failed for _, failed in recall_results)

        faq_hits = self._build_faq_hits(coerced_faqs, scoped_prod, limit=3) if include_faq else []
        merged_candidates = merge_branches_rrf([*doc_branches, faq_hits])
        if scoped_prod:
            merged_candidates = [h for h in merged_candidates if not h.product or h.product == scoped_prod]
        merged_candidates = merged_candidates[: self.config.rag_rerank_max_candidates]

        if not merged_candidates:
            elapsed_ms = int((time.perf_counter() - started) * 1000)
            return RetrievalOutcome(
                hits=[],
                rewritten_queries=recorded_queries,
                rerank_status="NOT_APPLICABLE",
                elapsed_ms=elapsed_ms,
                rerank_ms=0,
                index_signature=index_sig,
                retrieved_contexts_json="[]",
                faq_bridged=False,
                unavailable=any_failed,
                effective_strategy=norm_strategy,
            )

        # Multi-product check on user's original question
        requested_products = {
            h.product
            for h in merged_candidates
            if h.product
            and (
                h.product in clean_query
                or (h.product.startswith("飞书") and len(h.product) > 2 and h.product[2:] in clean_query)
            )
        }
        multi_product = len(requested_products) > 1

        # Rerank via :18080/v1/rerank anchored strictly to the real user query (`clean_query`)
        rerank_started = time.perf_counter()
        rerank_top_n = len(merged_candidates) if multi_product else eff_top_k
        reranked = await self.bge_client.rerank(
            clean_query,
            [c.snippet for c in merged_candidates],
            top_n=rerank_top_n,
        )
        rerank_ms = int((time.perf_counter() - rerank_started) * 1000)

        if reranked is not None and len(reranked) > 0:
            rerank_status = "OK"
            ordered_hits = [
                RetrievedHit(
                    doc_id=merged_candidates[r.index].doc_id,
                    title=merged_candidates[r.index].title,
                    url=merged_candidates[r.index].url,
                    product=merged_candidates[r.index].product,
                    snippet=merged_candidates[r.index].snippet,
                    score=r.relevance_score,
                )
                for r in reranked
            ]
        else:
            # Graceful degradation: preserve hybrid score fusion ranking when reranker is offline!
            rerank_status = "FALLBACK"
            ordered_hits = list(merged_candidates)

        selected = (
            cover_multiple_products(ordered_hits, requested_products, eff_top_k)
            if multi_product
            else ordered_hits[:eff_top_k]
        )
        final_hits = [
            RetrievedHit(
                doc_id=normalize_source_doc_id(h.doc_id),
                title=h.title,
                url=h.url,
                product=h.product,
                snippet=h.snippet,
                score=h.score,
            )
            for h in selected[:eff_top_k]
        ]
        faq_bridged = any(h.doc_id.startswith("faq:") for h in final_hits)
        elapsed_ms = int((time.perf_counter() - started) * 1000)

        return RetrievalOutcome(
            hits=final_hits,
            rewritten_queries=recorded_queries,
            rerank_status=rerank_status,
            elapsed_ms=elapsed_ms,
            rerank_ms=rerank_ms,
            index_signature=index_sig,
            retrieved_contexts_json=serialize_retrieved_contexts(final_hits),
            faq_bridged=faq_bridged,
            unavailable=False,
            effective_strategy=norm_strategy,
        )
