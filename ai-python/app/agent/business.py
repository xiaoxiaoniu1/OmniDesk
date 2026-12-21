"""Business operations cross the Go gRPC boundary with trusted request identity."""
from __future__ import annotations

import json

from app import proto_gen as _proto_gen  # noqa: F401
from app.agent.state import Observation, PendingCall, TurnRuntime, handoff_card
from app.agent.tool_schemas import Cancel, Create, Query, Transfer
from app.clients.go_tools import GoToolsClient, build_tool_operation_context
from omnidesk.ai.v1 import ai_engine_pb2 as pb
from omnidesk.tool.v1 import business_tool_pb2 as tool_pb


def _card_item(item: tool_pb.WorkOrderSummaryItem) -> pb.WorkOrderCardItem:
    return pb.WorkOrderCardItem(
        work_order_id=item.work_order_id, ticket_no=item.ticket_no, domain=item.domain,
        scene_code=item.scene_code, scene_name=item.scene_name, title_summary=item.title_summary,
        status=item.status, progress=item.progress, updated_at=item.updated_at,
    )


def _write_result(response: tool_pb.WorkOrderToolResponse, strategy: str) -> Observation:
    text = response.observation or json.dumps({
        "ok": response.ok, "status": response.status, "error_code": response.error_code,
    }, ensure_ascii=False)
    status = response.status or ("OK" if response.ok else response.error_code or "FAILED")
    result = Observation(text, strategy, int(response.ok), status)
    if response.ok and response.HasField("work_order") and response.work_order.work_order_id > 0:
        title = "工单信息已更新" if status.upper() == "UPDATED" else "工单提交成功"
        result.card = pb.CardPayload(
            type="WORK_ORDER", title="工单已取消" if strategy == "CANCEL" else title,
            action_text="查询工单进度", work_orders=[_card_item(response.work_order)],
        )
    return result


async def _create(
    client: GoToolsClient, turn: TurnRuntime, ctx: tool_pb.ToolOperationContext, args: Create, timeout: float,
) -> Observation:
    allowed = turn.context.allowed_attachments
    if any(key not in allowed for key in args.attachment_ids):
        return Observation("只能使用当前会话的附件。", status="FORBIDDEN")
    confirmed = args.confirmed if "confirmed" in args.model_fields_set else args.scene_code == "bug.general"
    if not confirmed:
        return Observation("请先向客户核对工单字段并确认提交。", args.scene_code, status="NEEDS_CONFIRMATION")

    payload = dict(args.payload)
    ids = args.attachment_ids
    if args.scene_code == "bug.general":
        # Go uses attachment_ids as the original_image_list fallback. A video
        # must use the typed payload field even when the planner gave a flat list.
        videos = [key for key in ids if allowed[key].media_type == "VIDEO"]
        if videos:
            payload.setdefault("original_video_list", videos)
            ids = [key for key in ids if allowed[key].media_type == "IMAGE"]
    response = await client.create_work_order(
        ctx=ctx, scene_code=args.scene_code,
        title_summary=args.title_summary or str(payload.get("ticket_title") or args.scene_code),
        module_name=args.module_name or str(payload.get("module_name") or ""),
        payload_json=json.dumps(payload, ensure_ascii=False, allow_nan=False),
        attachment_ids=ids, confirmed=confirmed, timeout=timeout,
    )
    return _write_result(response, args.scene_code)


async def business_tool(
    client: GoToolsClient, turn: TurnRuntime, call: PendingCall, step: int,
    args: Create | Cancel | Query | Transfer, timeout: float,
) -> Observation:
    request = turn.request
    if isinstance(args, Query):
        # QueryWorkOrdersToolRequest is read-only and has no ToolOperationContext.
        scene = "" if args.scene_code.lower() == "all" else args.scene_code
        result = await client.query_work_orders(
            customer_id=request.customer_id, domain=args.domain, scene_code=scene,
            status=args.status, work_order_id=args.work_order_id, ticket_no=args.ticket_no,
            limit=args.limit, timeout=timeout,
        )
        text = result.observation or json.dumps({"ok": result.ok, "count": len(result.items)})
        observation = Observation(text, scene or "ALL", len(result.items), "OK" if result.ok else "QUERY_ERROR")
        if result.ok and result.items:
            observation.card = pb.CardPayload(
                type="WORK_ORDER", title="您的近期工单进度", action_text="刷新最新进度",
                work_orders=[_card_item(item) for item in result.items],
            )
        return observation

    ctx = build_tool_operation_context(
        agent_task_id=request.agent_task_id, step_no=step, tool_call_id=call["id"],
        tool_name="transfer_to_human" if isinstance(args, Transfer) else call["name"],
        conversation_id=request.conversation_id, session_id=request.session_id, customer_id=request.customer_id,
        generation_id=request.generation_id, source_message_id=request.user_message_id,
    )
    if isinstance(args, Cancel):
        response = await client.cancel_work_order(
            ctx=ctx, work_order_id=args.work_order_id, ticket_no=args.ticket_no,
            reason=args.reason or "user_cancelled", timeout=timeout,
        )
        return _write_result(response, "CANCEL")
    if isinstance(args, Create):
        return await _create(client, turn, ctx, args, timeout)

    reason = args.reason[:200] or "该问题建议由人工客服为您进一步核查与处理，您可以点击下方按钮进入人工排队。"
    handoff = await client.request_human_handoff(ctx=ctx, reason=reason, timeout=timeout)
    return Observation(
        handoff.observation or "已生成转人工确认卡片。", handoff.mode or "HANDOFF",
        int(handoff.ok), "HANDOFF" if handoff.ok else "CARD_SUGGEST", handoff_card(reason),
    )
