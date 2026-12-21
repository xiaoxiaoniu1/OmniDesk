"""Tests for 3-tier IntentClassifier, ContextCompactor, and native LangGraph AgentOrchestrator."""
from __future__ import annotations

import asyncio
import json
from typing import Any
from unittest.mock import AsyncMock

import pytest

from app.agent.context_compactor import ContextCompactor, estimate_token_units, mask_secrets
from app.agent.graph import AgentOrchestrator, strip_citations
from app.agent.intent import IntentClassifier, IntentType
from app.clients.bge_models import BertIntentResult
from app.clients.go_tools import GoToolsClient
from app.clients.llm import ChatStreamPiece, ChatTurnOutcome, ToolCallSpec
from app.config import AppConfig, load_config
from app.rag.retriever import RetrievalOutcome, RetrievedHit
from omnidesk.ai.v1 import ai_engine_pb2
from omnidesk.tool.v1 import business_tool_pb2


async def test_three_tier_intent_classifier() -> None:
    cfg = load_config(load_dotenv_files=False)
    bge_mock = AsyncMock()
    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = True

    classifier = IntentClassifier(cfg, bge_client=bge_mock, llm_client=llm_mock)

    # 1. Tier 1 Rule Fast-Path: CHITCHAT, HANDOFF_HUMAN, WORK_ORDER (0 external calls)
    d_chat = await classifier.classify("你好呀！")
    assert d_chat.intent == IntentType.CHITCHAT and d_chat.source == "RULE"

    d_handoff = await classifier.classify("请帮我转接人工客服")
    assert d_handoff.intent == IntentType.HANDOFF_HUMAN and d_handoff.source == "RULE"

    d_wo_rule = await classifier.classify("帮我查一下我的工单进度")
    assert d_wo_rule.intent == IntentType.WORK_ORDER and d_wo_rule.source == "RULE"
    bge_mock.classify_intent.assert_not_called()
    llm_mock.complete_chat.assert_not_called()

    # 2. Tier 2 BERT high confidence DOMAIN_KNOWLEDGE (>= 0.70) and GENERAL (<= 0.30)
    bge_mock.classify_intent.return_value = BertIntentResult(
        label="DOMAIN_KNOWLEDGE",
        domain_score=0.91,
        general_score=0.09,
    )
    d_bert_dom = await classifier.classify("飞书云文档单个文件夹最多支持多少篇文档？")
    assert d_bert_dom.intent == IntentType.DOMAIN_KNOWLEDGE and d_bert_dom.source == "BERT"
    llm_mock.complete_chat.assert_not_called()

    bge_mock.classify_intent.return_value = BertIntentResult(
        label="GENERAL",
        domain_score=0.14,
        general_score=0.86,
    )
    d_bert_gen = await classifier.classify("今天北京天气怎么样")
    assert d_bert_gen.intent == IntentType.GENERAL and d_bert_gen.source == "BERT"

    # 3. Tier 2 BERT gray-zone (0.48) -> escalates to Tier 3 Fast LLM
    bge_mock.classify_intent.return_value = BertIntentResult(
        label="DOMAIN_KNOWLEDGE",
        domain_score=0.48,
        general_score=0.52,
    )
    llm_mock.complete_chat.return_value = ChatTurnOutcome(
        ok=True,
        text='{"intent": "WORK_ORDER_INVOICE"}',
        finish_reason="STOP",
    )
    d_llm = await classifier.classify("我之前那笔订单抬头填错了想重开")
    assert d_llm.intent == IntentType.WORK_ORDER
    assert d_llm.source == "LLM"
    assert d_llm.sub_intent == "WORK_ORDER_INVOICE"


async def test_context_compactor_budget_secret_masking_and_attachment_summary() -> None:
    assert "sk-secret123456789" not in mask_secrets("密钥是 sk-secret123456789 请勿外泄")
    assert "signature=abc" not in mask_secrets("https://kodo.example.com/a.png?e=123&token=xyz&signature=abc")

    cfg = load_config(environ={"AGENT_HISTORY_CHAR_BUDGET": "450"}, load_dotenv_files=False)
    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = False
    llm_mock.is_vision_configured = True
    llm_mock.analyze_media.return_value = (
        '{"productModule":"飞书多维表格","errorCode":"ERR_EXPORT_403","summary":"导出按钮置灰提示无权限"}'
    )

    compactor = ContextCompactor(cfg, llm_client=llm_mock)
    long_history = [
        ai_engine_pb2.HistoryMessage(
            message_id=f"m_{i}",
            seq=i,
            sender_type="CUSTOMER" if i % 2 == 1 else "AI",
            message_type="TEXT",
            content=f"第{i}轮历史消息：" + ("关于多维表格权限与视图导出的背景细节讨论。" * 5),
        )
        for i in range(1, 10)
    ]
    attachments = [
        ai_engine_pb2.AttachmentMeta(
            attachment_id="att_img_1",
            name="error.png",
            mime="image/png",
            size=2048,
            signed_url="https://kodo.example.com/error.png?token=sec",
        )
    ]

    ctx = await compactor.prepare_turn_context(
        user_question="请结合截图帮我看下为什么不能导出？",
        history=long_history,
        current_attachments=attachments,
    )
    assert ctx.compacted_older_count > 0
    assert ctx.summary_used is True
    assert "att_img_1" in ctx.allowed_attachments
    assert len(ctx.media_summaries) == 1
    assert ctx.media_summaries[0].error_code == "ERR_EXPORT_403"

    # Second turn with same attachment_id must hit in-memory cache without re-calling Vision LLM
    await compactor.prepare_turn_context(
        user_question="追问一下",
        current_attachments=attachments,
    )
    assert llm_mock.analyze_media.call_count == 1


async def test_langgraph_react_tool_loop_streaming_deltas_and_citations() -> None:
    assert strip_citations("支持导出 Excel[资料1] 和 CSV[资料 2](https://feishu.cn)。[资料", streaming=True) == "支持导出 Excel 和 CSV。"

    cfg = load_config(load_dotenv_files=False)
    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = True
    llm_mock.is_vision_configured = False

    # Turn 1 (react_reason): requests `search_knowledge` + `create_work_order`
    # Turn 2 (react_reason): outputs READY -> transitions to `final_answer`
    # Turn 3 (final_answer): streams reasoning + cited answer cleanly with finish_reason="STOP"
    call_counter = [0]

    async def fake_stream_turn(messages: list[dict[str, Any]], **kwargs: Any) -> ChatTurnOutcome:
        call_counter[0] += 1
        on_piece = kwargs.get("on_piece")
        if call_counter[0] == 1:
            return ChatTurnOutcome(
                ok=True,
                tool_calls=[
                    ToolCallSpec(
                        id="call_search_1",
                        name="search_knowledge",
                        arguments='{"query":"飞书多维表格导出限制","strategy":"DIRECT"}',
                    ),
                    ToolCallSpec(
                        id="call_wo_1",
                        name="create_work_order",
                        arguments='{"scene_code":"bug.general","title_summary":"导出按钮异常","payload":{"ticket_title":"导出按钮异常"}}',
                    ),
                ],
                finish_reason="TOOL_CALLS",
            )
        if call_counter[0] == 2:
            return ChatTurnOutcome(ok=True, text="READY", finish_reason="STOP")

        # Final answer streaming with 3 chunks (> 40 chars jump to trigger intermediate StreamDelta flushes)
        chunks = [
            ("先核对检索资料与工单回执。", "根据官方说明，多维表格单次最多导出 10 万行数据[资料1]。"),
            ("先核对检索资料与工单回执。", "根据官方说明，多维表格单次最多导出 10 万行数据[资料1]。同时已为您创建异常排查工单（单号 WO-888），工程师将尽快跟进处理。"),
        ]
        for r_cum, t_cum in chunks:
            if on_piece is not None:
                await on_piece(ChatStreamPiece(cumulative_reasoning=r_cum, cumulative_text=t_cum))
        return ChatTurnOutcome(
            ok=True,
            reasoning=chunks[-1][0],
            text=chunks[-1][1],
            finish_reason="STOP",
        )

    llm_mock.stream_turn.side_effect = fake_stream_turn

    intent_mock = AsyncMock()
    intent_mock.classify.return_value = AsyncMock(
        intent=IntentType.DOMAIN_KNOWLEDGE,
        source="BERT",
        sub_intent="",
    )

    retriever_mock = AsyncMock()
    retriever_mock.search.return_value = RetrievalOutcome(
        hits=[
            RetrievedHit(
                doc_id="doc:bitable_export",
                title="多维表格导出说明",
                url="https://www.feishu.cn/hc/zh-CN/articles/bitable_export",
                product="飞书多维表格",
                snippet="多维表格单次最多导出 10 万行数据。",
                score=0.93,
            )
        ],
        rewritten_queries=["飞书多维表格导出限制"],
        rerank_status="OK",
        rerank_ms=14,
        index_signature="sig-v4",
        effective_strategy="DIRECT",
    )

    go_stub_mock = AsyncMock()
    go_stub_mock.CreateWorkOrder.return_value = business_tool_pb2.WorkOrderToolResponse(
        ok=True,
        status="CREATED",
        observation='{"general_response":{"result":"created","work_order_id":888}}',
        work_order=business_tool_pb2.WorkOrderSummaryItem(
            work_order_id=888,
            ticket_no="WO-888",
            domain="BUG",
            scene_code="bug.general",
            scene_name="功能异常反馈",
            title_summary="导出按钮异常",
            status="PENDING",
        ),
    )
    go_tools = GoToolsClient(stub=go_stub_mock)

    orchestrator = AgentOrchestrator(
        cfg,
        llm_client=llm_mock,
        intent_classifier=intent_mock,
        context_compactor=ContextCompactor(cfg, llm_client=llm_mock),
        retriever=retriever_mock,
        go_tools=go_tools,
    )

    events: list[ai_engine_pb2.AgentReplyEvent] = []
    req = ai_engine_pb2.AgentReplyRequest(
        conversation_id="conv_1",
        session_id="sess_1",
        customer_id="cust_1",
        user_message_id="msg_1",
        generation_id="gen_1",
        agent_task_id="task_1",
        user_question="多维表格导出限制是多少？另外帮我提个导出按钮异常的Bug工单",
    )
    await orchestrator.run_stream(req, events.append)

    deltas = [e.delta for e in events if e.WhichOneof("payload") == "delta"]
    assert len(deltas) >= 2
    assert [d.chunk_seq for d in deltas] == list(range(1, len(deltas) + 1))
    assert "[资料1]" not in deltas[-1].cumulative_text

    assert events[-1].WhichOneof("payload") == "final"
    final_res = events[-1].final
    assert final_res.ai_reply_status == "GENERATED"
    assert "[资料1]" not in final_res.content
    assert "10 万行" in final_res.content and "WO-888" in final_res.content
    assert final_res.detail == "先核对检索资料与工单回执。"
    assert len(final_res.sources) == 1 and final_res.sources[0].doc_id == "doc:bitable_export"
    assert final_res.card.type == "WORK_ORDER"
    assert final_res.card.work_orders[0].work_order_id == 888

    step_traces = json.loads(final_res.trace.agent_trace_json)
    nodes_visited = [t["node"] for t in step_traces]
    assert nodes_visited == [
        "intent_router",
        "react_reason",
        "react_act",
        "react_act",
        "react_reason",
        "final_answer",
    ]
    act_tools = [t["toolName"] for t in step_traces if t["node"] == "react_act"]
    assert act_tools == ["search_knowledge", "create_work_order"]
    ctx = go_stub_mock.CreateWorkOrder.await_args.args[0].ctx
    assert ctx.operation_id == "task_1:1:call_wo_1"
    assert (ctx.tool_name, ctx.customer_id, ctx.source_message_id) == ("create_work_order", "cust_1", "msg_1")


async def test_langgraph_query_and_cancel_work_order_tools() -> None:
    cfg = load_config(load_dotenv_files=False)
    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = True
    llm_mock.is_vision_configured = False

    turn_idx = [0]

    async def stream_wo_query_and_cancel(messages: list[dict[str, Any]], **kwargs: Any) -> ChatTurnOutcome:
        turn_idx[0] += 1
        if turn_idx[0] == 1:
            return ChatTurnOutcome(
                ok=True,
                tool_calls=[
                    ToolCallSpec(
                        id="c_query",
                        name="query_work_orders",
                        arguments='{"scene_code":"bug.general","limit":5}',
                    ),
                    ToolCallSpec(
                        id="c_cancel",
                        name="cancel_work_order",
                        arguments='{"work_order_id":888,"reason":"user_cancelled"}',
                    ),
                ],
                finish_reason="TOOL_CALLS",
            )
        return ChatTurnOutcome(
            ok=True,
            text="已为您查询并取消编号为 888 的 Bug 反馈工单。",
            finish_reason="STOP",
        )

    llm_mock.stream_turn.side_effect = stream_wo_query_and_cancel

    intent_mock = AsyncMock()
    intent_mock.classify.return_value = AsyncMock(
        intent=IntentType.WORK_ORDER,
        source="RULE",
        sub_intent="WORK_ORDER_ACTION",
    )

    go_stub = AsyncMock()
    go_stub.QueryWorkOrders.return_value = business_tool_pb2.QueryWorkOrdersToolResponse(
        ok=True,
        observation='{"general_response":{"total":1}}',
        items=[
            business_tool_pb2.WorkOrderSummaryItem(
                work_order_id=888,
                ticket_no="WO-888",
                scene_code="bug.general",
                status="PENDING",
            )
        ],
    )
    go_stub.CancelWorkOrder.return_value = business_tool_pb2.WorkOrderToolResponse(
        ok=True,
        status="CANCELLED",
        observation='{"general_response":{"result":"cancelled","work_order_id":888}}',
        work_order=business_tool_pb2.WorkOrderSummaryItem(
            work_order_id=888,
            ticket_no="WO-888",
            scene_code="bug.general",
            status="CANCELLED",
        ),
    )

    orchestrator = AgentOrchestrator(
        cfg,
        llm_client=llm_mock,
        intent_classifier=intent_mock,
        context_compactor=ContextCompactor(cfg, llm_client=llm_mock),
        retriever=AsyncMock(),
        go_tools=GoToolsClient(stub=go_stub),
    )

    events: list[ai_engine_pb2.AgentReplyEvent] = []
    req = ai_engine_pb2.AgentReplyRequest(
        conversation_id="conv_wo",
        customer_id="cust_wo",
        generation_id="gen_wo",
        agent_task_id="task_wo",
        user_question="帮我撤回取消刚才提交的 Bug 工单",
    )
    await orchestrator.run_stream(req, events.append)

    assert events[-1].WhichOneof("payload") == "final"
    final_res = events[-1].final
    assert final_res.ai_reply_status == "GENERATED"
    assert "888" in final_res.content
    assert final_res.card.type == "WORK_ORDER"
    assert final_res.card.title == "工单已取消"
    assert final_res.card.work_orders[0].status == "CANCELLED"
    assert go_stub.QueryWorkOrders.await_args.args[0].customer_id == "cust_wo"
    assert go_stub.CancelWorkOrder.await_args.args[0].ctx.operation_id == "task_wo:1:c_cancel"


async def test_langgraph_mid_stream_abort_emits_fallback_handoff_never_final() -> None:
    cfg = load_config(load_dotenv_files=False)
    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = True
    llm_mock.is_vision_configured = False

    async def broken_mid_stream(messages: list[dict[str, Any]], **kwargs: Any) -> ChatTurnOutcome:
        on_piece = kwargs.get("on_piece")
        if on_piece is not None:
            # Emits partial half-sentence delta before TCP drop / missing finish_reason!
            await on_piece(ChatStreamPiece(cumulative_reasoning="", cumulative_text="您好，这个问题可以通过以下步骤"))
        return ChatTurnOutcome(
            ok=False,
            text="您好，这个问题可以通过以下步骤",
            finish_reason="",
            error_code="STREAM_INTERRUPTED",
        )

    llm_mock.stream_turn.side_effect = broken_mid_stream

    intent_mock = AsyncMock()
    intent_mock.classify.return_value = AsyncMock(
        intent=IntentType.CHITCHAT,
        source="RULE",
        sub_intent="",
    )

    orchestrator = AgentOrchestrator(
        cfg,
        llm_client=llm_mock,
        intent_classifier=intent_mock,
        context_compactor=ContextCompactor(cfg, llm_client=llm_mock),
        retriever=AsyncMock(),
        go_tools=GoToolsClient(stub=AsyncMock()),
    )

    events: list[ai_engine_pb2.AgentReplyEvent] = []
    req = ai_engine_pb2.AgentReplyRequest(
        conversation_id="conv_abort",
        generation_id="gen_abort",
        user_question="你好",
    )
    await orchestrator.run_stream(req, events.append)

    # Partial delta was flushed, THEN terminal event MUST be `fallback` (with HANDOFF card), NEVER `final`!
    assert any(e.WhichOneof("payload") == "delta" for e in events)
    assert not any(e.WhichOneof("payload") == "final" for e in events)
    assert events[-1].WhichOneof("payload") == "fallback"
    fb = events[-1].fallback
    assert fb.error_code == "STREAM_INTERRUPTED"
    assert fb.card.type == "HANDOFF"
    assert fb.trace.channel == "ERROR"


async def test_langgraph_inspect_attachment_access_control_and_transfer_to_human_tool() -> None:
    cfg = load_config(load_dotenv_files=False)
    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = True
    llm_mock.is_vision_configured = True
    llm_mock.analyze_media.return_value = '{"productModule":"飞书管理后台","errorCode":"E_PERM","summary":"需要超管权限"}'
    llm_mock.inspect_attachment.return_value = "右下角报错码为 E_PERM_9001（需企业超级管理员操作）"

    step_counter = [0]

    async def stream_with_inspect_and_handoff(messages: list[dict[str, Any]], **kwargs: Any) -> ChatTurnOutcome:
        step_counter[0] += 1
        if step_counter[0] == 1:
            return ChatTurnOutcome(
                ok=True,
                tool_calls=[
                    ToolCallSpec(
                        id="c_inspect_ok",
                        name="inspect_attachment",
                        arguments='{"attachment_id":"att_allowed","focus_question":"读取右下角报错码"}',
                    ),
                    ToolCallSpec(
                        id="c_inspect_denied",
                        name="inspect_attachment",
                        arguments='{"attachment_id":"att_other_session","focus_question":"越权读图"}',
                    ),
                ],
                finish_reason="TOOL_CALLS",
            )
        return ChatTurnOutcome(
            ok=True,
            tool_calls=[
                ToolCallSpec(
                    id="c_handoff",
                    name="transfer_to_human",
                    arguments='{"reason":"报错 E_PERM_9001 需企业后台人工客服协助核查权限。"}',
                )
            ],
            finish_reason="TOOL_CALLS",
        )

    llm_mock.stream_turn.side_effect = stream_with_inspect_and_handoff

    intent_mock = AsyncMock()
    intent_mock.classify.return_value = AsyncMock(
        intent=IntentType.DOMAIN_KNOWLEDGE,
        source="BERT",
        sub_intent="",
    )

    go_stub = AsyncMock()
    go_stub.RequestHumanHandoff.return_value = business_tool_pb2.HumanHandoffToolResponse(
        ok=True,
        mode="QUEUEING",
        observation="已登记人工转接",
    )

    orchestrator = AgentOrchestrator(
        cfg,
        llm_client=llm_mock,
        intent_classifier=intent_mock,
        context_compactor=ContextCompactor(cfg, llm_client=llm_mock),
        retriever=AsyncMock(),
        go_tools=GoToolsClient(stub=go_stub),
    )

    events: list[ai_engine_pb2.AgentReplyEvent] = []
    req = ai_engine_pb2.AgentReplyRequest(
        conversation_id="conv_vis",
        session_id="sess_vis",
        customer_id="cust_vis",
        generation_id="gen_vis",
        agent_task_id="task_vis",
        user_question="请看下这张截图右下角的报错码并帮我处理",
        current_attachments=[
            ai_engine_pb2.AttachmentMeta(
                attachment_id="att_allowed",
                name="admin_err.png",
                mime="image/png",
                signed_url="https://kodo.example.com/admin_err.png?token=ok",
            )
        ],
    )
    await orchestrator.run_stream(req, events.append)

    assert events[-1].WhichOneof("payload") == "final"
    final_res = events[-1].final
    assert final_res.ai_reply_status == "HANDOFF"
    assert final_res.card.type == "HANDOFF"
    assert "E_PERM_9001" in final_res.card.description

    traces = json.loads(final_res.trace.agent_trace_json)
    statuses = {(t["toolName"], t["status"]) for t in traces if t["node"] == "react_act"}
    assert ("inspect_attachment", "OK") in statuses
    assert ("inspect_attachment", "FORBIDDEN") in statuses
    assert ("transfer_to_human", "HANDOFF") in statuses
    assert go_stub.RequestHumanHandoff.await_args.args[0].ctx.operation_id == "task_vis:2:c_handoff"


@pytest.mark.parametrize(
    ("kind", "question", "history", "expected"),
    [
        ("video/mp4", "", "补充复现步骤和报错截图", "Bug"),
        ("image/png", "[图片]；[视频]", "对公转账开票，请上传付款凭证", "发票"),
    ],
)
async def test_graph_media_sticky_preserves_work_order_without_reclassification(
    kind: str, question: str, history: str, expected: str,
) -> None:
    cfg = AppConfig()
    model = AsyncMock(is_chat_configured=False, is_vision_configured=True)
    model.analyze_media.return_value = '{"summary":"画面文字模糊"}'
    model.stream_turn.return_value = ChatTurnOutcome(ok=True, text="请确认已收集的信息。")
    classifier = AsyncMock()
    agent = AgentOrchestrator(cfg, model, classifier, ContextCompactor(cfg, model), AsyncMock(), AsyncMock())
    attachment = ai_engine_pb2.AttachmentMeta(attachment_id="a", mime=kind, signed_url="https://media.test/a?token=secret")
    request = ai_engine_pb2.AgentReplyRequest(
        user_question=question, user_message_id="trigger", current_attachments=[attachment],
        history=[
            ai_engine_pb2.HistoryMessage(sender_type="AI", content=history),
            ai_engine_pb2.HistoryMessage(
                message_id="trigger", sender_type="CUSTOMER", content=question, attachments=[attachment],
            ),
        ],
    )
    events: list[ai_engine_pb2.AgentReplyEvent] = []
    await agent.run_stream(request, events.append)
    classifier.classify.assert_not_awaited()
    model.analyze_media.assert_awaited_once()
    assert model.analyze_media.await_args.kwargs["media_type"] == kind.split("/")[0].upper()
    model.stream_turn.assert_awaited_once()
    args = model.stream_turn.await_args
    assert expected in args.args[0][0]["content"] and "secret" not in str(args.args[0])
    assert args.kwargs["on_piece"] is None and args.kwargs["early_stop_plain_chars"] == 0
    final = events[-1].final
    assert final.trace.intent == "WORK_ORDER"
    assert json.loads(final.trace.agent_trace_json)[0]["toolName"] == "WO_MEDIA_STICKY"


@pytest.mark.parametrize("failure", [TimeoutError(), ChatTurnOutcome(True, '{"summary":"伪造 [消息:missing]"}')])
async def test_token_budget_preserves_old_slots_recent_text_and_source_boundaries(failure: object) -> None:
    cfg = AppConfig(agent_history_char_budget=520)
    model = AsyncMock(is_chat_configured=True, is_vision_configured=False)
    if isinstance(failure, BaseException):
        model.complete_chat.side_effect = failure
    else:
        model.complete_chat.return_value = failure
    turns = [
        {"message_id": "tax", "sender_type": "CUSTOMER", "content": "发票抬头：测试公司，税号：TAX123，金额：860元"},
        {"message_id": "status", "sender_type": "AI", "content": "工单状态：待补充付款凭证"},
        *[{"sender_type": "USER", "content": "进一步描述问题和背景" * 32} for _ in range(40)],
        {"sender_type": "USER", "content": "token=not-for-model"},
        {"sender_type": "USER", "content": "用户最后给出的原始补充"},
        {"sender_type": "AI", "content": "收到"},
        {"sender_type": "CUSTOMER", "message_id": "turn", "content": "下一步怎么办"},
    ]
    ctx = await ContextCompactor(cfg, model).prepare_turn_context(
        history=turns, user_question="下一步怎么办", user_message_id="turn",
    )
    assert ctx.summary_used and ctx.compacted_older_count >= 40
    texts = [m["content"] for m in ctx.history_messages]
    assert texts[-3:] == ["用户最后给出的原始补充", "收到", "下一步怎么办"]
    assert ctx.previous_user_question == texts[-3]
    assert sum(map(len, texts[:-1])) <= 520
    assert sum(map(estimate_token_units, texts[:-1])) <= 520
    assert estimate_token_units("中文abc") == 3
    for fact in ("[消息:tax]", "TAX123", "测试公司", "860元", "待补充付款凭证"):
        assert fact in texts[0]
    assert "伪造" not in str(texts) and "not-for-model" not in str(texts)
    model.complete_chat.assert_awaited_once()
    assert len(model.complete_chat.await_args.args[0][-1]["content"]) < 640


async def test_vision_missing_url_partial_batch_and_failure_never_poison_cache() -> None:
    model = AsyncMock(is_chat_configured=False, is_vision_configured=True)
    model.analyze_media.side_effect = [
        '[{"summary":"不应复制给第二张"}]', TimeoutError(),
        '[{"summary":"第一张"},{"summary":"第二张"}]', '{"summary":"录屏"}',
    ]
    attachments = [
        {"id": "bad"}, {"id": "a", "url": "a"}, {"id": "v", "name": "screen.mp4", "url": "v"},
        {"id": "b", "url": "b"},
    ]
    compactor = ContextCompactor(AppConfig(), model)
    first = await compactor.prepare_turn_context(user_question="", current_attachments=attachments)
    assert "不应复制" not in str(first.history_messages)
    assert model.analyze_media.await_args_list[0].args[0] == ["a", "b"]
    for _ in range(2):
        ctx = await compactor.prepare_turn_context(user_question="", current_attachments=attachments)
        assert [m.summary for m in ctx.media_summaries[1:]] == ["第一张", "录屏", "第二张"]
    assert model.analyze_media.await_count == 4


async def test_react_replay_trusts_gateway_ids_and_does_not_duplicate_a_write() -> None:
    cfg = AppConfig()
    go = AsyncMock()
    go.CreateWorkOrder.return_value = business_tool_pb2.WorkOrderToolResponse(ok=True, status="CREATED")
    model = AsyncMock()
    bogus = ToolCallSpec("invalid", "create_work_order", "not a JSON object")
    call = ToolCallSpec(
        "stable", "create_work_order",
        '{"scene_code":"bug.general","customer_id":"spoof","operation_id":"spoof","payload":{"ticket_title":"故障"}}',
    )
    model.stream_turn.side_effect = [
        ChatTurnOutcome(True, tool_calls=[bogus, call, call]),
        ChatTurnOutcome(True, text="已提交。"),
    ] * 2
    agent = AgentOrchestrator(cfg, model, IntentClassifier(cfg), ContextCompactor(cfg), AsyncMock(), GoToolsClient(stub=go))
    request = ai_engine_pb2.AgentReplyRequest(
        user_question="提个Bug工单", generation_id="gen", conversation_id="conversation",
        customer_id="customer", session_id="session", user_message_id="msg",
    )
    for _ in range(2):
        events: list[ai_engine_pb2.AgentReplyEvent] = []
        await agent.run_stream(request, events.append)
        traces = json.loads(events[-1].final.trace.agent_trace_json)
        assert [t["status"] for t in traces if t["node"] == "react_act"] == ["INVALID_PARAM", "CREATED"]
    assert go.CreateWorkOrder.await_count == 2
    for invocation in go.CreateWorkOrder.await_args_list:
        ctx = invocation.args[0].ctx
        assert (ctx.agent_task_id, ctx.operation_id, ctx.step_no) == ("gen", "gen:1:stable", 1)
        assert (ctx.customer_id, ctx.source_message_id, ctx.session_id) == ("customer", "msg", "session")


async def test_rag_only_blocks_unadvertised_business_tools_at_dispatch() -> None:
    cfg = AppConfig(agent_max_steps=1)
    model, go, classifier = AsyncMock(), AsyncMock(), AsyncMock()
    model.stream_turn.return_value = ChatTurnOutcome(True, tool_calls=[
        ToolCallSpec("write", "create_work_order", '{"scene_code":"bug.general"}'),
        ToolCallSpec("handoff", "suggest_human_handoff", '{"reason":"请求人工"}'),
    ])
    agent = AgentOrchestrator(cfg, model, classifier, ContextCompactor(cfg), AsyncMock(), go)
    events: list[ai_engine_pb2.AgentReplyEvent] = []
    await agent.run_stream(ai_engine_pb2.AgentReplyRequest(user_question="转人工", channel_mode="RAG_ONLY"), events.append)
    classifier.classify.assert_not_awaited()
    go.create_work_order.assert_not_awaited()
    go.request_human_handoff.assert_not_awaited()
    assert [t["function"]["name"] for t in model.stream_turn.await_args_list[0].kwargs["tools"]] == ["search_knowledge"]
    assert events[-1].final.ai_reply_status == "NO_EVIDENCE"
    traces = json.loads(events[-1].final.trace.agent_trace_json)
    assert [t["status"] for t in traces if t["node"] == "react_act"] == ["FORBIDDEN", "FORBIDDEN"]


@pytest.mark.parametrize("outage", [False, True])
async def test_empty_search_and_timeout_cannot_reuse_unsupported_draft(outage: bool) -> None:
    cfg = AppConfig(llm_thinking_enabled=False)
    model, retriever = AsyncMock(), AsyncMock()
    if outage:
        retriever.search.side_effect = TimeoutError()
    else:
        retriever.search.return_value = RetrievalOutcome(hits=[])
    model.stream_turn.side_effect = [
        ChatTurnOutcome(True, tool_calls=[ToolCallSpec("s", "search_knowledge", '{"query":"导出限制"}')]),
        ChatTurnOutcome(True, text="没有证据的说明"),
    ]
    agent = AgentOrchestrator(cfg, model, IntentClassifier(cfg), ContextCompactor(cfg), retriever, AsyncMock())
    events: list[ai_engine_pb2.AgentReplyEvent] = []
    await agent.run_stream(ai_engine_pb2.AgentReplyRequest(user_question="导出限制"), events.append)
    assert "没有证据的说明" not in str(events)
    if outage:
        assert len(events) == 1 and events[0].fallback.error_code == "RETRIEVAL_ERROR"
    else:
        assert events[-1].final.ai_reply_status == "NO_EVIDENCE"


async def test_parallel_search_results_numbered_by_plan_not_completion_time() -> None:
    cfg = AppConfig(agent_max_steps=1)
    model, retriever = AsyncMock(), AsyncMock()
    second_finished = asyncio.Event()

    async def search(query: str, **kwargs: Any) -> RetrievalOutcome:
        if query == "A":
            await second_finished.wait()
        else:
            second_finished.set()
        return RetrievalOutcome(
            hits=[RetrievedHit(f"doc:{query}", query, "", "", "依据", 0.9)], rewritten_queries=[query],
            faq_bridged=query == "B", rerank_ms=11,
        )

    retriever.search.side_effect = search
    model.stream_turn.side_effect = [
        ChatTurnOutcome(True, tool_calls=[
            ToolCallSpec("first", "search_knowledge", '{"query":"A"}'),
            ToolCallSpec("second", "search_knowledge", '{"query":"B"}'),
        ]),
        ChatTurnOutcome(True, text="答复[资料2]和[资料1]，还有[资料1]"),
    ]
    agent = AgentOrchestrator(cfg, model, IntentClassifier(cfg), ContextCompactor(cfg), retriever, AsyncMock())
    events: list[ai_engine_pb2.AgentReplyEvent] = []
    await asyncio.wait_for(agent.run_stream(ai_engine_pb2.AgentReplyRequest(user_question="A和B"), events.append), 2)
    result = events[-1].final
    assert result.content == "答复和，还有"
    assert [hit.doc_id for hit in result.sources] == ["doc:A", "doc:B"]
    assert list(result.trace.rewritten_queries) == ["A", "B"]
    assert result.trace.rerank_ms == 22 and result.trace.channel == "RAG_FAQ_BRIDGE"
    assert "[资料1] 标题：A" in model.stream_turn.await_args.args[0][1]["content"]


@pytest.mark.parametrize("stage", ["vision", "search", "delta"])
async def test_cancellation_reaches_inflight_work_without_terminal_event(stage: str) -> None:
    cfg = AppConfig()
    model = AsyncMock(is_vision_configured=True, is_chat_configured=False)
    retriever = AsyncMock()
    entered = asyncio.Event()
    started: list[str] = []
    stopped: list[str] = []
    events: list[ai_engine_pb2.AgentReplyEvent] = []

    async def block(key: str) -> None:
        started.append(key)
        if len(started) == (2 if stage == "search" else 1):
            entered.set()
        try:
            await asyncio.Event().wait()
        finally:
            stopped.append(key)

    async def search(query: str, **kwargs: Any) -> None:
        await block(query)

    async def vision(*args: Any, **kwargs: Any) -> None:
        await block("vision")

    async def emit(event: ai_engine_pb2.AgentReplyEvent) -> None:
        events.append(event)
        if stage == "delta":
            await block("delta")

    async def stream(*args: Any, **kwargs: Any) -> ChatTurnOutcome:
        if stage == "delta":
            await kwargs["on_piece"](ChatStreamPiece(cumulative_reasoning="思考", cumulative_text="答复[资料"))
        return ChatTurnOutcome(True, tool_calls=[
            ToolCallSpec("a", "search_knowledge", '{"query":"a"}'),
            ToolCallSpec("b", "search_knowledge", '{"query":"b"}'),
        ])

    retriever.search.side_effect = search
    model.analyze_media.side_effect = vision
    model.stream_turn.side_effect = stream
    agent = AgentOrchestrator(cfg, model, IntentClassifier(cfg), ContextCompactor(cfg, model), retriever, AsyncMock())
    request = ai_engine_pb2.AgentReplyRequest(user_question="你好" if stage == "delta" else "飞书文档")
    if stage == "vision":
        request.current_attachments.add(attachment_id="pic", mime="image/png", signed_url="https://example.invalid/p")
    task = asyncio.create_task(agent.run_stream(request, emit))
    await asyncio.wait_for(entered.wait(), 2)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(task, 2)
    assert sorted(started) == sorted(stopped)
    if stage == "delta":
        assert len(events) == 1 and events[0].delta.cumulative_text == "答复"
        assert events[0].delta.cumulative_reasoning == "思考"
    else:
        assert events == []


async def test_sticky_video_enters_bug_payload_and_uses_active_prompt() -> None:
    cfg = AppConfig()
    model, stub = AsyncMock(is_vision_configured=False), AsyncMock()
    model.stream_turn.side_effect = [
        ChatTurnOutcome(True, tool_calls=[ToolCallSpec(
            "report", "create_work_order",
            '{"scene_code":"bug.general","attachment_ids":["video"],"payload":{"problem_description":"闪退"}}',
        )]),
        ChatTurnOutcome(True, text="已提交。"),
    ]
    stub.CreateWorkOrder.return_value = business_tool_pb2.WorkOrderToolResponse(ok=True, status="CREATED")
    agent = AgentOrchestrator(
        cfg, model, IntentClassifier(cfg), ContextCompactor(cfg, model), AsyncMock(), GoToolsClient(stub=stub),
    )
    req = ai_engine_pb2.AgentReplyRequest(
        agent_task_id="task", customer_id="c", user_question="",
        history=[ai_engine_pb2.HistoryMessage(sender_type="CUSTOMER", content="我要报个 Bug，日历闪退")],
        current_attachments=[ai_engine_pb2.AttachmentMeta(attachment_id="video", mime="video/mp4")],
        system_prompts={"WORK_ORDER_BUG_SYSTEM": "通过 cs_work_order_create 反馈异常"},
    )
    events: list[ai_engine_pb2.AgentReplyEvent] = []
    await agent.run_stream(req, events.append)
    assert events[-1].final.trace.intent == "WORK_ORDER"
    assert "通过 create_work_order 反馈异常" in model.stream_turn.await_args_list[0].args[0][0]["content"]
    stub.CreateWorkOrder.assert_awaited_once()
    command = stub.CreateWorkOrder.await_args.args[0]
    assert command.ctx.operation_id == "task:1:report"
    assert json.loads(command.payload_json)["original_video_list"] == ["video"]
    assert not command.attachment_ids


async def test_stream_throttle_hides_split_citation_links_and_emits_tail_once() -> None:
    from app.agent import StreamDeltaFlusher

    now = 0.0
    sink = AsyncMock()
    flusher = StreamDeltaFlusher(sink, clock=lambda: now)
    await flusher.on_piece(ChatStreamPiece(cumulative_reasoning="核对中"))
    await flusher.on_piece(ChatStreamPiece(cumulative_reasoning="核对中", cumulative_text="结论[资料1 "))
    assert sink.await_count == 1
    now = 0.21
    await flusher.on_piece(ChatStreamPiece(cumulative_reasoning="已核对", cumulative_text="结论[资料1](https://exam"))
    final = "结论[资料1](https://example.invalid/a)。"
    await flusher.flush_tail(final, "已核对")
    await flusher.flush_tail(final, "已核对")
    deltas = [entry.args[0] for entry in sink.await_args_list]
    assert [(d.chunk_seq, d.cumulative_text) for d in deltas] == [(1, ""), (2, "结论"), (3, "结论。")]
    assert [d.cumulative_reasoning for d in deltas] == ["核对中", "已核对", "已核对"]


async def test_concurrent_invocations_of_one_graph_isolate_evidence_and_deltas() -> None:
    cfg = AppConfig(agent_max_steps=1)
    model, retriever = AsyncMock(), AsyncMock()
    barrier = asyncio.Barrier(2)

    async def search(query: str, **kwargs: Any) -> RetrievalOutcome:
        await barrier.wait()
        return RetrievalOutcome(hits=[RetrievedHit(query, query, "", "", query, 0.8)])

    async def stream(messages: list[dict[str, Any]], **kwargs: Any) -> ChatTurnOutcome:
        if kwargs["tools"]:
            query = messages[-1]["content"]
            call = ToolCallSpec("same", "search_knowledge", json.dumps({"query": query}))
            return ChatTurnOutcome(True, tool_calls=[call])
        answer = messages[1]["content"].splitlines()[-1] + "[资料1]"
        await kwargs["on_piece"](ChatStreamPiece(cumulative_text=answer))
        return ChatTurnOutcome(True, text=answer)

    retriever.search.side_effect = search
    model.stream_turn.side_effect = stream
    agent = AgentOrchestrator(cfg, model, IntentClassifier(cfg), ContextCompactor(cfg), retriever, AsyncMock())

    async def run(key: str) -> None:
        events: list[ai_engine_pb2.AgentReplyEvent] = []
        await agent.run_stream(ai_engine_pb2.AgentReplyRequest(user_question=key, session_id=key), events.append)
        assert [e.WhichOneof("payload") for e in events] == ["delta", "final"]
        assert events[0].delta.chunk_seq == 1 and events[0].delta.cumulative_text == key
        assert events[-1].final.content == key
        assert list(events[-1].final.trace.used_source_ids) == [key]

    await asyncio.wait_for(asyncio.gather(run("甲文档"), run("乙文档")), 2)


@pytest.mark.parametrize("confirmed", [False, True])
async def test_invoice_confirmation_precedes_go_write(confirmed: bool) -> None:
    cfg = AppConfig()
    model, go = AsyncMock(), AsyncMock()
    go.CreateWorkOrder.return_value = business_tool_pb2.WorkOrderToolResponse(ok=True, status="CREATED")
    model.stream_turn.side_effect = [
        ChatTurnOutcome(True, tool_calls=[ToolCallSpec(
            "invoice", "create_work_order",
            json.dumps({"scene_code": "invoice.vat_special", "confirmed": confirmed}),
        )]),
        ChatTurnOutcome(True, text="已提交。" if confirmed else "请确认。"),
    ]
    agent = AgentOrchestrator(cfg, model, IntentClassifier(cfg), ContextCompactor(cfg), AsyncMock(), GoToolsClient(stub=go))
    events: list[ai_engine_pb2.AgentReplyEvent] = []
    await agent.run_stream(ai_engine_pb2.AgentReplyRequest(agent_task_id="i", user_question="申请增值税专用发票"), events.append)
    traces = json.loads(events[-1].final.trace.agent_trace_json)
    if confirmed:
        go.CreateWorkOrder.assert_awaited_once()
        assert go.CreateWorkOrder.await_args.args[0].ctx.operation_id == "i:1:invoice"
    else:
        go.CreateWorkOrder.assert_not_awaited()
        assert any(t["status"] == "NEEDS_CONFIRMATION" for t in traces)
