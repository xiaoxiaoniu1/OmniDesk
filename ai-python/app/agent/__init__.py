"""Agent entry points, lazy to allow the retriever to import prompt defaults independently."""
from __future__ import annotations

from importlib import import_module
from typing import TYPE_CHECKING

from app.agent.context_compactor import (
    AttachmentInput, CompactedTurnContext, ContextCompactor, MediaSummaryItem, coerce_attachment,
    estimate_token_units, fold_stale_observations, mask_secrets,
)
from app.agent.intent import IntentClassifier, IntentDecision, IntentType, infer_sticky_work_order_sub_intent
from app.agent.prompts import DEFAULT_PROMPTS, resolve_prompt

if TYPE_CHECKING:
    from app.agent.graph import (
        FALLBACK_MESSAGE, FIXED_TOOL_SCHEMAS, FLUSH_CHARS_THRESHOLD, FLUSH_INTERVAL_SECONDS,
        HANDOFF_INTENT_MESSAGE, NODE_DIRECT_REPLY, NODE_FALLBACK_HANDOFF, NODE_FINAL_ANSWER, NODE_HANDOFF_CARD,
        NODE_INTENT_ROUTER, NODE_REACT_ACT, NODE_REACT_REASON, NODE_SYNTHESIZE, NO_EVIDENCE_MESSAGE,
        PLANNING_EARLY_STOP_AFTER_TOOL, PLANNING_EARLY_STOP_INITIAL, PLANNING_MAX_TOKENS,
        RAG_ONLY_TOOL_SCHEMAS, AgentGraphState, AgentOrchestrator,
        StreamDeltaFlusher, extract_used_sources, strip_citations,
    )

__all__ = [
    "AgentGraphState", "AgentOrchestrator", "StreamDeltaFlusher", "extract_used_sources", "strip_citations",
    "FIXED_TOOL_SCHEMAS", "RAG_ONLY_TOOL_SCHEMAS", "IntentClassifier", "IntentDecision", "IntentType",
    "infer_sticky_work_order_sub_intent", "ContextCompactor", "CompactedTurnContext", "AttachmentInput",
    "MediaSummaryItem", "coerce_attachment", "estimate_token_units", "fold_stale_observations", "mask_secrets",
    "DEFAULT_PROMPTS", "resolve_prompt", "FLUSH_INTERVAL_SECONDS", "FLUSH_CHARS_THRESHOLD",
    "FALLBACK_MESSAGE", "HANDOFF_INTENT_MESSAGE", "NO_EVIDENCE_MESSAGE",
    "PLANNING_EARLY_STOP_AFTER_TOOL", "PLANNING_EARLY_STOP_INITIAL", "PLANNING_MAX_TOKENS",
    "NODE_INTENT_ROUTER", "NODE_DIRECT_REPLY", "NODE_HANDOFF_CARD", "NODE_REACT_REASON", "NODE_REACT_ACT",
    "NODE_SYNTHESIZE", "NODE_FINAL_ANSWER", "NODE_FALLBACK_HANDOFF",
]


def __getattr__(name: str) -> object:
    if name in __all__:
        return getattr(import_module("app.agent.graph"), name)
    raise AttributeError(name)
