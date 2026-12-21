"""Intent, planning, tool, convergence and response nodes of one compiled graph."""
from __future__ import annotations

import time
from dataclasses import dataclass
from typing import Any

from langgraph.graph import END
from langgraph.runtime import Runtime

from app.agent.context_compactor import fold_stale_observations
from app.agent.history import is_pure_media
from app.agent.intent import IntentClassifier, IntentDecision, IntentType, media_decision, work_order_prompt_intent
from app.agent.prompts import final_messages, system_message
from app.agent.state import (
    FALLBACK_MESSAGE, HANDOFF_INTENT_MESSAGE, NODE_DIRECT_REPLY, NODE_FALLBACK_HANDOFF,
    NODE_FINAL_ANSWER, NODE_HANDOFF_CARD, NODE_INTENT_ROUTER, NODE_REACT_ACT,
    NODE_REACT_REASON, NODE_SYNTHESIZE, NO_EVIDENCE_MESSAGE,
    AgentGraphState, PendingCall, TurnRuntime, elapsed, handoff_card, trace,
)
from app.agent.streaming import strip_citations
from app.agent.tool_schemas import FIXED_TOOL_SCHEMAS, RAG_ONLY_TOOL_SCHEMAS
from app.agent.tools import ToolExecutor
from app.clients.llm import LLMClient, ToolCallSpec
from app.config import AppConfig

PLANNING_MAX_TOKENS = 512
PLANNING_EARLY_STOP_INITIAL = 64
PLANNING_EARLY_STOP_AFTER_TOOL = 24


def _media_route(turn: TurnRuntime) -> IntentDecision | None:
    request = turn.request
    if not is_pure_media(request.user_question):
        return None
    # Go may include the trigger in history as well as in current_attachments.
    current = {att.attachment_id for att in request.current_attachments}
    if not current and request.history:
        last = request.history[-1]
        if last.sender_type == "CUSTOMER" and (not request.user_message_id or last.message_id == request.user_message_id):
            current.update(att.attachment_id for att in last.attachments)
    if not current and not request.user_question.strip():
        return None
    summaries = [item for item in turn.context.media_summaries if item.attachment_id in current]
    return media_decision(request.history, summaries)


def _pending(calls: list[ToolCallSpec], limit: int) -> list[PendingCall]:
    pending: list[PendingCall] = []
    seen: set[str] = set()
    for index, call in enumerate(calls[:max(1, limit)], 1):
        call_id = call.id.strip() or f"call_{index}"
        if call_id in seen:
            continue
        seen.add(call_id)
        pending.append(PendingCall(
            id=call_id, name=call.name.strip(), arguments=call.arguments or "{}", type=call.type or "function",
        ))
    return pending


def _assistant_message(state: AgentGraphState) -> dict[str, Any]:
    return {
        "role": "assistant",
        "content": state["pending_assistant_content"],
        "tool_calls": [
            {"id": call["id"], "type": call["type"],
             "function": {"name": call["name"], "arguments": call["arguments"]}}
            for call in state["pending_tool_calls"]
        ],
    }


@dataclass(slots=True)
class AgentNodes:
    config: AppConfig
    llm: LLMClient
    classifier: IntentClassifier
    tools: ToolExecutor

    async def route(self, state: AgentGraphState, runtime: Runtime[TurnRuntime]) -> AgentGraphState:
        turn = runtime.context
        start = time.monotonic()
        decision = IntentDecision(IntentType.DOMAIN_KNOWLEDGE, "RAG_ONLY") if turn.rag_only else _media_route(turn)
        if decision is None:
            decision = await self.classifier.classify(
                turn.request.user_question, previous_question=turn.context.previous_user_question,
                history=turn.request.history, system_prompts=turn.prompts,
            )
        match decision.intent:
            case IntentType.HANDOFF_HUMAN:
                target = NODE_HANDOFF_CARD
            case IntentType.CHITCHAT | IntentType.GENERAL:
                target = NODE_DIRECT_REPLY
            case _:
                target = NODE_REACT_REASON
        return AgentGraphState(
            intent=decision.intent.value, sub_intent=work_order_prompt_intent(decision, turn.request.user_question),
            next_node=target,
            step_traces=[trace(
                0, NODE_INTENT_ROUTER, tool=decision.source, strategy=decision.intent.value, elapsed_ms=elapsed(start),
            )],
        )

    def _thinking(self, state: AgentGraphState) -> bool:
        return self.config.llm_thinking_enabled and state["intent"] != IntentType.WORK_ORDER.value

    async def reason(self, state: AgentGraphState, runtime: Runtime[TurnRuntime]) -> AgentGraphState:
        turn = runtime.context
        step = state["step"] + 1
        planning = self._thinking(state)
        messages = fold_stale_observations(state.get("loop_messages", []))
        if not messages:
            system = system_message(
                turn.prompts, "AGENT_REACT_SYSTEM", planning=planning,
                media=bool(turn.context.media_summaries), sub_intent=state["sub_intent"],
            )
            messages = [system, *turn.context.history_messages]
        stop = PLANNING_EARLY_STOP_INITIAL if step == 1 else PLANNING_EARLY_STOP_AFTER_TOOL
        start = time.monotonic()
        outcome = await self.llm.stream_turn(
            messages, temperature=0.1, max_tokens=PLANNING_MAX_TOKENS if planning else None,
            tools=RAG_ONLY_TOOL_SCHEMAS if turn.rag_only else FIXED_TOOL_SCHEMAS,
            enable_thinking=False if self.config.llm_planning_disable_thinking else None,
            early_stop_plain_chars=stop if planning else 0, on_piece=None,
        )
        calls = _pending(outcome.tool_calls, self.config.agent_max_tool_calls_per_step) if outcome.ok else []
        update = AgentGraphState(loop_messages=messages)
        if not outcome.ok:
            status = outcome.error_code or "MODEL_ERROR"
            update.update(error_code=status, next_node=NODE_FALLBACK_HANDOFF)
        elif calls:
            status = "TOOL_CALLS"
            update.update(
                pending_tool_calls=calls, pending_assistant_content=outcome.text, next_node=NODE_REACT_ACT,
            )
        else:
            status = outcome.finish_reason or "STOP"
            update.update(reason_draft=outcome.text.strip(), next_node=NODE_FINAL_ANSWER)
        update["step_traces"] = [*state["step_traces"], trace(
            step, NODE_REACT_REASON, tool="TOOL_PLAN" if calls else "", hits=len(calls),
            elapsed_ms=elapsed(start), status=status,
        )]
        return update

    async def act(self, state: AgentGraphState, runtime: Runtime[TurnRuntime]) -> AgentGraphState:
        turn = runtime.context
        step = state["step"] + 1
        messages, traces = await self.tools.execute(turn, step, state["pending_tool_calls"])
        limit = max(1, self.config.agent_max_steps + (state["intent"] == IntentType.WORK_ORDER.value))
        target = NODE_SYNTHESIZE if step >= limit else NODE_REACT_REASON
        return AgentGraphState(
            step=step, loop_messages=[*state["loop_messages"], _assistant_message(state), *messages],
            pending_tool_calls=[], pending_assistant_content="",
            next_node=NODE_HANDOFF_CARD if turn.handoff else target,
            step_traces=[*state["step_traces"], *traces],
        )

    async def synthesize(self, state: AgentGraphState, runtime: Runtime[TurnRuntime]) -> AgentGraphState:
        entry = trace(state["step"], NODE_SYNTHESIZE, hits=len(runtime.context.evidence.hits), status="CONVERGE")
        return AgentGraphState(
            forced_synthesize=True, next_node=NODE_FINAL_ANSWER, step_traces=[*state["step_traces"], entry],
        )

    async def direct(self, state: AgentGraphState, runtime: Runtime[TurnRuntime]) -> AgentGraphState:
        turn = runtime.context
        messages = [
            system_message(turn.prompts, "TEXT_REPLY", media=bool(turn.context.media_summaries)),
            *turn.context.history_messages,
        ]
        return await self._stream(
            state, turn, NODE_DIRECT_REPLY, messages,
            thinking=False if self.config.llm_planning_disable_thinking else None,
        )

    async def answer(self, state: AgentGraphState, runtime: Runtime[TurnRuntime]) -> AgentGraphState:
        turn = runtime.context
        if not turn.evidence.hits and not turn.work_orders:
            if turn.evidence.unavailable:
                return AgentGraphState(error_code="RETRIEVAL_ERROR", next_node=NODE_FALLBACK_HANDOFF)
            if turn.rag_only or (
                state["intent"] == IntentType.DOMAIN_KNOWLEDGE.value
                and not turn.context.media_summaries and not turn.inspections
            ):
                return await self._complete(state, turn, NODE_FINAL_ANSWER, NO_EVIDENCE_MESSAGE, "NO_EVIDENCE")

        forced = state.get("forced_synthesize", False)
        draft = state.get("reason_draft", "")
        thinking = self._thinking(state)
        if not thinking and not forced and draft.upper() != "READY" and strip_citations(draft).strip():
            return await self._complete(state, turn, NODE_FINAL_ANSWER, draft, "REUSED")
        return await self._stream(state, turn, NODE_FINAL_ANSWER, final_messages(turn, forced), thinking=thinking)

    async def _stream(
        self, state: AgentGraphState, turn: TurnRuntime, node: str, messages: list[dict[str, Any]],
        *, thinking: bool | None,
    ) -> AgentGraphState:
        start = time.monotonic()
        outcome = await self.llm.stream_turn(
            messages, temperature=0.3, tools=None, enable_thinking=thinking, on_piece=turn.flusher.on_piece,
        )
        duration = elapsed(start)
        if not outcome.ok or not strip_citations(outcome.text).strip():
            error = outcome.error_code or ("EMPTY_RESPONSE" if node == NODE_DIRECT_REPLY else "EMPTY_FINAL_ANSWER")
            entry = trace(state["step"] + 1, node, hits=len(turn.evidence.hits), elapsed_ms=duration, status=error)
            return AgentGraphState(
                error_code=error, next_node=NODE_FALLBACK_HANDOFF, step_traces=[*state["step_traces"], entry],
            )
        return await self._complete(state, turn, node, outcome.text, "OK", outcome.reasoning, duration)

    @staticmethod
    async def _complete(
        state: AgentGraphState, turn: TurnRuntime, node: str, raw: str, status: str,
        reasoning: str = "", duration: int = 0,
    ) -> AgentGraphState:
        await turn.flusher.flush_tail(raw, reasoning)
        entry = trace(state["step"] + 1, node, hits=len(turn.evidence.hits), elapsed_ms=duration, status=status)
        return AgentGraphState(
            final_raw_text=raw.strip(), final_reasoning=reasoning.strip(),
            reply_status="NO_EVIDENCE" if status == "NO_EVIDENCE" else "GENERATED",
            next_node=END, step_traces=[*state["step_traces"], entry],
        )


async def handoff(state: AgentGraphState, runtime: Runtime[TurnRuntime]) -> AgentGraphState:
    # A direct intent offers the original confirmation card. Only an actual
    # transfer_to_human tool call can change the session in Go.
    turn = runtime.context
    turn.handoff = turn.handoff or handoff_card(HANDOFF_INTENT_MESSAGE)
    entry = trace(state["step"] + 1, NODE_HANDOFF_CARD, tool="transfer_to_human", status="HANDOFF")
    return AgentGraphState(
        final_raw_text=turn.handoff.description, reply_status="HANDOFF", next_node=END,
        step_traces=[*state["step_traces"], entry],
    )


async def fallback(state: AgentGraphState) -> AgentGraphState:
    entry = trace(state["step"] + 1, NODE_FALLBACK_HANDOFF, tool="transfer_to_human", status=state["error_code"])
    return AgentGraphState(
        is_fallback=True, reply_status="FALLBACK", final_raw_text=FALLBACK_MESSAGE, next_node=END,
        step_traces=[*state["step_traces"], entry],
    )
