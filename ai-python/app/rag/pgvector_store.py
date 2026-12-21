"""Async PostgreSQL + pgvector hybrid dense/sparse knowledge store."""
from __future__ import annotations

import asyncio
import logging
import math
from collections.abc import AsyncIterator, Callable, Iterable, Sequence
from contextlib import AsyncExitStack, asynccontextmanager
from dataclasses import dataclass, field
from itertools import islice
from typing import LiteralString, TypedDict

from psycopg import AsyncCursor, Error as PsycopgError, sql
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
    if not all(math.isfinite(val) for val in vec):
        raise ValueError("Non-finite pgvector element")
    return "[" + ",".join(f"{v:.8g}" for v in vec) + "]"


def resolve_ivfflat_lists(configured_lists: int, total_children: int) -> int:
    """Compute dynamic IVFFlat cluster count (`sqrt(child_count)` when 0, or 0 for tiny tables)."""
    if total_children < MIN_IVFFLAT_ROWS:
        return 0
    if configured_lists > 0:
        return min(configured_lists, total_children)
    dynamic = math.isqrt(total_children)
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
    dense: dict[str, float] = {}
    sparse: dict[str, float] = {}
    parents: dict[str, str] = {}
    for hits, scores in ((dense_hits, dense), (sparse_hits, sparse)):
        for hit in hits:
            if not hit.child_id or not hit.parent_id or not math.isfinite(hit.score):
                continue
            if parents.setdefault(hit.child_id, hit.parent_id) != hit.parent_id:
                raise ValueError("Conflicting parents for a single child ID")
            scores[hit.child_id] = max(scores.get(hit.child_id, 0.0), hit.score)

    denom = max(max(sparse.values(), default=0.0), sparse_norm_floor, 1e-6)
    best: dict[str, tuple[float, float]] = {}
    for child, parent in parents.items():
        score = (
            dense_weight * min(1.0, dense.get(child, 0.0))
            + sparse_weight * min(1.0, sparse.get(child, 0.0) / denom)
        )
        first, second = best.get(parent, (0.0, 0.0))
        best[parent] = (score, first) if score >= first else (first, max(second, score))

    fused = [FusedParentScore(pid, a + second_child_bonus * b) for pid, (a, b) in best.items()]
    return sorted(fused, key=lambda item: (-item.score, item.parent_id))


class _ChunkSizes(TypedDict):
    parent_target: int
    parent_max: int
    child_target: int
    child_max: int
    child_overlap: int


async def _insert(cur: AsyncCursor, statement: LiteralString, rows: Iterable[tuple[object, ...]]) -> None:
    iterator = iter(rows)
    while batch := list(islice(iterator, WRITE_BATCH_SIZE)):
        await cur.executemany(statement, batch)


class PgVectorStore:
    """One shared psycopg pool. All index mutations are scoped to explicit transactions."""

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
        self._closed = False
        self._cached_products: set[str] | None = None
        self._product_lock = asyncio.Lock()
        self._refresh_lock = asyncio.Lock()

    async def _ensure_pool(self) -> AsyncConnectionPool:
        async with self._pool_lock:
            if self._closed:
                raise RuntimeError("PGVector store closed")
            if self._pool is None:
                pool = AsyncConnectionPool(
                    conninfo=self.config.pg_dsn, min_size=0, max_size=self.config.pg_max_pool_size, open=False,
                )
                async with AsyncExitStack() as cleanup:
                    cleanup.push_async_callback(pool.close)
                    await pool.open(wait=False)
                    self._pool = pool
                    cleanup.pop_all()
            return self._pool

    async def close(self) -> None:
        async with self._pool_lock:
            self._closed = True
            if self._pool is not None and not self._external_pool:
                await self._pool.close()
                self._pool = None

    @asynccontextmanager
    async def _cursor(self) -> AsyncIterator[AsyncCursor]:
        pool = await self._ensure_pool()
        async with pool.connection() as conn, conn.transaction(), conn.cursor() as cur:
            yield cur

    async def get_active_signature(self) -> str | None:
        try:
            async with self._cursor() as cur:
                await cur.execute("SELECT signature FROM rag_index_meta WHERE meta_key = %s", (META_KEY_ACTIVE,))
                row = await cur.fetchone()
                return row[0] if row else None
        except (PsycopgError, OSError) as exc:
            logger.debug("Index signature unavailable", extra={"error_type": type(exc).__name__})
            return None

    async def list_products(self, refresh: bool = False) -> set[str]:
        async with self._product_lock:
            if refresh or self._cached_products is None:
                try:
                    async with self._cursor() as cur:
                        await cur.execute("SELECT DISTINCT product FROM rag_parent_chunk WHERE language = 'zh-CN'")
                        self._cached_products = {row[0] for row in await cur.fetchall() if row[0]}
                except (PsycopgError, OSError) as exc:
                    logger.debug("Product lookup unavailable", extra={"error_type": type(exc).__name__})
            return set(self._cached_products or ())

    async def list_document_hashes(self) -> dict[str, str]:
        async with self._cursor() as cur:
            await cur.execute("""
                SELECT doc_id, MIN(content_sha256), MAX(content_sha256)
                FROM rag_parent_chunk WHERE language = 'zh-CN' GROUP BY doc_id
            """)
            return {doc: low for doc, low, high in await cur.fetchall() if doc and low and low == high}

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
        if len(query_dense) != self.config.rag_embed_dim:
            raise ValueError("Query embedding dimension mismatch")
        vector = format_vector_literal(query_dense)
        threshold = self.config.rag_similarity_threshold if min_similarity is None else min_similarity
        product = (product or "").strip() or None
        probes = max(1, probes or self.config.pg_ivfflat_probes)
        limit = max(1, limit or self.config.rag_dense_top_k)
        async with self._cursor() as cur:
            await cur.execute("SELECT set_config('ivfflat.probes', %s, true)", (str(probes),))
            await cur.execute(
                """
                SELECT child_id, parent_id, 1.0 - (dense_vec <=> %s::vector) AS score
                FROM rag_child_chunk
                WHERE language = 'zh-CN' AND (%s::text IS NULL OR product = %s)
                ORDER BY dense_vec <=> %s::vector
                LIMIT %s
                """,
                (vector, product, product, vector, limit),
            )
            return [
                ChildScoreHit(cid, pid, score) for cid, pid, score in await cur.fetchall()
                if score is not None and math.isfinite(score) and score >= threshold
            ]

    async def search_sparse(
        self,
        query_sparse: Sequence[tuple[int, float]] | dict[int, float],
        *,
        product: str | None = None,
        limit: int | None = None,
    ) -> list[ChildScoreHit]:
        """Exact inner-product sparse retrieval over `rag_child_sparse_posting (token_id, weight)`."""
        pairs = query_sparse.items() if isinstance(query_sparse, dict) else query_sparse
        unique: dict[int, float] = {}
        for token, weight in pairs:
            if 0 <= token <= 2**31 - 1 and math.isfinite(weight) and weight > 0:
                unique[token] = max(weight, unique.get(token, 0.0))
        if not unique:
            return []
        ids = sorted(unique, key=lambda token: (-unique[token], token))[:MAX_QUERY_SPARSE_TERMS]
        product = (product or "").strip() or None
        limit = max(1, limit or self.config.rag_sparse_top_k)
        async with self._cursor() as cur:
            await cur.execute(
                """
                WITH query_terms(token_id, q_weight) AS (
                    SELECT * FROM unnest(%s::int4[], %s::float4[])
                ), scored AS (
                    SELECT p.child_id, SUM(p.weight * q.q_weight) AS score
                    FROM rag_child_sparse_posting p
                    JOIN query_terms q ON p.token_id = q.token_id
                    WHERE p.language = 'zh-CN' AND (%s::text IS NULL OR p.product = %s)
                    GROUP BY p.child_id
                    ORDER BY score DESC, p.child_id
                    LIMIT %s
                )
                SELECT s.child_id, c.parent_id, s.score
                FROM scored s JOIN rag_child_chunk c ON c.child_id = s.child_id
                ORDER BY s.score DESC, s.child_id
                """,
                (ids, [unique[token] for token in ids], product, product, limit),
            )
            return [ChildScoreHit(*row) for row in await cur.fetchall() if row[2] is not None]

    async def find_parents_by_ids(self, parent_ids: Sequence[str]) -> dict[str, ParentChunkRecord]:
        ids = list(dict.fromkeys(pid for pid in parent_ids if pid))
        if not ids:
            return {}
        async with self._cursor() as cur:
            await cur.execute(
                """
                SELECT parent_id, doc_id, product, title, heading_path, source_url, content
                FROM rag_parent_chunk WHERE parent_id = ANY(%s::text[])
                """,
                (ids,),
            )
            return {row[0]: ParentChunkRecord(*row) for row in await cur.fetchall()}

    async def _insert_chunks(self, cur: AsyncCursor, docs: Sequence[EncodedDocumentChunks]) -> None:
        """Stream rows in FK order, avoiding materialization of every sparse posting in memory."""
        await _insert(cur, """
            INSERT INTO rag_parent_chunk
                (parent_id, doc_id, product, title, heading_path, source_url, content_sha256, language, parent_index, content)
            VALUES (%s, %s, %s, %s, %s, %s, %s, 'zh-CN', %s, %s)
        """, (
            (p.parent_id, d.doc_id, d.product, d.title, p.heading_path, d.source_url,
             d.content_sha256, p.parent_index, p.content)
            for d in docs for p in d.parents
        ))
        await _insert(cur, """
            INSERT INTO rag_child_chunk
                (child_id, parent_id, doc_id, product, language, child_index, content, dense_vec)
            VALUES (%s, %s, %s, %s, 'zh-CN', %s, %s, %s::vector)
        """, (
            (c.child_id, p.parent_id, d.doc_id, d.product, c.child_index, c.content,
             format_vector_literal(d.child_embeddings[c.child_id].dense))
            for d in docs for p in d.parents for c in p.children
        ))
        await _insert(cur, """
            INSERT INTO rag_child_sparse_posting (token_id, child_id, product, language, weight)
            VALUES (%s, %s, %s, 'zh-CN', %s)
        """, (
            (token, child.child_id, doc.product, weight)
            for doc in docs for parent in doc.parents for child in parent.children
            for token, weight in doc.child_embeddings[child.child_id].sparse
        ))

    async def replace_documents(self, docs: Sequence[EncodedDocumentChunks]) -> None:
        if not docs:
            return
        async with self._cursor() as cur:
            await cur.execute("DELETE FROM rag_parent_chunk WHERE doc_id = ANY(%s::text[])", ([d.doc_id for d in docs],))
            await self._insert_chunks(cur, docs)
        self._cached_products = None

    async def delete_documents(self, doc_ids: Sequence[str]) -> None:
        if ids := [doc_id for doc_id in doc_ids if doc_id]:
            async with self._cursor() as cur:
                await cur.execute("DELETE FROM rag_parent_chunk WHERE doc_id = ANY(%s::text[])", (ids,))
            self._cached_products = None

    async def clear_all(self) -> None:
        async with self._cursor() as cur:
            await cur.execute("DELETE FROM rag_parent_chunk")
            await cur.execute("DELETE FROM rag_index_meta WHERE meta_key = %s", (META_KEY_ACTIVE,))
        self._cached_products = None

    async def _publish(self, cur: AsyncCursor, signature: str, rebuild: bool) -> IndexStats:
        await cur.execute("""
            SELECT COUNT(DISTINCT doc_id), COUNT(*),
                   (SELECT COUNT(*) FROM rag_child_chunk WHERE language = 'zh-CN')
            FROM rag_parent_chunk WHERE language = 'zh-CN'
        """)
        counts = await cur.fetchone()
        if counts is None:
            raise RuntimeError("Missing index counts")
        docs, parents, children = counts
        lists = resolve_ivfflat_lists(self.config.pg_ivfflat_lists, children)

        if rebuild:
            await cur.execute("DROP INDEX IF EXISTS idx_rag_child_dense_ivfflat")
            if lists:
                await cur.execute(sql.SQL(
                    "CREATE INDEX idx_rag_child_dense_ivfflat ON rag_child_chunk "
                    "USING ivfflat (dense_vec vector_cosine_ops) WITH (lists = {})"
                ).format(sql.Literal(lists)))
            await cur.execute("ANALYZE rag_child_chunk")
            await cur.execute("ANALYZE rag_child_sparse_posting")

        await cur.execute(
            """
            INSERT INTO rag_index_meta
                (meta_key, signature, embedding_dim, doc_count, parent_count, child_count, ivfflat_lists, updated_at)
            VALUES (%s, %s, %s, %s, %s, %s, %s, NOW())
            ON CONFLICT (meta_key) DO UPDATE SET
                signature = EXCLUDED.signature, embedding_dim = EXCLUDED.embedding_dim,
                doc_count = EXCLUDED.doc_count, parent_count = EXCLUDED.parent_count,
                child_count = EXCLUDED.child_count, ivfflat_lists = EXCLUDED.ivfflat_lists, updated_at = NOW()
            """,
            (META_KEY_ACTIVE, signature, self.config.rag_embed_dim, docs, parents, children, lists),
        )
        await cur.execute("DELETE FROM rag_index_meta WHERE meta_key = %s", (META_KEY_CHECKPOINT,))
        return IndexStats(docs, parents, children, signature)

    async def finalize_index(
        self,
        signature: str,
        *,
        rebuild_vector_index: bool = True,
    ) -> IndexStats:
        async with self._cursor() as cur:
            stats = await self._publish(cur, signature, rebuild_vector_index)
        self._cached_products = None
        return stats

    def _sizes(self) -> _ChunkSizes:
        return _ChunkSizes(
            parent_target=self.config.rag_parent_target_chars,
            parent_max=self.config.rag_parent_max_chars,
            child_target=self.config.rag_child_target_chars,
            child_max=self.config.rag_child_max_chars,
            child_overlap=self.config.rag_child_overlap_chars,
        )

    def current_target_signature(self, bge_client: BgeModelsClient) -> str:
        return build_index_signature(bge_client.embedding_fingerprint(), **self._sizes())

    def _chunk_documents(self, docs: Sequence[ParsedMarkdownDocument]) -> list[EncodedDocumentChunks]:
        sizes = self._sizes()
        return [
            EncodedDocumentChunks(
                doc.doc_id, doc.product, doc.title, doc.source_url, doc.content_sha256,
                split_parent_child(doc.doc_id, doc.title, doc.body, **sizes),
            )
            for doc in docs
        ]

    async def _encode_documents(
        self,
        docs: Sequence[ParsedMarkdownDocument],
        bge_client: BgeModelsClient,
    ) -> list[EncodedDocumentChunks]:
        prepared = await asyncio.to_thread(self._chunk_documents, docs)
        children = [(d, child) for d in prepared for parent in d.parents for child in parent.children]
        if not children or any(not doc.parents for doc in prepared):
            raise ValueError("No indexable child chunks")
        embeddings = await bge_client.embed([child.content for _, child in children], is_ingest=True)
        if embeddings is None or len(embeddings) != len(children):
            raise RuntimeError("BGE failed to encode document batch")
        for (doc, child), embedding in zip(children, embeddings, strict=True):
            if len(embedding.dense) != self.config.rag_embed_dim:
                raise ValueError("Document embedding dimension mismatch")
            doc.child_embeddings[child.child_id] = embedding
        return prepared

    async def rebuild_incremental(
        self,
        docs: Sequence[ParsedMarkdownDocument],
        bge_client: BgeModelsClient,
        *,
        force_full: bool = False,
        flush_window: int = 50,
        on_progress: Callable[[int, int], None] | None = None,
    ) -> IndexStats:
        """Keep the old index visible until an entire replacement is ready to commit."""
        if not docs:
            raise ValueError("No ready Chinese Markdown documents found; refusing to overwrite existing index")
        size = max(1, flush_window)
        total = len(docs)
        signature = self.current_target_signature(bge_client)

        def report(done: int) -> None:
            if on_progress is not None:
                on_progress(done, total)

        async with self._refresh_lock:
            if force_full or await self.get_active_signature() != signature:
                # Unlike incremental batches, a model change must never expose mixed vectors.
                first = await self._encode_documents(docs[:size], bge_client)
                async with self._cursor() as cur:
                    await cur.execute("DELETE FROM rag_parent_chunk")
                    await self._insert_chunks(cur, first)
                    report(len(first))
                    for start in range(size, total, size):
                        batch = await self._encode_documents(docs[start:start + size], bge_client)
                        await self._insert_chunks(cur, batch)
                        report(start + len(batch))
                    stats = await self._publish(cur, signature, True)
                self._cached_products = None
                return stats

            hashes = await self.list_document_hashes()
            changed = [doc for doc in docs if hashes.get(doc.doc_id) != doc.content_sha256]
            stale = sorted(hashes.keys() - {doc.doc_id for doc in docs})
            done = total - len(changed)
            if done:
                report(done)
            for start in range(0, len(changed), size):
                batch = await self._encode_documents(changed[start:start + size], bge_client)
                await self.replace_documents(batch)
                done += len(batch)
                report(done)
            if stale:
                await self.delete_documents(stale)
            return await self.finalize_index(signature, rebuild_vector_index=bool(changed or stale))

    async def refresh_single_document(
        self,
        doc: ParsedMarkdownDocument,
        bge_client: BgeModelsClient,
    ) -> IndexStats:
        async with self._refresh_lock:
            signature = self.current_target_signature(bge_client)
            active = await self.get_active_signature()
            if active and active != signature:
                raise RuntimeError("Index configuration changed; full refresh required")
            encoded = await self._encode_documents([doc], bge_client)
            await self.replace_documents(encoded)
            return await self.finalize_index(signature, rebuild_vector_index=False)
