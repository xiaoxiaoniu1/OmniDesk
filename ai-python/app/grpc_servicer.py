"""gRPC `AiEngineServiceServicer` implementation bridging Go core gateway and Python AI Engine."""
from __future__ import annotations

import asyncio
import logging
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from dataclasses import asdict
from datetime import UTC, datetime

import grpc
import httpx
from psycopg import Error as PsycopgError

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
    return datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


@asynccontextmanager
async def _document_errors(context: grpc.aio.ServicerContext) -> AsyncIterator[None]:
    try:
        yield
    except KnowledgeETagMismatchError:
        await context.abort(grpc.StatusCode.FAILED_PRECONDITION, "文档已更新，请重新加载后再保存")
        raise
    except FileNotFoundError:
        await context.abort(grpc.StatusCode.NOT_FOUND, "未找到知识文档")
        raise
    except ValueError:
        await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "文档路径、内容或元数据无效")
        raise
    except (OSError, RuntimeError, httpx.HTTPError) as exc:
        logger.warning("Document operation failed", extra={"error_type": type(exc).__name__})
        await context.abort(grpc.StatusCode.INTERNAL, "知识文档操作失败")
        raise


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
        flags = {
            "bge_models_online": bge_health is not None,
            "pg_index_active": active_sig is not None,
            "chat_configured": self.llm_client.is_chat_configured,
            "vision_configured": self.llm_client.is_vision_configured,
            "judge_configured": self.ragas_runner.is_judge_configured,
            "kodo_enabled": self.kodo_sync.kodo_configured,
        }
        details = {key: "true" if value else "false" for key, value in flags.items()}
        details["llm_candidates"] = str(self.llm_client.candidate_count)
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
        if context.cancelled():
            raise asyncio.CancelledError
        # Bound memory for slow readers. A done callback never blocks on a full queue,
        # even if cancellation arrives before the producer coroutine first runs.
        queue: asyncio.Queue[ai_engine_pb2.AgentReplyEvent | None] = asyncio.Queue(maxsize=16)
        producer = asyncio.create_task(self.orchestrator.run_stream(request, queue.put), name="agent-reply")

        def wake_reader(_: asyncio.Task[None]) -> None:
            if not queue.full():
                queue.put_nowait(None)

        producer.add_done_callback(wake_reader)
        try:
            context.add_done_callback(lambda _: producer.cancel())
            while not producer.done() or not queue.empty():
                event = await queue.get()
                if context.cancelled():
                    raise asyncio.CancelledError
                if event is None:
                    break
                yield event
            if producer.cancelled():
                raise asyncio.CancelledError
            error = producer.exception()
            if error is not None:
                logger.error("Agent stream failed", extra={"error_type": type(error).__name__})
                await context.abort(grpc.StatusCode.INTERNAL, "生成回答失败")
        finally:
            if not producer.done():
                producer.cancel()
            await asyncio.gather(producer, return_exceptions=True)

    async def ListKnowledgeDocuments(
        self,
        request: ai_engine_pb2.ListKnowledgeDocumentsRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.ListKnowledgeDocumentsResponse:
        async with _document_errors(context):
            items, marker, more = await asyncio.to_thread(
                self.kodo_sync.list_documents, marker=request.marker,
                limit=request.limit if request.limit > 0 else 20, prefix=request.prefix,
            )
            return ai_engine_pb2.ListKnowledgeDocumentsResponse(
                items=[ai_engine_pb2.KnowledgeDocumentSummary(**asdict(item)) for item in items],
                next_marker=marker, has_more=more,
            )

    async def GetKnowledgeDocument(
        self,
        request: ai_engine_pb2.GetKnowledgeDocumentRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.KnowledgeDocumentDetail:
        async with _document_errors(context):
            detail = await asyncio.to_thread(self.kodo_sync.get_document, request.key)
            return ai_engine_pb2.KnowledgeDocumentDetail(**asdict(detail))

    async def SaveKnowledgeDocument(
        self,
        request: ai_engine_pb2.SaveKnowledgeDocumentRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.KnowledgeDocumentDetail:
        async with _document_errors(context):
            detail = await self.kodo_sync.save_document(
                key=request.key, content=request.content, title=request.title,
                product=request.product, expected_etag=request.expected_etag,
            )
            return ai_engine_pb2.KnowledgeDocumentDetail(**asdict(detail))

    def _snapshot(self) -> ai_engine_pb2.KnowledgeRefreshStatus:
        snapshot = ai_engine_pb2.KnowledgeRefreshStatus()
        snapshot.CopyFrom(self._refresh_status)
        return snapshot

    async def TriggerKnowledgeRefresh(
        self,
        request: ai_engine_pb2.TriggerKnowledgeRefreshRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.KnowledgeRefreshStatus:
        async with self._refresh_lock:
            if self._refresh_task is None or self._refresh_task.done():
                key = request.key.strip()
                mode = "SINGLE" if key else ("FULL" if request.force_full else "INCREMENTAL")
                self._refresh_status = ai_engine_pb2.KnowledgeRefreshStatus(
                    status="RUNNING", mode=mode, started_at=_now_utc_iso(),
                )
                self._refresh_task = asyncio.create_task(
                    self._run_refresh_job(key, request.force_full, self._refresh_status),
                    name="knowledge-refresh",
                )
            return self._snapshot()

    async def wait_for_refresh(self) -> ai_engine_pb2.KnowledgeRefreshStatus:
        """One cancelled observer must not cancel the shared refresh job."""
        if self._refresh_task is not None:
            await asyncio.shield(self._refresh_task)
        return self._snapshot()

    async def _stop_refresh(self) -> None:
        async with self._refresh_lock:
            task = self._refresh_task
            if task is not None and not task.done():
                task.cancel()
                await asyncio.gather(task, return_exceptions=True)
                if self._refresh_status.status == "RUNNING":
                    self._refresh_status.status = "FAILED"
                    self._refresh_status.error_message = "Refresh cancelled"
                    self._refresh_status.finished_at = _now_utc_iso()

    async def _run_refresh_job(
        self, single_key: str, force_full: bool, status: ai_engine_pb2.KnowledgeRefreshStatus,
    ) -> None:
        def progress(done: int, total: int) -> None:
            status.processed_docs = done
            status.total_docs = total

        try:
            if self.kodo_sync.kodo_configured:
                await self.kodo_sync.sync_from_kodo(single_key=single_key)
            docs = await asyncio.to_thread(self.kodo_sync.iter_indexable_documents, single_key=single_key)
            status.total_docs = len(docs)
            if single_key:
                if not docs:
                    raise FileNotFoundError("No ready document")
                stats = await self.pg_store.refresh_single_document(docs[0], self.bge_client)
            else:
                stats = await self.pg_store.rebuild_incremental(
                    docs, self.bge_client, force_full=force_full, on_progress=progress,
                )
            status.processed_docs = len(docs)
            status.parent_chunks = stats.parent_count
            status.child_chunks = stats.child_count
            status.index_signature = stats.signature
            status.status = "SUCCEEDED"
        except asyncio.CancelledError:
            status.status = "FAILED"
            status.error_message = "Refresh cancelled"
            raise
        except (OSError, ValueError, RuntimeError, httpx.HTTPError, PsycopgError, KnowledgeETagMismatchError) as exc:
            status.status = "FAILED"
            status.error_message = f"Knowledge refresh failed ({type(exc).__name__})"
            logger.warning("Knowledge refresh failed", extra={"mode": status.mode, "error_type": type(exc).__name__})
        finally:
            status.finished_at = _now_utc_iso()
            if status.status == "RUNNING":
                status.status = "FAILED"
                status.error_message = "Unexpected refresh error"

    async def GetKnowledgeRefreshStatus(
        self,
        request: ai_engine_pb2.GetKnowledgeRefreshStatusRequest,
        context: grpc.aio.ServicerContext,
    ) -> ai_engine_pb2.KnowledgeRefreshStatus:
        snapshot = self._snapshot()
        if not snapshot.index_signature:
            snapshot.index_signature = await self.pg_store.get_active_signature() or ""
        return snapshot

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
            hits=[ai_engine_pb2.SourceCitation(**asdict(hit)) for hit in outcome.hits],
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
        except ValueError:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "评测参数无效")
            raise
        except RuntimeError:
            await context.abort(grpc.StatusCode.FAILED_PRECONDITION, "评测服务未就绪")
            raise
