"""Async gRPC client for Go BusinessToolService (work orders & human handoff)."""
from __future__ import annotations

import asyncio
import logging
from typing import Any

import grpc

from app import proto_gen as _proto_gen  # noqa: F401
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
    eff_task_id = (agent_task_id or generation_id or "task").strip()
    eff_call_id = (tool_call_id or "call_1").strip()
    operation_id = f"{eff_task_id}:{step_no}:{eff_call_id}"
    return business_tool_pb2.ToolOperationContext(
        operation_id=operation_id,
        agent_task_id=eff_task_id,
        conversation_id=conversation_id or "",
        session_id=session_id or "",
        customer_id=customer_id or "",
        generation_id=generation_id or "",
        source_message_id=source_message_id or "",
        step_no=int(step_no),
        tool_name=tool_name or "",
    )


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
        self._external_channel = channel is not None or stub is not None
        self._channel = channel
        self._stub = stub

    def _ensure_stub(self) -> Any:
        if self._stub is not None:
            return self._stub
        if self._channel is None:
            self._channel = grpc.aio.insecure_channel(self.target_addr)
        self._stub = business_tool_pb2_grpc.BusinessToolServiceStub(self._channel)
        return self._stub

    async def close(self) -> None:
        if self._channel is not None and not self._external_channel:
            await self._channel.close()
            self._channel = None
            self._stub = None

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
        req = business_tool_pb2.CreateWorkOrderToolRequest(
            ctx=ctx,
            scene_code=scene_code or "",
            title_summary=title_summary or "",
            module_name=module_name or "",
            payload_json=payload_json or "{}",
            attachment_ids=list(attachment_ids or []),
            confirmed=bool(confirmed),
        )
        eff_timeout = timeout or self.default_timeout
        try:
            stub = self._ensure_stub()
            return await stub.CreateWorkOrder(req, timeout=eff_timeout)
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.warning(
                "Go CreateWorkOrder RPC failed operationId=%s sceneCode=%s errorType=%s",
                ctx.operation_id,
                scene_code,
                type(exc).__name__,
            )
            return business_tool_pb2.WorkOrderToolResponse(
                ok=False,
                status="UNKNOWN_RESULT",
                error_code="UNKNOWN_RESULT",
                observation=(
                    '{"general_response":{"result":"failed","error_code":"UNKNOWN_RESULT",'
                    '"message":"工单服务暂时响应异常，提交结果未确认，请先调用 query_work_orders 核实，严禁声称已创建或更新成功。"}}'
                ),
            )

    async def cancel_work_order(
        self,
        *,
        ctx: business_tool_pb2.ToolOperationContext,
        work_order_id: int = 0,
        ticket_no: str = "",
        reason: str = "user_cancelled",
        timeout: float | None = None,
    ) -> business_tool_pb2.WorkOrderToolResponse:
        req = business_tool_pb2.CancelWorkOrderToolRequest(
            ctx=ctx,
            work_order_id=int(work_order_id or 0),
            ticket_no=ticket_no or "",
            reason=reason or "user_cancelled",
        )
        eff_timeout = timeout or self.default_timeout
        try:
            stub = self._ensure_stub()
            return await stub.CancelWorkOrder(req, timeout=eff_timeout)
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.warning(
                "Go CancelWorkOrder RPC failed operationId=%s workOrderId=%d errorType=%s",
                ctx.operation_id,
                work_order_id,
                type(exc).__name__,
            )
            return business_tool_pb2.WorkOrderToolResponse(
                ok=False,
                status="UNKNOWN_RESULT",
                error_code="UNKNOWN_RESULT",
                observation=(
                    '{"general_response":{"result":"failed","error_code":"UNKNOWN_RESULT",'
                    '"message":"取消工单服务响应异常，状态未确认，严禁声称已取消，请先核实工单进度或建议人工协助。"}}'
                ),
            )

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
            work_order_id=int(work_order_id or 0),
            ticket_no=ticket_no or "",
            limit=max(1, min(20, int(limit or 5))),
        )
        eff_timeout = timeout or self.default_timeout
        try:
            stub = self._ensure_stub()
            return await stub.QueryWorkOrders(req, timeout=eff_timeout)
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.warning(
                "Go QueryWorkOrders RPC failed sceneCode=%s errorType=%s",
                scene_code,
                type(exc).__name__,
            )
            return business_tool_pb2.QueryWorkOrdersToolResponse(
                ok=False,
                observation=(
                    '{"general_response":{"result":"failed","error_code":"QUERY_ERROR",'
                    '"message":"工单系统暂时查询失败，请勿声称用户没有工单，请告知客户稍后重试或提供人工协助。"}}'
                ),
            )

    async def request_human_handoff(
        self,
        *,
        ctx: business_tool_pb2.ToolOperationContext,
        reason: str = "",
        timeout: float | None = None,
    ) -> business_tool_pb2.HumanHandoffToolResponse:
        req = business_tool_pb2.HumanHandoffToolRequest(
            ctx=ctx,
            reason=reason or "",
        )
        eff_timeout = timeout or self.default_timeout
        try:
            stub = self._ensure_stub()
            return await stub.RequestHumanHandoff(req, timeout=eff_timeout)
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.warning(
                "Go RequestHumanHandoff RPC failed (falling back to handoff card) operationId=%s errorType=%s",
                ctx.operation_id,
                type(exc).__name__,
            )
            return business_tool_pb2.HumanHandoffToolResponse(
                ok=False,
                mode="CARD_SUGGEST",
                observation="已生成转人工确认卡片供客户点击转接。",
            )
