"""Tests for `app/config.py` and external async clients (`bge_models`, `llm`, `go_tools`)."""
from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator
import json
from pathlib import Path
import types
from typing import Any

from unittest.mock import AsyncMock, Mock

import grpc
import httpx
from openai import APIStatusError, AsyncOpenAI
import pytest

from app.clients.bge_models import BgeModelsClient
from app.clients.go_tools import GoToolsClient, build_tool_operation_context
from app.clients.llm import LLMClient, ToolCallAccumulator
from app.config import AppConfig, load_config
from omnidesk.tool.v1 import business_tool_pb2, business_tool_pb2_grpc


def test_config_loads_dotenv_and_env_precedence(tmp_path: Path) -> None:
    dotenv_file = tmp_path / ".env"
    dotenv_file.write_text(
        "LLM_MODEL=deepseek-from-dotenv\n"
        "AI_GRPC_PORT=50099\n"
        "VISION_LLM_MODELS=ark-lite,ark-pro\n"
        "LLM_FALLBACK_ENABLED=true\n"
        "LLM_FALLBACK_API_KEYS=key1, key2 ,key1\n",
        encoding="utf-8",
    )
    cfg = load_config(
        environ={"LLM_MODEL": "deepseek-override", "LLM_API_KEY": "sk-primary"},
        load_dotenv_files=True,
        extra_dotenv_paths=[dotenv_file],
    )
    assert cfg.llm_model == "deepseek-override"
    assert cfg.llm_api_key == "sk-primary"
    assert cfg.ai_grpc_port == 50099
    assert cfg.vision_llm_models == ["ark-lite", "ark-pro"]
    assert cfg.llm_fallback_enabled is True
    assert cfg.llm_fallback_api_keys == ["key1", "key2"]
    assert cfg.pg_dsn == "postgresql://rag_user:rag_password@127.0.0.1:15432/customer_service_rag"
    assert cfg.rag_models_base_url == "http://127.0.0.1:18080"
    assert cfg.go_tool_grpc_addr == "127.0.0.1:50052"


async def test_bge_client_embed_sparse_filtering_rerank_classify_and_offline() -> None:
    cfg = load_config(environ={"RAG_EMBED_DIM": "4", "RAG_EMBED_BATCH_SIZE": "2"}, load_dotenv_files=False)

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/v1/embeddings":
            payload = json.loads(request.content.decode("utf-8"))
            inputs = payload["input"]
            data = []
            for i, text in enumerate(inputs):
                # Non-unit vector [3, 4, 0, 0] -> normalized [0.6, 0.8, 0, 0]
                sparse = [{"index": t, "value": 0.01 + t * 0.01} for t in range(300)]
                sparse.append({"index": 9999, "value": 0.049})  # below 0.05 threshold
                data.append(
                    {
                        "index": i,
                        "embedding": [3.0, 4.0, 0.0, float(len(text) * 0.0)],
                        "sparse_embedding": sparse,
                    }
                )
            return httpx.Response(200, json={"model": "BAAI/bge-m3", "data": data})

        if request.url.path == "/v1/rerank":
            return httpx.Response(
                200,
                json={
                    "model": "BAAI/bge-reranker-v2-m3",
                    "results": [
                        {"index": 1, "relevance_score": 0.92},
                        {"index": 0, "relevance_score": 0.41},
                    ],
                },
            )

        if request.url.path == "/v1/classify":
            return httpx.Response(
                200,
                json={
                    "model": "bert-intent",
                    "label": "DOMAIN_KNOWLEDGE",
                    "domain_score": 0.88,
                    "general_score": 0.12,
                    "elapsed_ms": 12,
                },
            )

        return httpx.Response(404)

    transport = httpx.MockTransport(handler)
    async with httpx.AsyncClient(base_url="http://127.0.0.1:18080", transport=transport) as hc:
        client = BgeModelsClient(cfg, http_client=hc)
        # Multi-batch encode (> batch_size=2) verifies length-bucketing restores original order
        embs = await client.embed(["短句", "这是一段明显更长的测试文本用于验证分桶排序还原", "中等长度文本"])
        assert embs is not None and len(embs) == 3
        assert pytest.approx(embs[0].dense, rel=1e-5) == [0.6, 0.8, 0.0, 0.0]
        assert len(embs[0].sparse) == 256
        assert all(weight >= 0.05 for _, weight in embs[0].sparse)
        assert 9999 not in embs[0].sparse_dict
        # Sorted descending by weight
        assert embs[0].sparse[0][1] >= embs[0].sparse[-1][1]

        ranked = await client.rerank("飞书多维表格", ["无关文档", "多维表格权限配置"], top_n=2)
        assert ranked is not None and [r.index for r in ranked] == [1, 0]

        intent = await client.classify_intent("怎么导出表格", previous_question="多维表格")
        assert intent is not None and intent.label == "DOMAIN_KNOWLEDGE" and intent.domain_score == 0.88

    # Offline resilience test: ConnectError must return None cleanly without raising
    def offline_handler(req: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("Connection refused", request=req)

    async with httpx.AsyncClient(base_url="http://127.0.0.1:18080", transport=httpx.MockTransport(offline_handler)) as hc_off:
        off_client = BgeModelsClient(cfg, http_client=hc_off)
        assert await off_client.embed_one("测试问题") is None
        assert await off_client.rerank("测试问题", ["文档A"]) is None
        assert await off_client.classify_intent("测试问题") is None
        assert await off_client.health() is None


async def test_llm_client_fallback_key_rotation_thinking_and_vision_chain() -> None:
    cfg = load_config(
        environ={
            "LLM_API_KEY": "sk-primary-broken",
            "LLM_FALLBACK_ENABLED": "true",
            "LLM_FALLBACK_API_KEYS": "sk-fb-1,sk-fb-2",
            "VISION_LLM_API_KEY": "sk-vision",
            "VISION_LLM_MODELS": "doubao-missing,doubao-working",
        },
        load_dotenv_files=False,
    )

    recorded_calls: list[tuple[str, dict[str, Any]]] = []

    class FakeCompletions:
        def __init__(self, api_key: str) -> None:
            self.api_key = api_key

        async def create(self, **kwargs: Any) -> Any:
            recorded_calls.append((self.api_key, kwargs))
            if self.api_key == "sk-primary-broken":
                raise TimeoutError("primary timed out")
            if self.api_key == "sk-vision":
                if kwargs["model"] == "doubao-missing":
                    req = httpx.Request("POST", "https://ark.cn-beijing.volces.com/api/v3/chat/completions")
                    resp = httpx.Response(404, request=req, json={"error": {"code": "InvalidEndpointOrModel.NotFound"}})
                    raise APIStatusError("model not found", response=resp, body={"error": "InvalidEndpointOrModel.NotFound"})
                msg = types.SimpleNamespace(content='{"productModule":"飞书云文档","errorCode":"E403","summary":"无权限访问"}')
                return types.SimpleNamespace(choices=[types.SimpleNamespace(message=msg, finish_reason="stop")])

            if kwargs.get("stream"):
                async def _gen():
                    yield types.SimpleNamespace(
                        choices=[
                            types.SimpleNamespace(
                                delta=types.SimpleNamespace(content="", reasoning_content="先思考步骤", tool_calls=None),
                                finish_reason=None,
                            )
                        ]
                    )
                    yield types.SimpleNamespace(
                        choices=[
                            types.SimpleNamespace(
                                delta=types.SimpleNamespace(content="这是备用模型的流式回答", reasoning_content=None, tool_calls=None),
                                finish_reason="stop",
                            )
                        ]
                    )

                return _gen()

            msg = types.SimpleNamespace(content="备用同步回答", reasoning_content="思考", tool_calls=None)
            return types.SimpleNamespace(choices=[types.SimpleNamespace(message=msg, finish_reason="stop")])

    def fake_factory(api_key: str, base_url: str, timeout: float) -> Any:
        return types.SimpleNamespace(
            chat=types.SimpleNamespace(completions=FakeCompletions(api_key))
        )

    now = [100.0]
    llm = LLMClient(cfg, client_factory=fake_factory, clock=lambda: now[0])

    pieces = []
    outcome = await llm.stream_turn(
        [{"role": "user", "content": "测试降级"}],
        enable_thinking=True,
        on_piece=lambda p: pieces.append(p),
    )
    assert outcome.ok is True
    assert outcome.candidate_name == "fallback-1"
    assert outcome.reasoning == "先思考步骤"
    assert outcome.text == "这是备用模型的流式回答"
    assert recorded_calls[0][0] == "sk-primary-broken"
    assert recorded_calls[0][1]["extra_body"] == {"thinking": {"type": "enabled"}}
    assert recorded_calls[1][0] == "sk-fb-1"

    # Second call while primary is in cooldown should go straight to sk-fb-1
    recorded_calls.clear()
    sync_out = await llm.complete_chat([{"role": "user", "content": "第二次调用"}], enable_thinking=False)
    assert sync_out.ok is True
    assert recorded_calls[0][0] == "sk-fb-1"
    assert recorded_calls[0][1]["extra_body"] == {"thinking": {"type": "disabled"}}

    # Vision fallback chain: doubao-missing (404) -> doubao-working (200) with video_url support
    recorded_calls.clear()
    vision_res = await llm.analyze_media(
        ["https://cdn.example.com/demo.mp4"],
        "请识别录屏报错",
        media_type="VIDEO",
    )
    assert "飞书云文档" in vision_res
    assert [c[1]["model"] for c in recorded_calls] == ["doubao-missing", "doubao-working"]
    user_parts = recorded_calls[-1][1]["messages"][-1]["content"]
    assert user_parts[0] == {"type": "video_url", "video_url": {"url": "https://cdn.example.com/demo.mp4"}}


async def test_go_tools_grpc_client_operation_id_and_rpcs() -> None:
    received_ops: list[str] = []

    class FakeGoBusinessServicer(business_tool_pb2_grpc.BusinessToolServiceServicer):
        async def CreateWorkOrder(self, request, context):
            received_ops.append(request.ctx.operation_id)
            return business_tool_pb2.WorkOrderToolResponse(
                ok=True,
                status="CREATED",
                observation='{"general_response":{"result":"created","work_order_id":101}}',
                work_order=business_tool_pb2.WorkOrderSummaryItem(
                    work_order_id=101,
                    ticket_no="WO-2026-101",
                    domain="BUG",
                    scene_code=request.scene_code,
                    scene_name="功能异常反馈",
                    title_summary=request.title_summary,
                    status="PENDING",
                ),
            )

        async def CancelWorkOrder(self, request, context):
            received_ops.append(request.ctx.operation_id)
            return business_tool_pb2.WorkOrderToolResponse(
                ok=True,
                status="CANCELLED",
                observation='{"general_response":{"result":"cancelled","work_order_id":101}}',
            )

        async def QueryWorkOrders(self, request, context):
            return business_tool_pb2.QueryWorkOrdersToolResponse(
                ok=True,
                observation='{"general_response":{"total":1}}',
                items=[
                    business_tool_pb2.WorkOrderSummaryItem(
                        work_order_id=101,
                        ticket_no="WO-2026-101",
                        scene_code="bug.general",
                        status="PENDING",
                    )
                ],
            )

        async def RequestHumanHandoff(self, request, context):
            received_ops.append(request.ctx.operation_id)
            return business_tool_pb2.HumanHandoffToolResponse(
                ok=True,
                mode="QUEUEING",
                observation="已登记人工排队",
            )

    server = grpc.aio.server()
    business_tool_pb2_grpc.add_BusinessToolServiceServicer_to_server(FakeGoBusinessServicer(), server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()

    client = GoToolsClient(f"127.0.0.1:{port}")
    try:
        op_ctx = build_tool_operation_context(
            agent_task_id="task_99",
            step_no=2,
            tool_call_id="call_abc",
            tool_name="create_work_order",
            customer_id="cust_1",
        )
        assert op_ctx.operation_id == "task_99:2:call_abc"

        created = await client.create_work_order(
            ctx=op_ctx,
            scene_code="bug.general",
            title_summary="多维表格导出闪退",
            payload_json='{"ticket_title":"导出闪退"}',
        )
        assert created.ok is True and created.work_order.work_order_id == 101

        queried = await client.query_work_orders(customer_id="cust_1")
        assert queried.ok is True and len(queried.items) == 1

        cancel_ctx = build_tool_operation_context(
            agent_task_id="task_99",
            step_no=3,
            tool_call_id="call_cancel",
            tool_name="cancel_work_order",
        )
        cancelled = await client.cancel_work_order(ctx=cancel_ctx, work_order_id=101)
        assert cancelled.ok is True and cancelled.status == "CANCELLED"

        handoff_ctx = build_tool_operation_context(
            agent_task_id="task_99",
            step_no=4,
            tool_call_id="call_handoff",
            tool_name="transfer_to_human",
        )
        handoff = await client.request_human_handoff(ctx=handoff_ctx, reason="需要后台核查")
        assert handoff.ok is True and handoff.mode == "QUEUEING"

        assert received_ops == [
            "task_99:2:call_abc",
            "task_99:3:call_cancel",
            "task_99:4:call_handoff",
        ]
    finally:
        await client.close()
        await server.stop(grace=None)


def test_config_nonfinite_values_and_secret_repr() -> None:
    cfg = load_config({
        "LLM_API_KEY": "sensitive-primary", "LLM_FALLBACK_API_KEYS": "sensitive-backup,sensitive-backup",
        "QINIU_KODO_SECRET_KEY": "sensitive-object-store", "PG_DSN": "sensitive-db-uri",
        "LLM_TIMEOUT_SECONDS": "inf", "RAG_DENSE_WEIGHT": "NaN", "RAG_CHILD_OVERLAP_CHARS": "-4",
        "RAGAS_JUDGE_API_KEY": "$" + "{MISSING}", "RAG_EMBED_BATCH_SIZE": "bad",
    }, load_dotenv_files=False)
    assert "sensitive" not in repr(cfg)
    assert cfg.llm_fallback_api_keys == ["sensitive-backup"]
    assert not cfg.ragas_judge_api_key
    assert cfg.rag_child_overlap_chars == 0
    assert cfg.llm_timeout_seconds == 90.0 and cfg.rag_dense_weight == 0.65
    assert cfg.rag_embed_batch_size == 32


async def test_bge_concurrent_lazy_pool_and_borrowed_client(monkeypatch: pytest.MonkeyPatch) -> None:
    pool = AsyncMock()
    pool.request.side_effect = lambda *args, **kwargs: httpx.Response(
        200, request=httpx.Request("GET", "http://model/health"), json={"status": "ok"},
    )
    factory = Mock(return_value=pool)
    monkeypatch.setattr(httpx, "AsyncClient", factory)
    client = BgeModelsClient(AppConfig())
    factory.assert_not_called()
    health = await asyncio.gather(*(client.health() for _ in range(20)))
    assert all(result == {"status": "ok"} for result in health)
    factory.assert_called_once()
    await asyncio.gather(client.close(), client.close())
    pool.aclose.assert_awaited_once()
    with pytest.raises(RuntimeError):
        await client.health()

    external = AsyncMock()
    await BgeModelsClient(AppConfig(), http_client=external).close()
    external.aclose.assert_not_called()


async def test_bge_ingest_retry_order_and_malformed_vectors(monkeypatch: pytest.MonkeyPatch) -> None:
    attempts = 0
    sleep = AsyncMock()
    monkeypatch.setattr(asyncio, "sleep", sleep)

    def handle(request: httpx.Request) -> httpx.Response:
        nonlocal attempts
        attempts += 1
        if attempts == 1:
            return httpx.Response(429)
        items = json.loads(request.content)["input"]
        data = [{"index": i, "embedding": [len(text), 1]} for i, text in enumerate(items)]
        if "invalid" in items:
            data[0]["embedding"] = ["NaN", 1]
        if "duplicate" in items:
            data[1]["index"] = 0
        return httpx.Response(200, json={"data": data[::-1]})

    cfg = AppConfig(rag_embed_dim=2, rag_embed_batch_size=2)
    async with httpx.AsyncClient(base_url="http://model", transport=httpx.MockTransport(handle)) as pool:
        client = BgeModelsClient(cfg, http_client=pool)
        encoded = await client.embed(["abcd", "a", "ab"], is_ingest=True)
        assert encoded and [e.dense[0] / e.dense[1] for e in encoded] == pytest.approx([4, 1, 2])
        assert await client.embed(["invalid"], is_ingest=True) is None
        assert await client.embed(["duplicate", "value"], is_ingest=True) is None
        assert attempts == 5
        sleep.assert_awaited_once()


async def test_go_client_one_owned_channel_and_unknown_write(monkeypatch: pytest.MonkeyPatch) -> None:
    channel = AsyncMock()
    stub = AsyncMock()
    stub.CreateWorkOrder.side_effect = TimeoutError("private message")
    create_channel = Mock(return_value=channel)
    make_stub = Mock(return_value=stub)
    monkeypatch.setattr(grpc.aio, "insecure_channel", create_channel)
    monkeypatch.setattr(business_tool_pb2_grpc, "BusinessToolServiceStub", make_stub)
    client = GoToolsClient()
    await asyncio.gather(*(client.query_work_orders(customer_id="c") for _ in range(30)))
    create_channel.assert_called_once()
    make_stub.assert_called_once_with(channel)
    with pytest.raises(ValueError, match="operation_id"):
        await client.request_human_handoff(ctx=business_tool_pb2.ToolOperationContext())
    stub.RequestHumanHandoff.assert_not_called()
    ctx = build_tool_operation_context(agent_task_id="task", step_no=1, tool_call_id="x", tool_name="create")
    response = await client.create_work_order(ctx=ctx, scene_code="bug.general")
    assert not response.ok and response.status == "UNKNOWN_RESULT"
    assert "private message" not in response.observation
    stub.CreateWorkOrder.assert_awaited_once()
    assert stub.CreateWorkOrder.await_args.args[0].ctx.operation_id == "task:1:x"
    await asyncio.gather(client.close(), client.close())
    channel.close.assert_awaited_once()


def test_interleaved_tool_sse_arguments_and_late_ids() -> None:
    calls = ToolCallAccumulator()
    calls.absorb([{"index": 1, "function": {"name": "second", "arguments": '{"a":'}}])
    calls.absorb([{"index": 0, "id": "x", "function": {"name": "first", "arguments": "{"}}])
    calls.absorb([{"index": 1, "id": "y", "function": {"arguments": "2}"}}])
    calls.absorb([{"id": "x", "function": {"arguments": '{"b":1}'}}])
    assert [(c.id, c.name, json.loads(c.arguments)) for c in calls.finish()] == [
        ("x", "first", {"b": 1}), ("y", "second", {"a": 2}),
    ]


async def test_llm_sdk_sse_cancel_closes_stream_and_never_replays() -> None:
    waiting, closed = asyncio.Event(), asyncio.Event()

    class BlockingSSE(httpx.AsyncByteStream):
        async def __aiter__(self) -> AsyncIterator[bytes]:
            for delta in [{"reasoning_content": "推"}, {"reasoning_content": "推理"}, {"content": "答"}]:
                data = json.dumps({"choices": [{"delta": delta, "index": 0}]}, ensure_ascii=False)
                wire = f"data: {data}\r\n\r\n".encode()
                yield wire[:12]
                yield wire[12:]
            waiting.set()
            await asyncio.Event().wait()

        async def aclose(self) -> None:
            closed.set()

    def factory(api_key: str, url: str, timeout: float) -> AsyncOpenAI:
        transport = httpx.MockTransport(lambda req: httpx.Response(
            200, headers={"content-type": "text/event-stream"}, stream=BlockingSSE(),
        ))
        return AsyncOpenAI(api_key=api_key, base_url=url, max_retries=0, http_client=httpx.AsyncClient(transport=transport))

    create = Mock(side_effect=factory)
    cfg = AppConfig(llm_api_key="test", llm_fallback_enabled=True, llm_fallback_api_keys=["other"])
    llm = LLMClient(cfg, client_factory=create)
    pieces = []
    task = asyncio.create_task(llm.stream_turn([{"role": "user", "content": "q"}], on_piece=pieces.append))
    try:
        await asyncio.wait_for(waiting.wait(), 3)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        assert closed.is_set()
        assert pieces[-1].cumulative_reasoning == "推理" and pieces[-1].cumulative_text == "答"
        create.assert_called_once()
    finally:
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)
        await llm.close()


async def test_llm_partial_stream_failure_no_replay_and_factory_reuse() -> None:
    async def stream() -> AsyncIterator[dict[str, Any]]:
        yield {"choices": [{"delta": {"content": "partial"}}]}
        raise httpx.ReadError("connection lost")

    sdk = AsyncMock()
    sdk.chat.completions.create.side_effect = lambda **kw: stream()
    factory = Mock(return_value=sdk)
    llm = LLMClient(
        AppConfig(llm_api_key="first", llm_fallback_enabled=True, llm_fallback_api_keys=["second"],
                  llm_fallback_cooldown_seconds=0),
        client_factory=factory,
    )
    results = await asyncio.gather(*(llm.stream_turn([]) for _ in range(8)))
    assert all(not r.ok and r.error_code == "STREAM_INTERRUPTED" for r in results)
    factory.assert_called_once()
    assert sdk.chat.completions.create.await_count == 8
    await asyncio.gather(llm.close(), llm.close())
    sdk.aclose.assert_awaited_once()
