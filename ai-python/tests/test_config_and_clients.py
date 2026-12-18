"""Tests for `app/config.py` and external async clients (`bge_models`, `llm`, `go_tools`)."""
from __future__ import annotations

from pathlib import Path
import types
from typing import Any

import grpc
import httpx
from openai import APIStatusError
import pytest

from app.clients.bge_models import BgeModelsClient
from app.clients.go_tools import GoToolsClient, build_tool_operation_context
from app.clients.llm import LLMClient
from app.config import load_config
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
            import json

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
