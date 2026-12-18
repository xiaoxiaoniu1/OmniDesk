"""Tests for 3-tier IntentClassifier, ContextCompactor, and native LangGraph AgentOrchestrator."""
from __future__ import annotations

import json
from typing import Any
from unittest.mock import AsyncMock

from app.agent.context_compactor import ContextCompactor, mask_secrets
from app.agent.graph import AgentOrchestrator, strip_citations
from app.agent.intent import IntentClassifier, IntentType
from app.clients.bge_models import BertIntentResult
from app.clients.go_tools import GoToolsClient
from app.clients.llm import ChatStreamPiece, ChatTurnOutcome, ToolCallSpec
from app.config import load_config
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
