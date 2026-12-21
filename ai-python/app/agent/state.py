"""Serializable LangGraph channels and request-local resources with distinct lifetimes."""
from __future__ import annotations

import time
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any, Literal, TypedDict

from app import proto_gen as _proto_gen  # noqa: F401
from app.agent.context_compactor import CompactedTurnContext
from omnidesk.ai.v1 import ai_engine_pb2 as pb

if TYPE_CHECKING:
    from app.agent.streaming import StreamDeltaFlusher
    from app.rag.retriever import RetrievalOutcome, RetrievedHit

NODE_INTENT_ROUTER = "intent_router"
NODE_DIRECT_REPLY = "direct_reply"
NODE_HANDOFF_CARD = "handoff_card"
NODE_REACT_REASON = "react_reason"
NODE_REACT_ACT = "react_act"
NODE_SYNTHESIZE = "synthesize"
NODE_FINAL_ANSWER = "final_answer"
NODE_FALLBACK_HANDOFF = "fallback_handoff"

FALLBACK_MESSAGE = "智能助手暂时无法完成本次回复，您可以点击下方按钮转接人工客服协助处理。"
HANDOFF_INTENT_MESSAGE = "好的，您可以点击下方按钮转接人工客服，由人工坐席为您跟进处理。"
NO_EVIDENCE_MESSAGE = "请补充具体的操作目标、产品模块或当前页面信息。"


@dataclass(slots=True)
class Observation:
    text: str
    strategy: str = ""
    hits: int = 0
    status: str = "OK"
    card: pb.CardPayload | None = None


class PendingCall(TypedDict):
    id: str
    name: str
    arguments: str
    type: str


class StepTrace(TypedDict):
    step: int
    node: str
    toolName: str
    strategy: str
    hitCount: int
    elapsedMs: int
    status: str


class AgentGraphState(TypedDict, total=False):
    """Nodes return partial updates. Clients and signed URLs never enter these channels."""

    intent: str
    sub_intent: str
    next_node: str
    step: int
    loop_messages: list[dict[str, Any]]
    pending_assistant_content: str
    pending_tool_calls: list[PendingCall]
    reason_draft: str
    forced_synthesize: bool
    is_fallback: bool
    final_raw_text: str
    final_reasoning: str
    reply_status: Literal["GENERATED", "NO_EVIDENCE", "HANDOFF", "FALLBACK"]
    error_code: str
    step_traces: list[StepTrace]


def trace(
    step: int, node: str, *, tool: str = "", strategy: str = "", hits: int = 0,
    elapsed_ms: int = 0, status: str = "OK",
) -> StepTrace:
    return StepTrace(
        step=step, node=node, toolName=tool, strategy=strategy, hitCount=hits, elapsedMs=elapsed_ms, status=status,
    )


def elapsed(started: float) -> int:
    return max(0, int((time.monotonic() - started) * 1000))


def handoff_card(description: str) -> pb.CardPayload:
    return pb.CardPayload(type="HANDOFF", title="转接人工客服", description=description, action_text="转接人工客服")


@dataclass(slots=True)
class Evidence:
    hits: list[RetrievedHit] = field(default_factory=list)
    numbers: dict[tuple[str, str], int] = field(default_factory=dict)
    queries: list[str] = field(default_factory=list)
    unavailable: bool = False
    faq_bridged: bool = False
    index_signature: str = ""
    strategy: str = ""
    rerank_status: str = "NOT_APPLICABLE"
    rerank_ms: int = 0

    def register(self, outcome: RetrievalOutcome, query: str) -> list[tuple[int, RetrievedHit]]:
        for rewritten in outcome.rewritten_queries or [query]:
            if rewritten and rewritten not in self.queries:
                self.queries.append(rewritten)
        self.strategy = self.strategy or outcome.effective_strategy
        self.rerank_status = outcome.rerank_status
        self.rerank_ms += outcome.rerank_ms
        self.index_signature = outcome.index_signature or self.index_signature
        self.faq_bridged |= outcome.faq_bridged
        self.unavailable |= outcome.unavailable
        numbered: list[tuple[int, RetrievedHit]] = []
        for hit in outcome.hits:
            key = (hit.doc_id, hit.snippet)
            if key not in self.numbers:
                self.hits.append(hit)
                self.numbers[key] = len(self.hits)
            number = self.numbers[key]
            numbered.append((number, self.hits[number - 1]))
        return numbered


@dataclass(slots=True)
class TurnRuntime:
    request: pb.AgentReplyRequest
    flusher: StreamDeltaFlusher
    context: CompactedTurnContext
    prompts: dict[str, str]
    started: float
    evidence: Evidence = field(default_factory=Evidence)
    inspections: list[str] = field(default_factory=list)
    work_orders: list[str] = field(default_factory=list)
    handoff: pb.CardPayload | None = None
    order_card: pb.CardPayload | None = None

    @property
    def rag_only(self) -> bool:
        return self.request.channel_mode.strip().upper() == "RAG_ONLY"
