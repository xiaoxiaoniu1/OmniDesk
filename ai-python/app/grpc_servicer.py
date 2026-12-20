"""gRPC `AiEngineServiceServicer` implementation bridging Go core gateway and Python AI Engine."""
from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator
from datetime import datetime, timezone
import logging
from typing import Any

import grpc

from app import proto_gen as _proto_gen  # noqa: F401
from app.agent.graph import AgentOrchestrator
from app.clients.bge_models import BgeModelsClient
from app.clients.llm import LLMClient
from app.config import AppConfig
from app.eval.ragas_runner import RagasRunner
from app.rag.kodo_sync import KnowledgeETagMismatchError, KodoSyncManager
from app.rag.pgvector_store import PgVectorStore
from app.rag.retriever import KnowledgeRetriever
from omnidesk.ai.v1 import ai_engine_pb2, ai_engine_pb2_grpc

logger = logging.getLogger("omnidesk.grpc_servicer")


def _now_utc_iso() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


class AiEngineServicer(ai_engine_pb2_grpc.AiEngineServiceServicer):
    """Full async gRPC servicer for `omnidesk.ai.v1.AiEngineService`."""

    def __init__(
        self,
        *,
        config: AppConfig,
        bge_client: BgeModelsClient,
        llm_client: LLMClient,
        kodo_sync: KodoSyncManager,
        pg_store: PgVectorStore,
        retriever: KnowledgeRetriever,
        orchestrator: AgentOrchestrator,
        ragas_runner: RagasRunner,
    ) -> None:
        self.config = config
        self.bge_client = bge_client
        self.llm_client = llm_client
        self.kodo_sync = kodo_sync
        self.pg_store = pg_store
        self.retriever = retriever
        self.orchestrator = orchestrator
        self.ragas_runner = ragas_runner

        self._refresh_lock = asyncio.Lock()
        self._refresh_task: asyncio.Task[None] | None = None
        self._refresh_status = ai_engine_pb2.KnowledgeRefreshStatus(
            status="IDLE",
            mode="NONE",
        )

    async def Health(
        self,
        request: ai_engine_pb2.HealthRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.HealthResponse:
        bge_health, active_sig = await asyncio.gather(
            self.bge_client.health(timeout=1.0),
            self.pg_store.get_active_signature(),
        )
        eff_sig = active_sig or self.pg_store.current_target_signature(self.bge_client)
        details = {
            "bge_models_online": "true" if bge_health is not None else "false",
            "pg_index_active": "true" if active_sig is not None else "false",
            "chat_configured": "true" if self.llm_client.is_chat_configured else "false",
            "vision_configured": "true" if self.llm_client.is_vision_configured else "false",
            "judge_configured": "true" if self.ragas_runner.is_judge_configured else "false",
            "kodo_enabled": "true" if self.kodo_sync.kodo_configured else "false",
            "llm_candidates": str(self.llm_client.candidate_count),
        }
        return ai_engine_pb2.HealthResponse(
            ok=True,
            status="SERVING",
            chat_model=self.config.llm_model,
            judge_model=self.config.ragas_judge_model,
            embedding_model=self.config.rag_embed_model,
            index_signature=eff_sig,
            judge_fingerprint=self.ragas_runner.judge_fingerprint,
            details=details,
        )

    async def StreamAgentReply(
        self,
        request: ai_engine_pb2.AgentReplyRequest,
        context: grpc.aio.ServicerContext,
    ) -> AsyncIterator[ai_engine_pb2.AgentReplyEvent]:
        queue: asyncio.Queue[ai_engine_pb2.AgentReplyEvent | None] = asyncio.Queue()

        async def _produce() -> None:
            try:
                await self.orchestrator.run_stream(request, queue.put)
            except asyncio.CancelledError:
                raise
            finally:
                await queue.put(None)

        producer_task = asyncio.create_task(_produce())

        def _on_rpc_done(_ctx: Any) -> None:
            if not producer_task.done():
                producer_task.cancel()

        add_cb = getattr(context, "add_done_callback", None)
        if callable(add_cb):
            try:
                add_cb(_on_rpc_done)
            except Exception:
                pass

        try:
            while True:
                cancelled_fn = getattr(context, "cancelled", None)
                if callable(cancelled_fn) and cancelled_fn():
                    raise asyncio.CancelledError("gRPC stream context cancelled by client")

                event = await queue.get()
                if event is None:
                    break
                yield event
        except asyncio.CancelledError:
            if not producer_task.done():
                producer_task.cancel()
            raise
        finally:
            if not producer_task.done():
                producer_task.cancel()
            try:
                await producer_task
            except asyncio.CancelledError:
                pass
            except Exception as exc:
                logger.warning(
                    "StreamAgentReply background task ended with error errorType=%s",
                    type(exc).__name__,
                )

    async def ListKnowledgeDocuments(
        self,
        request: ai_engine_pb2.ListKnowledgeDocumentsRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.ListKnowledgeDocumentsResponse:
        limit = request.limit if request.limit > 0 else 20
        try:
            items, next_marker, has_more = self.kodo_sync.list_documents(
                marker=request.marker,
                limit=limit,
                prefix=request.prefix,
            )
            return ai_engine_pb2.ListKnowledgeDocumentsResponse(
                items=[
                    ai_engine_pb2.KnowledgeDocumentSummary(
                        key=item.key,
                        doc_id=item.doc_id,
                        title=item.title,
                        product=item.product,
                        size=item.size,
                        updated_at=item.updated_at,
                        etag=item.etag,
                    )
                    for item in items
                ],
                next_marker=next_marker,
                has_more=has_more,
            )
        except ValueError as exc:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, str(exc))
            raise

    async def GetKnowledgeDocument(
        self,
        request: ai_engine_pb2.GetKnowledgeDocumentRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.KnowledgeDocumentDetail:
        try:
            detail = self.kodo_sync.get_document(request.key)
            return ai_engine_pb2.KnowledgeDocumentDetail(
                key=detail.key,
                doc_id=detail.doc_id,
                title=detail.title,
                product=detail.product,
                source_url=detail.source_url,
                content=detail.content,
                size=detail.size,
                updated_at=detail.updated_at,
                etag=detail.etag,
            )
        except FileNotFoundError as exc:
            await context.abort(grpc.StatusCode.NOT_FOUND, str(exc))
            raise
        except ValueError as exc:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, str(exc))
            raise

    async def SaveKnowledgeDocument(
        self,
        request: ai_engine_pb2.SaveKnowledgeDocumentRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.KnowledgeDocumentDetail:
        try:
            detail = await self.kodo_sync.save_document(
                key=request.key,
                content=request.content,
                title=request.title,
                product=request.product,
                expected_etag=request.expected_etag,
            )
            return ai_engine_pb2.KnowledgeDocumentDetail(
                key=detail.key,
                doc_id=detail.doc_id,
                title=detail.title,
                product=detail.product,
                source_url=detail.source_url,
                content=detail.content,
                size=detail.size,
                updated_at=detail.updated_at,
                etag=detail.etag,
            )
        except KnowledgeETagMismatchError as exc:
            await context.abort(grpc.StatusCode.FAILED_PRECONDITION, str(exc))
            raise
        except ValueError as exc:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, str(exc))
            raise
        except Exception as exc:
            logger.warning("SaveKnowledgeDocument failed key=%s errorType=%s", request.key, type(exc).__name__)
            await context.abort(grpc.StatusCode.INTERNAL, "文档保存失败")
            raise

    async def TriggerKnowledgeRefresh(
        self,
        request: ai_engine_pb2.TriggerKnowledgeRefreshRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.KnowledgeRefreshStatus:
        async with self._refresh_lock:
            if self._refresh_task is not None and not self._refresh_task.done():
                return ai_engine_pb2.KnowledgeRefreshStatus(**self._status_dict())

            single_key = (request.key or "").strip()
            mode = "SINGLE" if single_key else ("FULL" if request.force_full else "INCREMENTAL")
            self._refresh_status = ai_engine_pb2.KnowledgeRefreshStatus(
                status="RUNNING",
                mode=mode,
                started_at=_now_utc_iso(),
            )
            self._refresh_task = asyncio.create_task(
                self._run_refresh_job(single_key=single_key, force_full=bool(request.force_full), mode=mode)
            )
            return ai_engine_pb2.KnowledgeRefreshStatus(**self._status_dict())

    async def wait_for_refresh(self) -> ai_engine_pb2.KnowledgeRefreshStatus:
        """Await any in-flight background knowledge refresh job (convenient for tests & CLI)."""
        if self._refresh_task is not None:
            await self._refresh_task
        return ai_engine_pb2.KnowledgeRefreshStatus(**self._status_dict())

    async def _run_refresh_job(self, *, single_key: str, force_full: bool, mode: str) -> None:
        started_at = self._refresh_status.started_at
        try:
            if self.kodo_sync.kodo_configured:
                await self.kodo_sync.sync_from_kodo(single_key=single_key)

            docs = self.kodo_sync.iter_indexable_documents(single_key=single_key)
            self._refresh_status.total_docs = len(docs)

            def _progress(done_count: int, total_count: int) -> None:
                self._refresh_status.processed_docs = done_count
                self._refresh_status.total_docs = total_count

            if single_key:
                if not docs:
                    raise FileNotFoundError(f"Ready Chinese document not found for key={single_key}")
                stats = await self.pg_store.refresh_single_document(docs[0], self.bge_client)
                processed_docs = 1
            else:
                stats = await self.pg_store.rebuild_incremental(
                    docs,
                    self.bge_client,
                    force_full=force_full,
                    on_progress=_progress,
                )
                processed_docs = len(docs)

            self._refresh_status = ai_engine_pb2.KnowledgeRefreshStatus(
                status="SUCCEEDED",
                mode=mode,
                total_docs=len(docs),
                processed_docs=processed_docs,
                parent_chunks=stats.parent_count,
                child_chunks=stats.child_count,
                index_signature=stats.signature,
                started_at=started_at,
                finished_at=_now_utc_iso(),
            )
        except asyncio.CancelledError:
            self._refresh_status = ai_engine_pb2.KnowledgeRefreshStatus(
                status="FAILED",
                mode=mode,
                error_message="Refresh cancelled",
                started_at=started_at,
                finished_at=_now_utc_iso(),
            )
            raise
        except Exception as exc:
            logger.warning("Knowledge refresh job failed mode=%s errorType=%s", mode, type(exc).__name__)
            self._refresh_status = ai_engine_pb2.KnowledgeRefreshStatus(
                status="FAILED",
                mode=mode,
                total_docs=self._refresh_status.total_docs,
                processed_docs=self._refresh_status.processed_docs,
                error_message=f"{type(exc).__name__}: {exc}",
                started_at=started_at,
                finished_at=_now_utc_iso(),
            )

    def _status_dict(self) -> dict[str, Any]:
        s = self._refresh_status
        return {
            "status": s.status,
            "mode": s.mode,
            "total_docs": s.total_docs,
            "processed_docs": s.processed_docs,
            "parent_chunks": s.parent_chunks,
            "child_chunks": s.child_chunks,
            "index_signature": s.index_signature,
            "error_message": s.error_message,
            "started_at": s.started_at,
            "finished_at": s.finished_at,
        }

    async def GetKnowledgeRefreshStatus(
        self,
        request: ai_engine_pb2.GetKnowledgeRefreshStatusRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.KnowledgeRefreshStatus:
        payload = self._status_dict()
        if not payload["index_signature"]:
            active_sig = await self.pg_store.get_active_signature()
            if active_sig:
                payload["index_signature"] = active_sig
        return ai_engine_pb2.KnowledgeRefreshStatus(**payload)

    async def SearchKnowledge(
        self,
        request: ai_engine_pb2.SearchKnowledgeRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.SearchKnowledgeResponse:
        if not request.query or not request.query.strip():
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "query 不能为空")
            raise ValueError("query must not be empty")

        outcome = await self.retriever.search(
            request.query,
            previous_question=request.previous_question,
            product=request.product,
            top_k=request.top_k if request.top_k > 0 else self.config.rag_top_k,
            faq_candidates=list(request.faq_candidates),
        )
        return ai_engine_pb2.SearchKnowledgeResponse(
            hits=[
                ai_engine_pb2.SourceCitation(
                    doc_id=h.doc_id,
                    title=h.title,
                    url=h.url,
                    product=h.product,
                    snippet=h.snippet,
                    score=h.score,
                )
                for h in outcome.hits
            ],
            rewritten_queries=outcome.rewritten_queries,
            rerank_status=outcome.rerank_status,
            elapsed_ms=outcome.elapsed_ms,
            rerank_ms=outcome.rerank_ms,
            index_signature=outcome.index_signature,
            retrieved_contexts_json=outcome.retrieved_contexts_json,
        )

    async def ScoreRagBatch(
        self,
        request: ai_engine_pb2.ScoreRagBatchRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.ScoreRagBatchResponse:
        if not request.samples:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "samples 不能为空")
            raise ValueError("samples must not be empty")
        try:
            return await self.ragas_runner.score_batch(request)
        except ValueError as exc:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, str(exc))
            raise
        except RuntimeError as exc:
            await context.abort(grpc.StatusCode.FAILED_PRECONDITION, str(exc))
            raise
