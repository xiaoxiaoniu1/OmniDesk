"""Citation resolution, cumulative stream throttling and terminal gRPC payloads."""
from __future__ import annotations

import json
import re
import time
from collections import Counter
from collections.abc import Awaitable, Callable, Sequence

from app import proto_gen as _proto_gen  # noqa: F401
from app.agent.state import FALLBACK_MESSAGE, AgentGraphState, TurnRuntime, elapsed, handoff_card
from app.clients.llm import ChatStreamPiece
from app.rag.retriever import RetrievedHit, serialize_retrieved_contexts
from omnidesk.ai.v1 import ai_engine_pb2

FLUSH_INTERVAL_SECONDS = 0.200
FLUSH_CHARS_THRESHOLD = 40

_MARKER = r"\[资料\s*(\d+(?:\s*[,，、]\s*\d+)*)\s*\]"
_CITATION_RE = re.compile(_MARKER + r"(?:\(https?://[^\s)]*\))?")
_PENDING_CITATION_RE = re.compile(r"\[(?:资(?:料[\d\s,，、]*)?)?$|" + _MARKER + r"\([^\s)]*$")


def strip_citations(text: str, *, streaming: bool = False) -> str:
    """Withhold partial inline markers until the next cumulative update."""
    if streaming:
        text = _PENDING_CITATION_RE.sub("", text or "")
    return _CITATION_RE.sub("", text or "")


def extract_used_sources(raw_text: str, all_hits: Sequence[RetrievedHit]) -> list[RetrievedHit]:
    """Resolve at most two documents by citation frequency, breaking ties by first mention."""
    hits: dict[str, RetrievedHit] = {}
    counts: Counter[str] = Counter()
    for match in _CITATION_RE.finditer(raw_text or ""):
        for digits in re.findall(r"\d+", match[1]):
            if len(digits) > 10:
                continue
            index = int(digits) - 1
            if 0 <= index < len(all_hits):
                hit = all_hits[index]
                key = (hit.doc_id or hit.url or f"source:{index}").partition("#")[0]
                hits.setdefault(key, hit)
                counts[key] += 1
    return [hits[key] for key, _ in counts.most_common(2)]


class StreamDeltaFlusher:
    """First visible token immediately, then interval/size updates and one clean tail."""

    def __init__(
        self,
        emit_delta: Callable[[ai_engine_pb2.StreamDelta], Awaitable[None]] | None,
        *,
        flush_interval_seconds: float = FLUSH_INTERVAL_SECONDS,
        flush_chars_threshold: int = FLUSH_CHARS_THRESHOLD,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._emit = emit_delta
        self._interval = flush_interval_seconds
        self._chars_threshold = flush_chars_threshold
        self._clock = clock
        self.chunk_seq = 0
        self.last_flushed_at = 0.0
        self.last_flushed_chars = 0
        self._last = ("", "")

    async def on_piece(self, piece: ChatStreamPiece) -> None:
        await self._flush(piece.cumulative_text, piece.cumulative_reasoning, tail=False)

    async def flush_tail(self, raw_text: str, raw_reasoning: str) -> None:
        await self._flush(raw_text, raw_reasoning, tail=True)

    async def _flush(self, raw_text: str, raw_reasoning: str, *, tail: bool) -> None:
        if self._emit is None:
            return
        reasoning = (raw_reasoning or "").strip()
        visible = strip_citations(raw_text, streaming=not tail)
        if tail:
            visible = visible.strip()
        size = len(reasoning) + len(visible)
        if not size or (reasoning, visible) == self._last:
            return
        now = self._clock()
        if (not tail and self.chunk_seq and now - self.last_flushed_at < self._interval
                and size - self.last_flushed_chars < self._chars_threshold):
            return
        await self._emit(ai_engine_pb2.StreamDelta(
            chunk_seq=self.chunk_seq + 1, cumulative_reasoning=reasoning, cumulative_text=visible,
        ))
        self.chunk_seq += 1
        self.last_flushed_at = now
        self.last_flushed_chars = size
        self._last = (reasoning, visible)


def _channel(status: str, turn: TurnRuntime) -> str:
    if status == "FALLBACK":
        return "ERROR"
    if status == "HANDOFF":
        return "HANDOFF_CARD"
    if status == "NO_EVIDENCE":
        return status
    if turn.evidence.hits:
        return "RAG_FAQ_BRIDGE" if turn.evidence.faq_bridged else "RAG_DOC"
    return "AGENT_DIRECT"


def terminal_event(state: AgentGraphState, turn: TurnRuntime, limit: int) -> ai_engine_pb2.AgentReplyEvent:
    """Serialize the terminal oneof from the same evidence snapshot used in generation."""
    evidence = turn.evidence
    status = state.get("reply_status", "GENERATED")
    raw = state.get("final_raw_text", "")
    sources = extract_used_sources(raw, evidence.hits) if status == "GENERATED" else []
    error = state.get("error_code") or "MODEL_ERROR"
    trace = ai_engine_pb2.TraceSnapshot(
        channel=_channel(status, turn), intent=state.get("intent", ""),
        retrieval_strategy=evidence.strategy, rewritten_queries=evidence.queries,
        agent_trace_json=json.dumps(state.get("step_traces", []), ensure_ascii=False),
        retrieved_contexts_json=serialize_retrieved_contexts(evidence.hits),
        used_source_ids=[source.doc_id for source in sources],
        answer_status=error if status == "FALLBACK" else status,
        rerank_status=evidence.rerank_status, rerank_ms=max(0, evidence.rerank_ms),
        index_signature=evidence.index_signature, elapsed_ms=elapsed(turn.started),
        faq_bridged=evidence.faq_bridged,
    )
    if status == "FALLBACK":
        return ai_engine_pb2.AgentReplyEvent(fallback=ai_engine_pb2.FallbackHandoff(
            message=FALLBACK_MESSAGE, error_code=error, card=handoff_card(FALLBACK_MESSAGE), trace=trace,
        ))

    reply = ai_engine_pb2.FinalReplyResult(
        content=strip_citations(raw).strip()[:limit],
        detail=state.get("final_reasoning", "").strip(), ai_reply_status=status,
        sources=[
            ai_engine_pb2.SourceCitation(
                doc_id=hit.doc_id, title=hit.title, url=hit.url, product=hit.product,
                snippet=hit.snippet[:400], score=hit.score,
            )
            for hit in sources
        ],
        card=turn.handoff or turn.order_card, trace=trace,
    )
    return ai_engine_pb2.AgentReplyEvent(final=reply)
