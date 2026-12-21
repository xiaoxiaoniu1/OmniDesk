"""3-tier hybrid intent classifier (Rule fast-path -> BERT :18080/v1/classify -> fast LLM)."""
from __future__ import annotations

import logging
import re
import time
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from enum import Enum
from typing import Any

import httpx
from openai import OpenAIError

from app.agent.history import HistoryTurn, is_pure_media, mask_secrets, text_field
from app.agent.prompts import intent_messages
from app.clients.bge_models import BgeModelsClient
from app.clients.llm import LLMClient, parse_json_object_loose
from app.config import AppConfig

logger = logging.getLogger("omnidesk.agent.intent")


class IntentType(str, Enum):
    """Canonical 5-way agent routing intents."""

    CHITCHAT = "CHITCHAT"
    GENERAL = "GENERAL"
    HANDOFF_HUMAN = "HANDOFF_HUMAN"
    WORK_ORDER = "WORK_ORDER"
    DOMAIN_KNOWLEDGE = "DOMAIN_KNOWLEDGE"


@dataclass(slots=True)
class IntentDecision:
    """Intent classification result with provenance tier, score, and optional sub-intent."""

    intent: IntentType
    source: str  # RULE, BERT, LLM, MEDIA_FAST_PATH, WO_MEDIA_STICKY, FALLBACK
    confidence: float | None = None
    elapsed_ms: int = 0
    sub_intent: str = ""


EXACT_CHITCHAT: frozenset[str] = frozenset(
    {
        "你好",
        "你好呀",
        "你好啊",
        "您好",
        "您好呀",
        "嗨",
        "哈喽",
        "hello",
        "hi",
        "在吗",
        "在不在",
        "有人吗",
        "谢谢",
        "谢谢你",
        "谢谢您",
        "谢谢你的帮助",
        "谢谢您的帮助",
        "谢谢啦",
        "感谢",
        "多谢",
        "辛苦了",
        "辛苦啦",
        "好的",
        "好的呢",
        "好滴",
        "收到",
        "明白",
        "明白了",
        "嗯",
        "嗯嗯",
        "ok",
        "okay",
        "再见",
        "拜拜",
        "早安",
        "早上好",
        "下午好",
        "晚上好",
    }
)

HANDOFF_PATTERN = re.compile(
    r"^(?:请|帮我|帮忙|我要|我想|给我|直接|麻烦|麻烦你)*"
    r"(?:转接|转|接|找|联系|切换|换)?(?:到|成)?"
    r"(?:人工|人工客服|真人客服|在线人工|真人)"
    r"(?:客服|坐席|处理|吧|一下|谢谢)*[！!。.~～?？]*$"
)

WORK_ORDER_QUERY_FAST_PATH = re.compile(
    r"^(?:请|帮我|帮忙|我想|我要|麻烦)*"
    r"(?:查|查询|看|看看|查一下|查下|问一下)?"
    r"(?:我的|之前的|刚才的|最近的)?(?:客服)?工单"
    r"(?:进度|状态|处理进度|处理结果|到哪一步了|怎么样了|好了吗)?[？?！!。.]*$"
)

WORK_ORDER_ACTION_FAST_PATH = re.compile(
    r"^(?:请|帮我|帮忙|我想|我要|麻烦)*"
    r"(?:(?:取消|撤回)(?:\s*bug\s*(?:反馈)?)?工单|提(?:交)?(?:一个|个)?\s*bug\s*(?:反馈)?工单|"
    r"开具?发票|申请发票重开|发票重开申请|(?:申请|开具)增值税专用发票(?:重开)?)[？?！!。.]*$",
    re.IGNORECASE,
)

STRONG_WORK_ORDER_CUE = re.compile(
    r"(发票|开票|专票|专用发票|税号|抬头|重开发票|发票重开|重发发票|发票重发|"
    r"对公转账.*(?:开票|发票)|鸿蒙.*(?:开票|发票)|合并.*(?:开票|发票)|开票中|"
    r"提个?\s*bug|报个?\s*bug|反馈\s*bug|提交(?:一个|个)?\s*bug|bug\s*(?:反馈)?工单|功能异常|闪退|崩溃|"
    r"撤回反馈|取消工单|撤回工单|工单进度|工单状态|我的工单|建单|提工单|补充复现|补充截图)",
    re.IGNORECASE,
)

PUNCTUATION_STRIP_RE = re.compile(r"[\s，,。.!！?？~～、；;]+")


INVOICE_STICKY_CUE = re.compile(
    r"(发票|开票|专票|专用发票|税号|纳税人识别号|发票抬头|转账凭证|付款凭证|电子回单|对公转账|invoice\.)",
    re.IGNORECASE,
)

BUG_STICKY_CUE = re.compile(
    r"(bug\s*(?:反馈)?工单|提个?\s*bug|报个?\s*bug|反馈\s*bug|提交\s*bug|故障工单|报错截图|复现步骤|闪退|崩溃|bug\.general)",
    re.IGNORECASE,
)

COMPLETED_WORK_ORDER_CUE = re.compile(
    r"工单(?:已(?:经)?(?:成功)?(?:提交|创建|取消|撤回|关闭|完结|办结)|(?:提交|创建|撤回|取消)成功)|"
    r"已(?:经)?(?:为您|为你|帮您|帮你)?(?:成功)?(?:提交|创建|取消|撤回|关闭)了?.{0,20}工单",
    re.IGNORECASE,
)


def has_strong_work_order_cue(text: str) -> bool:
    return bool(text and STRONG_WORK_ORDER_CUE.search(text))


_VOUCHER = re.compile(r"电子回单|转账凭证|付款凭证|付款回单|增值税专用发票|纳税人识别号")
_WORK_ORDER_LABELS = {
    "WORK_ORDER", "WORK_ORDER_INVOICE", "WORK_ORDER_BUG", "WORK_ORDER_QUERY", "WORK_ORDER_ACTION", "TASK_ACTION",
}
_MODEL_ERRORS = (OSError, RuntimeError, ValueError, httpx.HTTPError, OpenAIError)


def infer_sticky_work_order_sub_intent(
    history: Sequence[Any] | None,
    media_summaries: Sequence[Any] | None = None,
    max_lookback_messages: int = 6,
) -> str:
    """Use the latest active flow. A completed turn also fences off visual hints."""
    remaining = max_lookback_messages
    screenshot_requested = False
    for raw in reversed(history or ()):
        turn = HistoryTurn.read(raw)
        if turn is None or is_pure_media(turn.text):
            continue
        if remaining <= 0:
            break
        remaining -= 1
        if turn.role == "assistant" and COMPLETED_WORK_ORDER_CUE.search(turn.text):
            return ""
        if INVOICE_STICKY_CUE.search(turn.text):
            return "WORK_ORDER_INVOICE"
        if BUG_STICKY_CUE.search(turn.text):
            return "WORK_ORDER_BUG"
        # A generic request for a screenshot can also follow an invoice request.
        screenshot_requested |= "补充截图" in turn.text

    if any(_VOUCHER.search(text_field(item, "summary")) for item in media_summaries or ()):
        return "WORK_ORDER_INVOICE"
    return "WORK_ORDER_BUG" if screenshot_requested else ""


def work_order_prompt_intent(decision: IntentDecision, question: str) -> str:
    """Select the Go domain prompt without changing the classifier's reported label."""
    if decision.intent == IntentType.WORK_ORDER and decision.sub_intent not in {
        "WORK_ORDER_QUERY", "WORK_ORDER_BUG", "WORK_ORDER_INVOICE",
    }:
        if INVOICE_STICKY_CUE.search(question):
            return "WORK_ORDER_INVOICE"
        if BUG_STICKY_CUE.search(question):
            return "WORK_ORDER_BUG"
    return decision.sub_intent


def media_decision(history: Sequence[object] | None, summaries: Sequence[object]) -> IntentDecision:
    sub = infer_sticky_work_order_sub_intent(history, summaries)
    if sub:
        return IntentDecision(IntentType.WORK_ORDER, "WO_MEDIA_STICKY", sub_intent=sub)
    return IntentDecision(IntentType.DOMAIN_KNOWLEDGE, "MEDIA_FAST_PATH")


def match_rule_fast_path(text: str) -> tuple[IntentType, str] | None:
    """Run exact rules before consulting either model."""
    trimmed = (text or "").strip()
    if HANDOFF_PATTERN.fullmatch(trimmed):
        return IntentType.HANDOFF_HUMAN, ""
    if WORK_ORDER_QUERY_FAST_PATH.fullmatch(trimmed):
        return IntentType.WORK_ORDER, "WORK_ORDER_QUERY"
    if WORK_ORDER_ACTION_FAST_PATH.fullmatch(trimmed):
        return IntentType.WORK_ORDER, "WORK_ORDER_ACTION"
    if PUNCTUATION_STRIP_RE.sub("", trimmed).lower() in EXACT_CHITCHAT:
        return IntentType.CHITCHAT, ""
    return None


def parse_llm_intent_json(raw_text: str) -> tuple[IntentType, str] | None:
    obj = parse_json_object_loose(raw_text)
    label = text_field(obj, "intent").upper()
    if label in _WORK_ORDER_LABELS:
        return IntentType.WORK_ORDER, label
    if label == "KNOWLEDGE_QA":
        return IntentType.DOMAIN_KNOWLEDGE, ""
    intent = IntentType.__members__.get(label)
    return (intent, "") if intent else None


def _build_recent_context_snippet(history: Sequence[object] | None, max_items: int = 2) -> str:
    lines: list[str] = []
    for raw in reversed(history or ()):
        turn = HistoryTurn.read(raw)
        if turn and turn.text:
            speaker = "用户" if turn.role == "user" else "助手"
            lines.append(f"{speaker}：{turn.text[:160]}")
        if len(lines) == max_items:
            break
    return "\n".join(reversed(lines))


class IntentClassifier:
    """Deterministic routing, confident binary BERT predictions, then five-way LLM classification."""

    def __init__(
        self,
        config: AppConfig,
        bge_client: BgeModelsClient | None = None,
        llm_client: LLMClient | None = None,
    ) -> None:
        self.config = config
        self.bge_client = bge_client
        self.llm_client = llm_client

    async def classify(
        self,
        question: str,
        *,
        previous_question: str = "",
        history: Sequence[Any] | None = None,
        system_prompts: Mapping[str, str] | None = None,
    ) -> IntentDecision:
        started = time.monotonic()
        text = mask_secrets((question or "").strip())
        if is_pure_media(text):
            if text or history:
                return media_decision(history, ())
            return IntentDecision(IntentType.DOMAIN_KNOWLEDGE, "FALLBACK")

        rule = match_rule_fast_path(text) if self.config.intent_rule_fast_path_enabled else None
        if rule:
            return IntentDecision(rule[0], "RULE", confidence=1.0, sub_intent=rule[1])

        # The binary model has no work-order label.
        work_order = has_strong_work_order_cue(text)
        decision = None if work_order else await self._bert(text, mask_secrets(previous_question))
        if decision is None:
            decision = await self._llm(text, history, system_prompts)
        if decision is None:
            intent = IntentType.WORK_ORDER if work_order else IntentType.DOMAIN_KNOWLEDGE
            decision = IntentDecision(intent, "FALLBACK")
        decision.elapsed_ms = int((time.monotonic() - started) * 1000)
        return decision

    async def _bert(self, text: str, previous: str) -> IntentDecision | None:
        if not self.config.intent_bert_enabled or self.bge_client is None:
            return None
        try:
            result = await self.bge_client.classify_intent(
                text, previous_question=previous, timeout=self.config.intent_bert_timeout_seconds,
            )
        except _MODEL_ERRORS as exc:
            logger.info("BERT unavailable", extra={"error_type": type(exc).__name__})
            return None
        if result is None:
            return None
        if result.domain_score >= self.config.intent_bert_domain_threshold:
            return IntentDecision(IntentType.DOMAIN_KNOWLEDGE, "BERT", result.domain_score)
        if result.domain_score <= self.config.intent_bert_general_threshold:
            return IntentDecision(IntentType.GENERAL, "BERT", result.general_score)
        return None

    async def _llm(
        self, text: str, history: Sequence[object] | None, prompts: Mapping[str, str] | None,
    ) -> IntentDecision | None:
        if self.llm_client is None or not self.llm_client.is_chat_configured:
            return None
        try:
            result = await self.llm_client.complete_chat(
                intent_messages(prompts, text, _build_recent_context_snippet(history)),
                temperature=0.1, max_tokens=self.config.intent_llm_max_tokens,
                enable_thinking=False, timeout=self.config.intent_llm_timeout_seconds,
            )
        except _MODEL_ERRORS as exc:
            logger.info("Intent model unavailable", extra={"error_type": type(exc).__name__})
            return None
        parsed = parse_llm_intent_json(result.text) if result.ok else None
        return IntentDecision(parsed[0], "LLM", sub_intent=parsed[1]) if parsed else None
