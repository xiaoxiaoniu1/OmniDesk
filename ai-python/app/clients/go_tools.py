"""Async gRPC client for Go BusinessToolService (work orders & human handoff)."""
from __future__ import annotations

import json
import logging
from typing import Any

import grpc

from app import proto_gen as _proto_gen  # noqa: F401
from app.clients import _LazyResource
from omnidesk.tool.v1 import business_tool_pb2, business_tool_pb2_grpc

logger = logging.getLogger("omnidesk.clients.go_tools")


def build_tool_operation_context(
    *,
    agent_task_id: str,
    step_no: int,
    tool_call_id: str,
    tool_name: str,
    conversation_id: str = "",
    session_id: str = "",
    customer_id: str = "",
    generation_id: str = "",
    source_message_id: str = "",
) -> business_tool_pb2.ToolOperationContext:
    """Build idempotent WAL operation context (`operation_id = f'{agent_task_id}:{step_no}:{tool_call_id}'`)."""
    eff_task_id = agent_task_id.strip() or generation_id.strip() or "task"
    eff_call_id = tool_call_id.strip() or "call_1"
    operation_id = f"{eff_task_id}:{step_no}:{eff_call_id}"
    return business_tool_pb2.ToolOperationContext(
        operation_id=operation_id,
        agent_task_id=eff_task_id,
        conversation_id=conversation_id or "",
        session_id=session_id or "",
        customer_id=customer_id or "",
        generation_id=generation_id or "",
        source_message_id=source_message_id or "",
        step_no=step_no,
        tool_name=tool_name or "",
    )


_RPC_ERRORS = (grpc.RpcError, OSError)


def _failure(code: str, message: str) -> str:
    return json.dumps(
        {"general_response": {"result": "failed", "error_code": code, "message": message}},
        ensure_ascii=False,
    )


def _unknown_result(message: str) -> business_tool_pb2.WorkOrderToolResponse:
    return business_tool_pb2.WorkOrderToolResponse(
        ok=False, status="UNKNOWN_RESULT", error_code="UNKNOWN_RESULT",
        observation=_failure("UNKNOWN_RESULT", message),
    )


def _check_operation(ctx: business_tool_pb2.ToolOperationContext) -> None:
    if not ctx.operation_id.strip():
        raise ValueError("Missing operation_id for business write")


class GoToolsClient:
    """Async gRPC client wrapping Go `BusinessToolService` with timeout & failure safety."""

    def __init__(
        self,
        target_addr: str = "127.0.0.1:50052",
        *,
        channel: grpc.aio.Channel | None = None,
        stub: Any = None,
        default_timeout: float = 8.0,
    ) -> None:
        self.target_addr = target_addr
        self.default_timeout = default_timeout
        self._owned_channel: grpc.aio.Channel | None = None

        def connect() -> business_tool_pb2_grpc.BusinessToolServiceStub:
            if stub is not None:
                return stub
            if channel is not None:
                return business_tool_pb2_grpc.BusinessToolServiceStub(channel)
            self._owned_channel = grpc.aio.insecure_channel(self.target_addr)
            return business_tool_pb2_grpc.BusinessToolServiceStub(self._owned_channel)

        async def disconnect(_: business_tool_pb2_grpc.BusinessToolServiceStub) -> None:
            if self._owned_channel is not None:
                await self._owned_channel.close()
                self._owned_channel = None

        self._stub = _LazyResource(connect, disconnect)

    async def close(self) -> None:
        await self._stub.close()

    async def create_work_order(
        self,
        *,
        ctx: business_tool_pb2.ToolOperationContext,
        scene_code: str,
        title_summary: str = "",
        module_name: str = "",
        payload_json: str = "{}",
        attachment_ids: list[str] | None = None,
        confirmed: bool = True,
        timeout: float | None = None,
    ) -> business_tool_pb2.WorkOrderToolResponse:
        _check_operation(ctx)
        req = business_tool_pb2.CreateWorkOrderToolRequest(
            ctx=ctx,
            scene_code=scene_code or "",
            title_summary=title_summary or "",
            module_name=module_name or "",
            payload_json=payload_json or "{}",
            attachment_ids=attachment_ids or [],
            confirmed=confirmed,
        )
        stub = await self._stub.get()
        try:
            return await stub.CreateWorkOrder(req, timeout=timeout or self.default_timeout)
        except _RPC_ERRORS as exc:
            logger.warning("Go CreateWorkOrder failed", extra={"error_type": type(exc).__name__})
            return _unknown_result("工单服务暂时响应异常，提交结果未确认，请先调用 query_work_orders 核实，严禁声称已创建或更新成功。")

    async def cancel_work_order(
        self,
        *,
        ctx: business_tool_pb2.ToolOperationContext,
        work_order_id: int = 0,
        ticket_no: str = "",
        reason: str = "user_cancelled",
        timeout: float | None = None,
    ) -> business_tool_pb2.WorkOrderToolResponse:
        _check_operation(ctx)
        req = business_tool_pb2.CancelWorkOrderToolRequest(
            ctx=ctx,
            work_order_id=work_order_id,
            ticket_no=ticket_no or "",
            reason=reason or "user_cancelled",
        )
        stub = await self._stub.get()
        try:
            return await stub.CancelWorkOrder(req, timeout=timeout or self.default_timeout)
        except _RPC_ERRORS as exc:
            logger.warning("Go CancelWorkOrder failed", extra={"error_type": type(exc).__name__})
            return _unknown_result("取消工单服务响应异常，状态未确认，严禁声称已取消，请先核实工单进度或建议人工协助。")

    async def query_work_orders(
        self,
        *,
        customer_id: str,
        domain: str = "",
        scene_code: str = "",
        status: str = "",
        work_order_id: int = 0,
        ticket_no: str = "",
        limit: int = 5,
        timeout: float | None = None,
    ) -> business_tool_pb2.QueryWorkOrdersToolResponse:
        req = business_tool_pb2.QueryWorkOrdersToolRequest(
            customer_id=customer_id or "",
            domain=domain or "",
            scene_code=scene_code or "",
            status=status or "",
            work_order_id=work_order_id,
            ticket_no=ticket_no or "",
            limit=max(1, min(20, limit or 5)),
        )
        stub = await self._stub.get()
        try:
            return await stub.QueryWorkOrders(req, timeout=timeout or self.default_timeout)
        except _RPC_ERRORS as exc:
            logger.warning("Go QueryWorkOrders failed", extra={"error_type": type(exc).__name__})
            return business_tool_pb2.QueryWorkOrdersToolResponse(
                ok=False,
                observation=_failure("QUERY_ERROR", "工单系统暂时查询失败，请勿声称用户没有工单，请告知客户稍后重试或提供人工协助。"),
            )

    async def request_human_handoff(
        self,
        *,
        ctx: business_tool_pb2.ToolOperationContext,
        reason: str = "",
        timeout: float | None = None,
    ) -> business_tool_pb2.HumanHandoffToolResponse:
        _check_operation(ctx)
        req = business_tool_pb2.HumanHandoffToolRequest(
            ctx=ctx,
            reason=reason or "",
        )
        stub = await self._stub.get()
        try:
            return await stub.RequestHumanHandoff(req, timeout=timeout or self.default_timeout)
        except _RPC_ERRORS as exc:
            logger.warning("Go RequestHumanHandoff failed", extra={"error_type": type(exc).__name__})
            return business_tool_pb2.HumanHandoffToolResponse(
                ok=False, mode="CARD_SUGGEST", observation="已生成转人工确认卡片供客户点击转接。",
            )
