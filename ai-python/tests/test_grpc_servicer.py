"""Live gRPC server tests for `AiEngineService` including server-streaming and client cancellation."""
from __future__ import annotations

import asyncio
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock, Mock

import grpc
import pytest

from app.agent.context_compactor import ContextCompactor
from app.agent.graph import AgentOrchestrator
from app.agent.intent import IntentClassifier, IntentType
from app.clients.bge_models import EmbeddingResult
from app.clients.go_tools import GoToolsClient
from app.clients.llm import ChatStreamPiece, ChatTurnOutcome
from app.config import AppConfig, load_config
from app.eval.ragas_runner import RagasRunner
from app.grpc_servicer import AiEngineServicer
from app.main import build_engine_bundle, serve
from app.rag.kodo_sync import KodoSyncManager
from app.rag.pgvector_store import IndexStats, PgVectorStore
from app.rag.retriever import KnowledgeRetriever, RetrievalOutcome, RetrievedHit
from omnidesk.ai.v1 import ai_engine_pb2, ai_engine_pb2_grpc


async def _start_test_grpc_server(servicer: AiEngineServicer) -> tuple[grpc.aio.Server, grpc.aio.Channel, ai_engine_pb2_grpc.AiEngineServiceStub]:
    server = grpc.aio.server()
    ai_engine_pb2_grpc.add_AiEngineServiceServicer_to_server(servicer, server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")
    stub = ai_engine_pb2_grpc.AiEngineServiceStub(channel)
    return server, channel, stub


async def test_grpc_ai_engine_knowledge_crud_refresh_search_health_and_streaming(tmp_path: Path) -> None:
    cfg = load_config(environ={"KNOWLEDGE_SOURCE_DIR": str(tmp_path), "LLM_API_KEY": "sk-test"}, load_dotenv_files=False)

    bge_mock = AsyncMock()
    bge_mock.health.return_value = {"status": "ok"}
    bge_mock.embedding_fingerprint = lambda: "bge-m3/BAAI/bge-m3/1024/0.05/256"
    bge_mock.embed.return_value = [EmbeddingResult(dense=[0.1] * 1024, sparse=[(1, 0.5)])]

    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = True
    llm_mock.is_vision_configured = False
    llm_mock.candidate_count = 1

    async def fast_direct_stream(messages: list[dict[str, Any]], **kwargs: Any) -> ChatTurnOutcome:
        on_piece = kwargs.get("on_piece")
        if on_piece is not None:
            await on_piece(ChatStreamPiece(cumulative_reasoning="", cumulative_text="您好！请问有什么飞书使用问题可以帮您？"))
        return ChatTurnOutcome(ok=True, text="您好！请问有什么飞书使用问题可以帮您？", finish_reason="STOP")

    llm_mock.stream_turn.side_effect = fast_direct_stream

    kodo_sync = KodoSyncManager(cfg)
    pg_store = PgVectorStore(cfg)
    pg_store.get_active_signature = AsyncMock(return_value="sig-active-1")  # type: ignore[method-assign]
    pg_store.rebuild_incremental = AsyncMock(  # type: ignore[method-assign]
        return_value=IndexStats(doc_count=1, parent_count=1, child_count=1, signature="sig-active-1")
    )

    retriever = KnowledgeRetriever(cfg, bge_client=bge_mock, pg_store=pg_store, llm_client=None)
    retriever.search = AsyncMock(  # type: ignore[method-assign]
        return_value=RetrievalOutcome(
            hits=[
                RetrievedHit(
                    doc_id="doc:guide_1",
                    title="飞书入门指南",
                    url="https://www.feishu.cn/hc/zh-CN/articles/guide_1",
                    product="飞书云文档",
                    snippet="支持多人实时协同编辑。",
                    score=0.91,
                )
            ],
            rewritten_queries=["飞书协同编辑"],
            rerank_status="OK",
            elapsed_ms=15,
            rerank_ms=5,
            index_signature="sig-active-1",
            retrieved_contexts_json='[{"docId":"doc:guide_1"}]',
        )
    )

    orchestrator = AgentOrchestrator(
        cfg,
        llm_client=llm_mock,
        intent_classifier=IntentClassifier(cfg, bge_client=None, llm_client=None),
        context_compactor=ContextCompactor(cfg, llm_client=None),
        retriever=retriever,
        go_tools=GoToolsClient(stub=AsyncMock()),
    )
    servicer = AiEngineServicer(
        config=cfg,
        bge_client=bge_mock,
        llm_client=llm_mock,
        kodo_sync=kodo_sync,
        pg_store=pg_store,
        retriever=retriever,
        orchestrator=orchestrator,
        ragas_runner=RagasRunner(cfg),
    )

    server, channel, stub = await _start_test_grpc_server(servicer)
    try:
        # 1. Health RPC
        health = await stub.Health(ai_engine_pb2.HealthRequest())
        assert health.ok is True and health.status == "SERVING"
        assert health.index_signature == "sig-active-1"
        assert len(health.judge_fingerprint) == 64

        # 2. Save / List / Get / TriggerKnowledgeRefresh / GetKnowledgeRefreshStatus RPCs
        saved = await stub.SaveKnowledgeDocument(
            ai_engine_pb2.SaveKnowledgeDocumentRequest(
                key="docs/zh-CN/guide_1.md",
                content="支持多人实时协同编辑。",
                title="飞书入门指南",
                product="飞书云文档",
            )
        )
        assert saved.doc_id == "guide_1"

        listed = await stub.ListKnowledgeDocuments(ai_engine_pb2.ListKnowledgeDocumentsRequest(limit=10))
        assert len(listed.items) == 1 and listed.items[0].doc_id == "guide_1"

        fetched = await stub.GetKnowledgeDocument(ai_engine_pb2.GetKnowledgeDocumentRequest(key="docs/zh-CN/guide_1.md"))
        assert "多人实时协同编辑" in fetched.content

        trig = await stub.TriggerKnowledgeRefresh(ai_engine_pb2.TriggerKnowledgeRefreshRequest(force_full=False))
        assert trig.status in ("RUNNING", "SUCCEEDED")
        await servicer.wait_for_refresh()
        ref_status = await stub.GetKnowledgeRefreshStatus(ai_engine_pb2.GetKnowledgeRefreshStatusRequest())
        assert ref_status.status == "SUCCEEDED" and ref_status.processed_docs == 1

        # 3. SearchKnowledge RPC
        search_resp = await stub.SearchKnowledge(ai_engine_pb2.SearchKnowledgeRequest(query="飞书协同编辑", top_k=3))
        assert len(search_resp.hits) == 1 and search_resp.hits[0].doc_id == "doc:guide_1"

        # 4. StreamAgentReply live streaming RPC
        received: list[ai_engine_pb2.AgentReplyEvent] = []
        async for ev in stub.StreamAgentReply(
            ai_engine_pb2.AgentReplyRequest(
                conversation_id="c1",
                generation_id="g1",
                user_question="你好",
            )
        ):
            received.append(ev)

        assert len(received) >= 2
        assert received[0].WhichOneof("payload") == "delta"
        assert received[-1].WhichOneof("payload") == "final"
        assert "飞书" in received[-1].final.content
    finally:
        await channel.close()
        await server.stop(grace=None)


async def test_grpc_stream_agent_reply_respects_client_cancellation_immediately(tmp_path: Path) -> None:
    cfg = load_config(environ={"KNOWLEDGE_SOURCE_DIR": str(tmp_path), "LLM_API_KEY": "sk-test"}, load_dotenv_files=False)

    started_First_chunk = asyncio.Event()
    cancelled_inside_llm = asyncio.Event()

    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = True
    llm_mock.is_vision_configured = False
    llm_mock.candidate_count = 1

    async def slow_cancellable_stream(messages: list[dict[str, Any]], **kwargs: Any) -> ChatTurnOutcome:
        on_piece = kwargs.get("on_piece")
        try:
            if on_piece is not None:
                await on_piece(ChatStreamPiece(cumulative_reasoning="思考中", cumulative_text="第一段输出"))
            started_First_chunk.set()
            # Block simulating a long 30s generation until gRPC client cancels the stream!
            await asyncio.sleep(30.0)
            return ChatTurnOutcome(ok=True, text="不应到达这里", finish_reason="STOP")
        except asyncio.CancelledError:
            cancelled_inside_llm.set()
            raise

    llm_mock.stream_turn.side_effect = slow_cancellable_stream

    orchestrator = AgentOrchestrator(
        cfg,
        llm_client=llm_mock,
        intent_classifier=IntentClassifier(cfg, bge_client=None, llm_client=None),
        context_compactor=ContextCompactor(cfg, llm_client=None),
        retriever=AsyncMock(),
        go_tools=GoToolsClient(stub=AsyncMock()),
    )
    servicer = AiEngineServicer(
        config=cfg,
        bge_client=AsyncMock(),
        llm_client=llm_mock,
        kodo_sync=KodoSyncManager(cfg),
        pg_store=PgVectorStore(cfg),
        retriever=AsyncMock(),
        orchestrator=orchestrator,
        ragas_runner=RagasRunner(cfg),
    )

    server, channel, stub = await _start_test_grpc_server(servicer)
    try:
        call = stub.StreamAgentReply(
            ai_engine_pb2.AgentReplyRequest(
                conversation_id="conv_cancel",
                generation_id="gen_cancel",
                user_question="你好",
            )
        )
        first_event = await call.read()
        assert first_event is not None and first_event.WhichOneof("payload") == "delta"
        await started_First_chunk.wait()

        # Simulate Go gateway cancelling the gRPC stream on user follow-up / disconnect
        call.cancel()

        await asyncio.wait_for(cancelled_inside_llm.wait(), timeout=2.0)
        assert cancelled_inside_llm.is_set()

        with pytest.raises((asyncio.CancelledError, grpc.aio.AioRpcError)):
            await call.read()
        assert await call.code() == grpc.StatusCode.CANCELLED
    finally:
        await channel.close()
        await server.stop(grace=None)


async def test_main_engine_bundle_wiring_and_graceful_close(tmp_path: Path) -> None:
    cfg = load_config(environ={"KNOWLEDGE_SOURCE_DIR": str(tmp_path)}, load_dotenv_files=False)
    bundle = build_engine_bundle(cfg)
    try:
        assert bundle.servicer is not None
        assert bundle.orchestrator is not None
    finally:
        await bundle.close()


async def test_servicer_save_conflict_and_document_snapshot(tmp_path: Path) -> None:
    bundle = build_engine_bundle(AppConfig(knowledge_source_dir=tmp_path))
    context = Mock(spec=grpc.aio.ServicerContext)
    context.abort.side_effect = grpc.aio.AbortError("aborted")
    service = bundle.servicer
    try:
        req = ai_engine_pb2.SaveKnowledgeDocumentRequest(key="guide.md", content="v1")
        saved = await service.SaveKnowledgeDocument(req, context)
        req.expected_etag = saved.etag
        req.content = "v2"
        updated = await service.SaveKnowledgeDocument(req, context)
        req.content = "v3"
        with pytest.raises(grpc.aio.AbortError):
            await service.SaveKnowledgeDocument(req, context)
        assert context.abort.await_args.args[0] == grpc.StatusCode.FAILED_PRECONDITION
        docs = await service.ListKnowledgeDocuments(ai_engine_pb2.ListKnowledgeDocumentsRequest(), context)
        assert [d.etag for d in docs.items] == [updated.etag]
        fetched = await service.GetKnowledgeDocument(ai_engine_pb2.GetKnowledgeDocumentRequest(key=req.key), context)
        assert fetched == updated and fetched.content == "v2"
        with pytest.raises(grpc.aio.AbortError):
            await service.GetKnowledgeDocument(ai_engine_pb2.GetKnowledgeDocumentRequest(key="../private"), context)
        assert context.abort.await_args.args[0] == grpc.StatusCode.INVALID_ARGUMENT
    finally:
        await bundle.close()


async def test_backpressure_disconnect_cancels_blocked_producer(tmp_path: Path) -> None:
    bundle = build_engine_bundle(AppConfig(knowledge_source_dir=tmp_path))
    stopped = asyncio.Event()
    produced = 0

    async def run(request, emit) -> None:
        nonlocal produced
        try:
            for seq in range(1, 1001):
                await emit(ai_engine_pb2.AgentReplyEvent(delta=ai_engine_pb2.StreamDelta(
                    chunk_seq=seq, cumulative_reasoning="思考", cumulative_text="回答",
                )))
                produced += 1
        finally:
            stopped.set()

    bundle.servicer.orchestrator = AsyncMock()
    bundle.servicer.orchestrator.run_stream.side_effect = run
    context = Mock(spec=grpc.aio.ServicerContext)
    context.cancelled.return_value = False
    replies = bundle.servicer.StreamAgentReply(ai_engine_pb2.AgentReplyRequest(), context)
    try:
        first = await anext(replies)
        assert first.delta.chunk_seq == 1 and first.delta.cumulative_reasoning == "思考"
        await asyncio.sleep(0)
        assert 0 < produced < 1000
        context.cancelled.return_value = True
        context.add_done_callback.call_args.args[0](context)
        await asyncio.wait_for(stopped.wait(), 1)
        with pytest.raises(asyncio.CancelledError):
            await anext(replies)
    finally:
        await replies.aclose()
        await bundle.close()


async def test_stream_terminal_event_and_producer_error(tmp_path: Path, caplog: pytest.LogCaptureFixture) -> None:
    bundle = build_engine_bundle(AppConfig(knowledge_source_dir=tmp_path))
    context = Mock(spec=grpc.aio.ServicerContext)
    context.cancelled.return_value = False
    context.abort.side_effect = grpc.aio.AbortError("aborted")

    async def run(request, emit) -> None:
        for seq in range(50):
            await emit(ai_engine_pb2.AgentReplyEvent(delta=ai_engine_pb2.StreamDelta(chunk_seq=seq)))
        await emit(ai_engine_pb2.AgentReplyEvent(final=ai_engine_pb2.FinalReplyResult(content="done")))

    agent = AsyncMock()
    bundle.servicer.orchestrator = agent
    agent.run_stream.side_effect = run
    request = ai_engine_pb2.AgentReplyRequest()
    try:
        events = [ev async for ev in bundle.servicer.StreamAgentReply(request, context)]
        assert [ev.delta.chunk_seq for ev in events[:-1]] == list(range(50))
        assert events[-1].final.content == "done"
        agent.run_stream.side_effect = RuntimeError("private message")
        with pytest.raises(grpc.aio.AbortError):
            await anext(bundle.servicer.StreamAgentReply(request, context))
        assert context.abort.await_args.args[0] == grpc.StatusCode.INTERNAL
        assert "private message" not in caplog.text
    finally:
        await bundle.close()


async def test_refresh_singleflight_observer_cancellation_and_shutdown(tmp_path: Path) -> None:
    bundle = build_engine_bundle(AppConfig(knowledge_source_dir=tmp_path))
    service = bundle.servicer
    await bundle.kodo_sync.save_document(key="guide", content="body")
    entered, stopped = asyncio.Event(), asyncio.Event()

    async def rebuild(*args, **kwargs) -> None:
        entered.set()
        try:
            await asyncio.Event().wait()
        finally:
            stopped.set()

    store = AsyncMock()
    service.pg_store = store
    store.rebuild_incremental.side_effect = rebuild
    store.get_active_signature.return_value = "active"
    ctx = Mock()
    req = ai_engine_pb2.TriggerKnowledgeRefreshRequest(force_full=True)
    try:
        statuses = await asyncio.gather(*(service.TriggerKnowledgeRefresh(req, ctx) for _ in range(15)))
        statuses[0].status = "changed"
        assert statuses[1].status == "RUNNING"
        await asyncio.wait_for(entered.wait(), 2)
        observer = asyncio.create_task(service.wait_for_refresh())
        await asyncio.sleep(0)
        observer.cancel()
        with pytest.raises(asyncio.CancelledError):
            await observer
        assert not stopped.is_set()
        store.rebuild_incremental.assert_awaited_once()
    finally:
        await bundle.close()
    assert stopped.is_set()
    status = await service.GetKnowledgeRefreshStatus(ai_engine_pb2.GetKnowledgeRefreshStatusRequest(), ctx)
    assert status.status == "FAILED" and status.finished_at and status.error_message == "Refresh cancelled"


async def test_startup_failure_closes_server_and_bundle(monkeypatch: pytest.MonkeyPatch) -> None:
    bundle = AsyncMock()
    bundle.config = AppConfig()
    server = Mock()
    server.stop = AsyncMock()
    server.add_insecure_port.side_effect = RuntimeError("bind failed")
    monkeypatch.setattr("app.main.build_engine_bundle", lambda config: bundle)
    monkeypatch.setattr(grpc.aio, "server", lambda **kwargs: server)
    with pytest.raises(RuntimeError, match="bind failed"):
        await serve()
    server.stop.assert_awaited_once()
    bundle.close.assert_awaited_once()


async def test_disconnect_during_real_agent_turn_reaches_llm(tmp_path: Path) -> None:
    """Exercise LangGraph cancellation directly, independent of the TCP listener."""
    bundle = build_engine_bundle(AppConfig(knowledge_source_dir=tmp_path, llm_api_key="test"))
    context = Mock(spec=grpc.aio.ServicerContext)
    context.cancelled.return_value = False
    stopped = asyncio.Event()

    async def stream(messages, *, on_piece, **kwargs):
        try:
            await on_piece(ChatStreamPiece(cumulative_reasoning="思考中", cumulative_text="第一段输出"))
            await asyncio.Event().wait()
        except asyncio.CancelledError:
            stopped.set()
            raise

    bundle.llm_client.stream_turn = AsyncMock(side_effect=stream)
    request = ai_engine_pb2.AgentReplyRequest(conversation_id="c", generation_id="g", user_question="你好")
    replies = bundle.servicer.StreamAgentReply(request, context)
    try:
        first = await asyncio.wait_for(anext(replies), 2)
        assert first.WhichOneof("payload") == "delta" and first.delta.cumulative_text == "第一段输出"
        context.cancelled.return_value = True
        context.add_done_callback.call_args.args[0](context)
        with pytest.raises(asyncio.CancelledError):
            await asyncio.wait_for(anext(replies), 2)
        assert stopped.is_set()
    finally:
        await replies.aclose()
        await bundle.close()
