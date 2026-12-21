"""Public Agent API and the topology of the native LangGraph conversation graph."""
from __future__ import annotations

import inspect
import logging
import time
from collections.abc import Awaitable, Callable
from typing import Any

import httpx
from langgraph.errors import GraphRecursionError
from langgraph.graph import END, START, StateGraph
from langgraph.graph.state import CompiledStateGraph
from openai import OpenAIError

from app import proto_gen as _proto_gen  # noqa: F401
from app.agent.context_compactor import (
    AttachmentInput, CompactedTurnContext, ContextCompactor, MediaSummaryItem, fold_stale_observations,
)
from app.agent.intent import IntentClassifier, IntentType, infer_sticky_work_order_sub_intent
from app.agent.nodes import (
    PLANNING_EARLY_STOP_AFTER_TOOL, PLANNING_EARLY_STOP_INITIAL, PLANNING_MAX_TOKENS,
    AgentNodes, fallback, handoff,
)
from app.agent.prompts import MEDIA_HANDLING_SUFFIX, PLANNING_ONLY_SUFFIX, resolve_prompt
from app.agent.state import (
    FALLBACK_MESSAGE, HANDOFF_INTENT_MESSAGE, NODE_DIRECT_REPLY, NODE_FALLBACK_HANDOFF,
    NODE_FINAL_ANSWER, NODE_HANDOFF_CARD, NODE_INTENT_ROUTER, NODE_REACT_ACT,
    NODE_REACT_REASON, NODE_SYNTHESIZE, NO_EVIDENCE_MESSAGE, AgentGraphState, TurnRuntime,
)
from app.agent.streaming import (
    FLUSH_CHARS_THRESHOLD, FLUSH_INTERVAL_SECONDS, StreamDeltaFlusher,
    extract_used_sources, strip_citations, terminal_event,
)
from app.agent.tool_schemas import FIXED_TOOL_SCHEMAS, RAG_ONLY_TOOL_SCHEMAS
from app.agent.tools import ToolExecutor
from app.clients.go_tools import GoToolsClient, build_tool_operation_context
from app.clients.llm import ChatStreamPiece, LLMClient, ToolCallSpec
from app.config import AppConfig
from app.rag.retriever import KnowledgeRetriever, RetrievedHit, serialize_retrieved_contexts
from omnidesk.ai.v1 import ai_engine_pb2

logger = logging.getLogger("omnidesk.agent.graph")

__all__ = [
    "AgentOrchestrator", "AgentGraphState", "StreamDeltaFlusher", "strip_citations", "extract_used_sources",
    "FIXED_TOOL_SCHEMAS", "RAG_ONLY_TOOL_SCHEMAS", "FLUSH_INTERVAL_SECONDS", "FLUSH_CHARS_THRESHOLD",
    "PLANNING_MAX_TOKENS", "PLANNING_EARLY_STOP_INITIAL", "PLANNING_EARLY_STOP_AFTER_TOOL",
    "FALLBACK_MESSAGE", "HANDOFF_INTENT_MESSAGE", "NO_EVIDENCE_MESSAGE",
    "NODE_INTENT_ROUTER", "NODE_DIRECT_REPLY", "NODE_HANDOFF_CARD", "NODE_REACT_REASON", "NODE_REACT_ACT",
    "NODE_SYNTHESIZE", "NODE_FINAL_ANSWER", "NODE_FALLBACK_HANDOFF",
    "AttachmentInput", "ContextCompactor", "MediaSummaryItem", "fold_stale_observations",
    "IntentClassifier", "IntentType", "infer_sticky_work_order_sub_intent",
    "MEDIA_HANDLING_SUFFIX", "PLANNING_ONLY_SUFFIX", "resolve_prompt",
    "GoToolsClient", "build_tool_operation_context", "ChatStreamPiece", "LLMClient", "ToolCallSpec",
    "AppConfig", "KnowledgeRetriever", "RetrievedHit", "serialize_retrieved_contexts",
]


def _next(state: AgentGraphState) -> str:
    return state["next_node"]


def _compile_graph(nodes: AgentNodes) -> CompiledStateGraph[AgentGraphState, TurnRuntime, AgentGraphState, AgentGraphState]:
    builder = StateGraph(AgentGraphState, context_schema=TurnRuntime)
    builder.add_node(NODE_INTENT_ROUTER, nodes.route)
    builder.add_node(NODE_DIRECT_REPLY, nodes.direct)
    builder.add_node(NODE_REACT_REASON, nodes.reason)
    builder.add_node(NODE_REACT_ACT, nodes.act)
    builder.add_node(NODE_SYNTHESIZE, nodes.synthesize)
    builder.add_node(NODE_FINAL_ANSWER, nodes.answer)
    builder.add_node(NODE_HANDOFF_CARD, handoff)
    builder.add_node(NODE_FALLBACK_HANDOFF, fallback)

    builder.add_edge(START, NODE_INTENT_ROUTER)
    builder.add_conditional_edges(NODE_INTENT_ROUTER, _next, [NODE_DIRECT_REPLY, NODE_HANDOFF_CARD, NODE_REACT_REASON])
    builder.add_conditional_edges(NODE_REACT_REASON, _next, [NODE_REACT_ACT, NODE_FINAL_ANSWER, NODE_FALLBACK_HANDOFF])
    builder.add_conditional_edges(NODE_REACT_ACT, _next, [NODE_HANDOFF_CARD, NODE_SYNTHESIZE, NODE_REACT_REASON])
    builder.add_edge(NODE_SYNTHESIZE, NODE_FINAL_ANSWER)
    for node in (NODE_DIRECT_REPLY, NODE_FINAL_ANSWER):
        builder.add_conditional_edges(node, _next, [NODE_FALLBACK_HANDOFF, END])
    builder.add_edge(NODE_HANDOFF_CARD, END)
    builder.add_edge(NODE_FALLBACK_HANDOFF, END)
    return builder.compile()


class AgentOrchestrator:
    """Share a compiled graph across requests. Each invocation owns its runtime and output sink."""

    def __init__(
        self,
        config: AppConfig,
        llm_client: LLMClient,
        intent_classifier: IntentClassifier,
        context_compactor: ContextCompactor,
        retriever: KnowledgeRetriever,
        go_tools: GoToolsClient,
    ) -> None:
        self.config = config
        self.llm_client = llm_client
        self.intent_classifier = intent_classifier
        self.context_compactor = context_compactor
        self.retriever = retriever
        self.go_tools = go_tools
        tools = ToolExecutor(config, llm_client, retriever, go_tools)
        self._graph = _compile_graph(AgentNodes(config, llm_client, intent_classifier, tools))

    async def run_stream(
        self,
        request: ai_engine_pb2.AgentReplyRequest,
        emit_event: Callable[[ai_engine_pb2.AgentReplyEvent], Awaitable[None] | Any],
    ) -> None:
        """Await the sink for backpressure. Cancellation unwinds without a tail or terminal event."""
        async def dispatch(event: ai_engine_pb2.AgentReplyEvent) -> None:
            result = emit_event(event)
            if inspect.isawaitable(result):
                await result

        async def emit_delta(delta: ai_engine_pb2.StreamDelta) -> None:
            delta.cumulative_text = delta.cumulative_text[:self.config.agent_message_max_length]
            await dispatch(ai_engine_pb2.AgentReplyEvent(delta=delta))

        turn = TurnRuntime(
            request, StreamDeltaFlusher(emit_delta), CompactedTurnContext(), dict(request.system_prompts), time.monotonic(),
        )
        initial = AgentGraphState(intent=IntentType.DOMAIN_KNOWLEDGE.value, step=0, step_traces=[])
        try:
            turn.context = await self.context_compactor.prepare_turn_context(
                user_question=request.user_question, user_message_id=request.user_message_id,
                history=list(request.history), current_attachments=list(request.current_attachments),
                system_prompts=turn.prompts,
            )
            state = await self._graph.ainvoke(
                initial, context=turn, config={"recursion_limit": max(28, 2 * self.config.agent_max_steps + 8)},
            )
        except (OSError, RuntimeError, GraphRecursionError, OpenAIError, httpx.HTTPError) as exc:
            logger.warning("Agent turn failed", extra={"error_type": type(exc).__name__})
            initial["error_code"] = "GRAPH_ERROR"
            state = await fallback(initial)
        await dispatch(terminal_event(state, turn, self.config.agent_message_max_length))
