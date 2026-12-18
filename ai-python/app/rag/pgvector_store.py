"""Async PostgreSQL + pgvector hybrid dense/sparse knowledge store."""
from __future__ import annotations

import asyncio
from collections.abc import Callable, Sequence
from dataclasses import dataclass, field
import logging
import math

from psycopg_pool import AsyncConnectionPool

from app.clients.bge_models import BgeModelsClient, EmbeddingResult
from app.config import AppConfig
from app.rag.chunker import (
    ParentChunk,
    ParsedMarkdownDocument,
    build_index_signature,
    split_parent_child,
)

logger = logging.getLogger("omnidesk.rag.pgvector")

META_KEY_ACTIVE = "active"
META_KEY_CHECKPOINT = "ingest_checkpoint"
MAX_QUERY_SPARSE_TERMS = 64
MIN_IVFFLAT_ROWS = 10
WRITE_BATCH_SIZE = 500


@dataclass(slots=True)
class ChildScoreHit:
    """Recalled child chunk score from either dense pgvector or sparse inverted posting."""

    child_id: str
    parent_id: str
    score: float


@dataclass(slots=True)
class FusedParentScore:
    """Parent chunk aggregated score after dense+sparse child score fusion."""

    parent_id: str
    score: float


@dataclass(slots=True)
class ParentChunkRecord:
    """Full parent chunk fetched from `rag_parent_chunk`."""

    parent_id: str
    doc_id: str
    product: str
    title: str
    heading_path: str
    source_url: str
    content: str


@dataclass(slots=True)
class EncodedDocumentChunks:
    """Prepared parent/child chunks and BGE-M3 embeddings for a single document."""

    doc_id: str
    product: str
    title: str
    source_url: str
    content_sha256: str
    parents: list[ParentChunk] = field(default_factory=list)
    child_embeddings: dict[str, EmbeddingResult] = field(default_factory=dict)


@dataclass(slots=True)
class IndexStats:
    """Active index counts and signature stored in `rag_index_meta`."""

    doc_count: int = 0
    parent_count: int = 0
    child_count: int = 0
    signature: str = ""


def format_vector_literal(vec: Sequence[float]) -> str:
    """Format float sequence into pgvector literal `[v1,v2,...]`."""
    return "[" + ",".join(f"{float(v):.8g}" for v in vec) + "]"


def resolve_ivfflat_lists(configured_lists: int, total_children: int) -> int:
    """Compute dynamic IVFFlat cluster count (`sqrt(child_count)` when 0, or 0 for tiny tables)."""
    if total_children < MIN_IVFFLAT_ROWS:
        return 0
    if configured_lists > 0:
        return min(configured_lists, total_children)
    dynamic = int(math.floor(math.sqrt(total_children)))
    return max(MIN_IVFFLAT_ROWS, min(256, dynamic))


def fuse_child_scores(
    dense_hits: Sequence[ChildScoreHit],
    sparse_hits: Sequence[ChildScoreHit],
    *,
    dense_weight: float = 0.65,
    sparse_weight: float = 0.35,
    sparse_norm_floor: float = 0.50,
    second_child_bonus: float = 0.10,
) -> list[FusedParentScore]:
    """Fuse dense cosine scores and normalized sparse inner-product scores, aggregating by parent_id.

    Formula:
      - `dense_clamped = clamp(dense, 0.0, 1.0)`
      - `sparse_norm = clamp(sparse / max(max_sparse, sparse_norm_floor), 0.0, 1.0)`
      - `child_fused = 0.65 * dense_clamped + 0.35 * sparse_norm`
      - `parent_score = top1_child + 0.10 * top2_child`
    """
    by_child: dict[str, tuple[str, float, float]] = {}

    for hit in dense_hits:
        norm_dense = max(0.0, min(1.0, float(hit.score)))
        prev = by_child.get(hit.child_id)
        if prev is None:
            by_child[hit.child_id] = (hit.parent_id, norm_dense, 0.0)
        else:
            by_child[hit.child_id] = (prev[0], max(prev[1], norm_dense), prev[2])

    max_sparse = max((float(h.score) for h in sparse_hits), default=0.0)
    sparse_denom = max(max_sparse, max(sparse_norm_floor, 1e-6))
    for hit in sparse_hits:
        norm_sparse = max(0.0, min(1.0, float(hit.score) / sparse_denom))
        prev = by_child.get(hit.child_id)
        if prev is None:
            by_child[hit.child_id] = (hit.parent_id, 0.0, norm_sparse)
        else:
            by_child[hit.child_id] = (prev[0], prev[1], max(prev[2], norm_sparse))

    parent_top2: dict[str, list[float]] = {}
    for parent_id, d_score, s_score in by_child.values():
        fused = dense_weight * d_score + sparse_weight * s_score
        top2 = parent_top2.get(parent_id)
        if top2 is None:
            parent_top2[parent_id] = [fused, 0.0]
        elif fused >= top2[0]:
            top2[1] = top2[0]
            top2[0] = fused
        elif fused > top2[1]:
            top2[1] = fused

    aggregated = [
        FusedParentScore(
            parent_id=pid,
            score=scores[0] + second_child_bonus * scores[1],
        )
        for pid, scores in parent_top2.items()
    ]
    aggregated.sort(key=lambda item: (-item.score, item.parent_id))
    return aggregated


class PgVectorStore:
    """Async PGVector repository managing `rag_index_meta`, `rag_parent_chunk`, `rag_child_chunk`, and `rag_child_sparse_posting`."""

    def __init__(
        self,
        config: AppConfig,
        *,
        pool: AsyncConnectionPool | None = None,
    ) -> None:
        self.config = config
        self._external_pool = pool is not None
        self._pool = pool
        self._pool_lock = asyncio.Lock()
        self._opened = pool is not None
        self._cached_products: set[str] = set()

    async def _ensure_pool(self) -> AsyncConnectionPool:
        if self._pool is not None and self._opened:
            return self._pool
        async with self._pool_lock:
            if self._pool is None:
                self._pool = AsyncConnectionPool(
                    conninfo=self.config.pg_dsn,
                    min_size=0,
                    max_size=self.config.pg_max_pool_size,
                    open=False,
                    kwargs={"autocommit": False},
                )
            if not self._opened:
                await self._pool.open(wait=False)
                self._opened = True
            return self._pool

    async def close(self) -> None:
        if self._pool is not None and not self._external_pool and self._opened:
            await self._pool.close()
            self._opened = False

    async def get_active_signature(self) -> str | None:
        """Read active index signature from `rag_index_meta`; returns None if missing or PG offline."""
        try:
            pool = await self._ensure_pool()
            async with pool.connection() as conn:
                async with conn.cursor() as cur:
                    await cur.execute(
                        "SELECT signature FROM rag_index_meta WHERE meta_key = %s",
                        (META_KEY_ACTIVE,),
                    )
                    row = await cur.fetchone()
                    return str(row[0]) if row and row[0] else None
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.debug("PGVector get_active_signature unavailable errorType=%s", type(exc).__name__)
            return None

    async def list_products(self, refresh: bool = False) -> set[str]:
        """Return distinct Chinese product names stored in `rag_parent_chunk`."""
        if self._cached_products and not refresh:
            return set(self._cached_products)
        try:
            pool = await self._ensure_pool()
            async with pool.connection() as conn:
                async with conn.cursor() as cur:
                    await cur.execute(
                        "SELECT DISTINCT product FROM rag_parent_chunk WHERE language = 'zh-CN'"
                    )
                    rows = await cur.fetchall()
                    self._cached_products = {str(r[0]) for r in rows if r and r[0]}
                    return set(self._cached_products)
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.debug("PGVector list_products unavailable errorType=%s", type(exc).__name__)
            return set(self._cached_products)

    async def list_document_hashes(self) -> dict[str, str]:
        """Return `doc_id -> content_sha256` mapping for consistent documents currently in PGVector."""
        pool = await self._ensure_pool()
        async with pool.connection() as conn:
            async with conn.cursor() as cur:
                await cur.execute(
                    """
                    SELECT doc_id, MIN(content_sha256) AS min_hash, MAX(content_sha256) AS max_hash
                    FROM rag_parent_chunk
                    WHERE language = 'zh-CN'
                    GROUP BY doc_id
                    """
                )
                rows = await cur.fetchall()
                hashes: dict[str, str] = {}
                for doc_id, min_h, max_h in rows:
                    if doc_id and min_h and min_h == max_h:
                        hashes[str(doc_id)] = str(min_h)
                return hashes

    async def search_dense(
        self,
        query_dense: Sequence[float],
        *,
        product: str | None = None,
        limit: int | None = None,
        min_similarity: float | None = None,
        probes: int | None = None,
    ) -> list[ChildScoreHit]:
        """Search `rag_child_chunk.dense_vec` using pgvector cosine similarity `1 - (dense_vec <=> query)`."""
        if not query_dense:
            return []
        vec_literal = format_vector_literal(query_dense)
        eff_limit = max(1, int(limit or self.config.rag_dense_top_k))
        eff_threshold = self.config.rag_similarity_threshold if min_similarity is None else min_similarity
        eff_probes = max(1, int(probes or self.config.pg_ivfflat_probes))
        prod_filter = product.strip() if (product and product.strip()) else None

        pool = await self._ensure_pool()
        async with pool.connection() as conn:
            async with conn.transaction():
                async with conn.cursor() as cur:
                    await cur.execute(f"SET LOCAL ivfflat.probes = {eff_probes}")
                    await cur.execute(
                        """
                        SELECT child_id, parent_id, 1.0 - (dense_vec <=> %s::vector) AS score
                        FROM rag_child_chunk
                        WHERE language = 'zh-CN' AND (%s::text IS NULL OR product = %s)
                        ORDER BY dense_vec <=> %s::vector
                        LIMIT %s
                        """,
                        (vec_literal, prod_filter, prod_filter, vec_literal, eff_limit),
                    )
                    rows = await cur.fetchall()
                    return [
                        ChildScoreHit(child_id=str(cid), parent_id=str(pid), score=float(sc))
                        for cid, pid, sc in rows
                        if sc is not None and float(sc) >= eff_threshold
                    ]

    async def search_sparse(
        self,
        query_sparse: Sequence[tuple[int, float]] | dict[int, float],
        *,
        product: str | None = None,
        limit: int | None = None,
    ) -> list[ChildScoreHit]:
        """Exact inner-product sparse retrieval over `rag_child_sparse_posting (token_id, weight)`."""
        if not query_sparse:
            return []
        pairs = list(query_sparse.items()) if isinstance(query_sparse, dict) else list(query_sparse)
        valid = [(int(tid), float(w)) for tid, w in pairs if w is not None and float(w) > 0.0]
        if not valid:
            return []
        valid.sort(key=lambda item: -item[1])
        top_terms = valid[:MAX_QUERY_SPARSE_TERMS]
        token_ids = [t[0] for t in top_terms]
        weights = [t[1] for t in top_terms]

        eff_limit = max(1, int(limit or self.config.rag_sparse_top_k))
        prod_filter = product.strip() if (product and product.strip()) else None

        pool = await self._ensure_pool()
        async with pool.connection() as conn:
            async with conn.cursor() as cur:
                await cur.execute(
                    """
                    WITH query_terms(token_id, q_weight) AS (
                        SELECT * FROM unnest(%s::int4[], %s::float4[])
                    ),
                    scored AS (
                        SELECT p.child_id, SUM(p.weight * q.q_weight) AS score
                        FROM rag_child_sparse_posting p
                        JOIN query_terms q ON p.token_id = q.token_id
                        WHERE p.language = 'zh-CN' AND (%s::text IS NULL OR p.product = %s)
                        GROUP BY p.child_id
                        ORDER BY score DESC
                        LIMIT %s
                    )
                    SELECT s.child_id, c.parent_id, s.score
                    FROM scored s
                    JOIN rag_child_chunk c ON c.child_id = s.child_id
                    ORDER BY s.score DESC
                    """,
                    (token_ids, weights, prod_filter, prod_filter, eff_limit),
                )
                rows = await cur.fetchall()
                return [
                    ChildScoreHit(child_id=str(cid), parent_id=str(pid), score=float(sc))
                    for cid, pid, sc in rows
                    if sc is not None
                ]

    async def find_parents_by_ids(self, parent_ids: Sequence[str]) -> dict[str, ParentChunkRecord]:
        """Batch-fetch full parent chunk text and metadata from `rag_parent_chunk`."""
        ids = [pid for pid in parent_ids if pid]
        if not ids:
            return {}
        pool = await self._ensure_pool()
        async with pool.connection() as conn:
            async with conn.cursor() as cur:
                await cur.execute(
                    """
                    SELECT parent_id, doc_id, product, title, heading_path, source_url, content
                    FROM rag_parent_chunk
                    WHERE parent_id = ANY(%s::text[])
                    """,
                    (ids,),
                )
                rows = await cur.fetchall()
                return {
                    str(pid): ParentChunkRecord(
                        parent_id=str(pid),
                        doc_id=str(did),
                        product=str(prod),
                        title=str(title),
                        heading_path=str(hpath),
                        source_url=str(url),
                        content=str(content),
                    )
                    for pid, did, prod, title, hpath, url, content in rows
                }

    async def replace_documents(self, docs: Sequence[EncodedDocumentChunks]) -> None:
        """Transactionally replace parent chunks, child chunks, and sparse postings for given documents."""
        if not docs:
            return
        doc_ids = [d.doc_id for d in docs]
        parent_rows: list[tuple[object, ...]] = []
        child_rows: list[tuple[object, ...]] = []
        posting_rows: list[tuple[object, ...]] = []

        for doc in docs:
            for parent in doc.parents:
                parent_rows.append(
                    (
                        parent.parent_id,
                        doc.doc_id,
                        doc.product,
                        doc.title,
                        parent.heading_path,
                        doc.source_url,
                        doc.content_sha256,
                        parent.parent_index,
                        parent.content,
                    )
                )
                for child in parent.children:
                    emb = doc.child_embeddings[child.child_id]
                    child_rows.append(
                        (
                            child.child_id,
                            parent.parent_id,
                            doc.doc_id,
                            doc.product,
                            child.child_index,
                            child.content,
                            format_vector_literal(emb.dense),
                        )
                    )
                    for token_id, weight in emb.sparse:
                        posting_rows.append(
                            (
                                int(token_id),
                                child.child_id,
                                doc.product,
                                float(weight),
                            )
                        )

        pool = await self._ensure_pool()
        async with pool.connection() as conn:
            async with conn.transaction():
                async with conn.cursor() as cur:
                    await cur.execute(
                        "DELETE FROM rag_parent_chunk WHERE doc_id = ANY(%s::text[])",
                        (doc_ids,),
                    )
                    for start in range(0, len(parent_rows), WRITE_BATCH_SIZE):
                        await cur.executemany(
                            """
                            INSERT INTO rag_parent_chunk
                                (parent_id, doc_id, product, title, heading_path, source_url, content_sha256, language, parent_index, content)
                            VALUES (%s, %s, %s, %s, %s, %s, %s, 'zh-CN', %s, %s)
                            """,
                            parent_rows[start : start + WRITE_BATCH_SIZE],
                        )
                    for start in range(0, len(child_rows), WRITE_BATCH_SIZE):
                        await cur.executemany(
                            """
                            INSERT INTO rag_child_chunk
                                (child_id, parent_id, doc_id, product, language, child_index, content, dense_vec)
                            VALUES (%s, %s, %s, %s, 'zh-CN', %s, %s, %s::vector)
                            """,
                            child_rows[start : start + WRITE_BATCH_SIZE],
                        )
                    for start in range(0, len(posting_rows), WRITE_BATCH_SIZE):
                        await cur.executemany(
                            """
                            INSERT INTO rag_child_sparse_posting
                                (token_id, child_id, product, language, weight)
                            VALUES (%s, %s, %s, 'zh-CN', %s)
                            """,
                            posting_rows[start : start + WRITE_BATCH_SIZE],
                        )

    async def delete_documents(self, doc_ids: Sequence[str]) -> None:
        """Delete stale documents (cascading to child chunks and sparse postings)."""
        ids = [d for d in doc_ids if d]
        if not ids:
            return
        pool = await self._ensure_pool()
        async with pool.connection() as conn:
            async with conn.transaction():
                async with conn.cursor() as cur:
                    await cur.execute(
                        "DELETE FROM rag_parent_chunk WHERE doc_id = ANY(%s::text[])",
                        (ids,),
                    )

    async def clear_all(self) -> None:
        """Wipe all chunks and active meta prior to a full force rebuild."""
        pool = await self._ensure_pool()
        async with pool.connection() as conn:
            async with conn.transaction():
                async with conn.cursor() as cur:
                    await cur.execute("DELETE FROM rag_parent_chunk")
                    await cur.execute(
                        "DELETE FROM rag_index_meta WHERE meta_key = %s",
                        (META_KEY_ACTIVE,),
                    )

    async def finalize_index(
        self,
        signature: str,
        *,
        rebuild_vector_index: bool = True,
    ) -> IndexStats:
        """Count active chunks, publish `rag_index_meta`, and optionally rebuild IVFFlat cosine index."""
        pool = await self._ensure_pool()
        async with pool.connection() as conn:
            async with conn.transaction():
                async with conn.cursor() as cur:
                    await cur.execute(
                        """
                        SELECT COUNT(DISTINCT doc_id), COUNT(*)
                        FROM rag_parent_chunk
                        WHERE language = 'zh-CN'
                        """
                    )
                    p_row = await cur.fetchone()
                    doc_count = int(p_row[0] or 0) if p_row else 0
                    parent_count = int(p_row[1] or 0) if p_row else 0

                    await cur.execute(
                        "SELECT COUNT(*) FROM rag_child_chunk WHERE language = 'zh-CN'"
                    )
                    c_row = await cur.fetchone()
                    child_count = int(c_row[0] or 0) if c_row else 0

                    lists = resolve_ivfflat_lists(self.config.pg_ivfflat_lists, child_count)
                    await cur.execute(
                        """
                        INSERT INTO rag_index_meta
                            (meta_key, signature, embedding_dim, doc_count, parent_count, child_count, ivfflat_lists, updated_at)
                        VALUES (%s, %s, %s, %s, %s, %s, %s, NOW())
                        ON CONFLICT (meta_key) DO UPDATE SET
                            signature = EXCLUDED.signature,
                            embedding_dim = EXCLUDED.embedding_dim,
                            doc_count = EXCLUDED.doc_count,
                            parent_count = EXCLUDED.parent_count,
                            child_count = EXCLUDED.child_count,
                            ivfflat_lists = EXCLUDED.ivfflat_lists,
                            updated_at = NOW()
                        """,
                        (
                            META_KEY_ACTIVE,
                            signature,
                            self.config.rag_embed_dim,
                            doc_count,
                            parent_count,
                            child_count,
                            lists,
                        ),
                    )
                    await cur.execute(
                        "DELETE FROM rag_index_meta WHERE meta_key = %s",
                        (META_KEY_CHECKPOINT,),
                    )

            if rebuild_vector_index:
                async with conn.transaction():
                    async with conn.cursor() as cur:
                        await cur.execute("DROP INDEX IF EXISTS idx_rag_child_dense_ivfflat")
                        if child_count >= MIN_IVFFLAT_ROWS and lists > 0:
                            await cur.execute(
                                f"CREATE INDEX idx_rag_child_dense_ivfflat ON rag_child_chunk "
                                f"USING ivfflat (dense_vec vector_cosine_ops) WITH (lists = {lists})"
                            )
                        await cur.execute("ANALYZE rag_child_chunk")
                        await cur.execute("ANALYZE rag_child_sparse_posting")

        await self.list_products(refresh=True)
        return IndexStats(
            doc_count=doc_count,
            parent_count=parent_count,
            child_count=child_count,
            signature=signature,
        )

    def current_target_signature(self, bge_client: BgeModelsClient) -> str:
        return build_index_signature(
            bge_client.embedding_fingerprint(),
            parent_target=self.config.rag_parent_target_chars,
            parent_max=self.config.rag_parent_max_chars,
            child_target=self.config.rag_child_target_chars,
            child_max=self.config.rag_child_max_chars,
            child_overlap=self.config.rag_child_overlap_chars,
        )

    async def _encode_documents(
        self,
        docs: Sequence[ParsedMarkdownDocument],
        bge_client: BgeModelsClient,
    ) -> list[EncodedDocumentChunks]:
        pending_parents: list[list[ParentChunk]] = []
        all_child_texts: list[str] = []
        for doc in docs:
            parents = split_parent_child(
                doc.doc_id,
                doc.title,
                doc.body,
                parent_target=self.config.rag_parent_target_chars,
                parent_max=self.config.rag_parent_max_chars,
                child_target=self.config.rag_child_target_chars,
                child_max=self.config.rag_child_max_chars,
                child_overlap=self.config.rag_child_overlap_chars,
            )
            pending_parents.append(parents)
            for p in parents:
                for c in p.children:
                    all_child_texts.append(c.content)

        embeddings = await bge_client.embed(all_child_texts, is_ingest=True)
        if embeddings is None or len(embeddings) != len(all_child_texts):
            raise RuntimeError("BGE model server failed to encode child chunks during index refresh")

        encoded_docs: list[EncodedDocumentChunks] = []
        cursor = 0
        for doc, parents in zip(docs, pending_parents):
            emb_map: dict[str, EmbeddingResult] = {}
            for p in parents:
                for c in p.children:
                    emb_map[c.child_id] = embeddings[cursor]
                    cursor += 1
            encoded_docs.append(
                EncodedDocumentChunks(
                    doc_id=doc.doc_id,
                    product=doc.product,
                    title=doc.title,
                    source_url=doc.source_url,
                    content_sha256=doc.content_sha256,
                    parents=parents,
                    child_embeddings=emb_map,
                )
            )
        return encoded_docs

    async def rebuild_incremental(
        self,
        docs: Sequence[ParsedMarkdownDocument],
        bge_client: BgeModelsClient,
        *,
        force_full: bool = False,
        flush_window: int = 50,
        on_progress: Callable[[int, int], None] | None = None,
    ) -> IndexStats:
        """Incremental SHA-256 index rebuild (or full rebuild if `force_full=True` / signature changed)."""
        if not docs:
            raise ValueError("No ready Chinese Markdown documents found; refusing to overwrite existing index")

        target_sig = self.current_target_signature(bge_client)
        active_sig = await self.get_active_signature()
        can_reuse = (not force_full) and (active_sig == target_sig)

        existing_hashes: dict[str, str] = {}
        if can_reuse:
            existing_hashes = await self.list_document_hashes()
        else:
            await self.clear_all()

        seen_ids = {d.doc_id for d in docs}
        processed = 0
        encoded_count = 0
        window: list[ParsedMarkdownDocument] = []
        eff_window = max(1, flush_window)

        for doc in docs:
            if can_reuse and existing_hashes.get(doc.doc_id) == doc.content_sha256:
                processed += 1
                if on_progress:
                    on_progress(processed, len(docs))
                continue
            window.append(doc)
            if len(window) >= eff_window:
                encoded_batch = await self._encode_documents(window, bge_client)
                await self.replace_documents(encoded_batch)
                processed += len(window)
                encoded_count += len(window)
                window.clear()
                if on_progress:
                    on_progress(processed, len(docs))

        if window:
            encoded_batch = await self._encode_documents(window, bge_client)
            await self.replace_documents(encoded_batch)
            processed += len(window)
            encoded_count += len(window)
            window.clear()
            if on_progress:
                on_progress(processed, len(docs))

        deleted_count = 0
        if can_reuse and existing_hashes:
            stale_ids = [did for did in existing_hashes if did not in seen_ids]
            if stale_ids:
                await self.delete_documents(stale_ids)
                deleted_count = len(stale_ids)

        need_ivfflat = (not can_reuse) or encoded_count > 0 or deleted_count > 0
        return await self.finalize_index(target_sig, rebuild_vector_index=need_ivfflat)

    async def refresh_single_document(
        self,
        doc: ParsedMarkdownDocument,
        bge_client: BgeModelsClient,
    ) -> IndexStats:
        """Chunk, embed, and transactionally replace a single document, updating `rag_index_meta`."""
        target_sig = self.current_target_signature(bge_client)
        encoded = await self._encode_documents([doc], bge_client)
        await self.replace_documents(encoded)
        return await self.finalize_index(target_sig, rebuild_vector_index=False)
