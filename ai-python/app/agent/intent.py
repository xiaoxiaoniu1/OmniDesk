"""3-tier hybrid intent classifier (Rule fast-path -> BERT :18080/v1/classify -> fast LLM)."""
from __future__ import annotations

import asyncio
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from enum import Enum
import logging
import re
import time
from typing import Any

from app.agent.prompts import resolve_prompt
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
    r"(?:取消工单|撤回工单|撤回\s*bug\s*工单|取消\s*bug\s*工单|提个?\s*bug\s*工单|提交\s*bug\s*工单|"
    r"申请发票重开|发票重开申请|申请增值税专用发票|开具增值税专用发票)[？?！!。.]*$",
    re.IGNORECASE,
)

STRONG_WORK_ORDER_CUE = re.compile(
    r"(发票|开票|专票|专用发票|税号|抬头|重开发票|发票重开|重发发票|发票重发|"
    r"对公转账.*(?:开票|发票)|鸿蒙.*(?:开票|发票)|合并.*(?:开票|发票)|开票中|"
    r"提个?\s*bug|报个?\s*bug|反馈\s*bug|提交\s*bug|bug\s*工单|功能异常|闪退|崩溃|"
    r"撤回反馈|取消工单|撤回工单|工单进度|工单状态|我的工单|建单|提工单|补充复现|补充截图)",
    re.IGNORECASE,
)

PUNCTUATION_STRIP_RE = re.compile(r"[\s，,。.!！?？~～、；;]+")


INVOICE_STICKY_CUE = re.compile(
    r"(发票|开票|专票|专用发票|税号|纳税人识别号|发票抬头|转账凭证|付款凭证|电子回单|对公转账|invoice\.)",
    re.IGNORECASE,
)

BUG_STICKY_CUE = re.compile(
    r"(bug\s*工单|提个?\s*bug|报个?\s*bug|反馈\s*bug|提交\s*bug|故障工单|报错截图|复现步骤|补充截图|闪退|崩溃|bug\.general)",
    re.IGNORECASE,
)

COMPLETED_WORK_ORDER_CUE = re.compile(
    r"(工单提交成功|已为您提交.*工单|已成功创建.*工单|工单已取消|已为您取消.*工单)",
    re.IGNORECASE,
)


def has_strong_work_order_cue(text: str) -> bool:
    return bool(text and STRONG_WORK_ORDER_CUE.search(text))


def infer_sticky_work_order_sub_intent(
    history: Sequence[Any] | None,
    media_summaries: Sequence[Any] | None = None,
    max_lookback_messages: int = 6,
) -> str:
    """Infer active work-order sub-intent (`WORK_ORDER_INVOICE` or `WORK_ORDER_BUG`) for pure-media follow-ups.

    Scans recent conversation turns in reverse chronological order so that a screenshot/video
    uploaded right after an agent asks for invoice receipts or bug reproduction screenshots
    stays pinned to the active work-order flow (`WO_MEDIA_STICKY`), while stopping if the
    most recent work-order turn already reached completion/cancellation.
    """
    if history:
        inspected = 0
        # Skip trailing pure-media customer placeholders belonging to the current turn itself
        trailing_current = True
        for item in reversed(history):
            sender = (
                str(item.get("sender_type") or "")
                if isinstance(item, dict)
                else str(getattr(item, "sender_type", "") or "")
            ).upper()
            content = (
                str(item.get("content") or "")
                if isinstance(item, dict)
                else str(getattr(item, "content", "") or "")
            ).strip()

            if trailing_current and sender in ("CUSTOMER", "USER") and content in ("", "[图片]", "[视频]", "[附件]"):
                continue
            trailing_current = False

            if sender not in ("CUSTOMER", "AI", "USER", "ASSISTANT") or not content:
                continue

            inspected += 1
            if inspected > max_lookback_messages:
                break

            if sender in ("AI", "ASSISTANT") and COMPLETED_WORK_ORDER_CUE.search(content):
                break
            if INVOICE_STICKY_CUE.search(content):
                return "WORK_ORDER_INVOICE"
            if BUG_STICKY_CUE.search(content):
                return "WORK_ORDER_BUG"

    # Secondary check on vision summary when the uploaded image itself is clearly a payment/tax voucher
    if media_summaries:
        for ms in media_summaries:
            summary_txt = (
                str(ms.get("summary") or "")
                if isinstance(ms, dict)
                else str(getattr(ms, "summary", "") or "")
            )
            if re.search(r"(电子回单|转账凭证|付款回单|增值税专用发票|纳税人识别号)", summary_txt):
                return "WORK_ORDER_INVOICE"

    return ""


def match_rule_fast_path(text: str) -> tuple[IntentType, str] | None:
    """Tier 1 deterministic 0ms rule matcher."""
    trimmed = (text or "").strip()
    if not trimmed:
        return None
    if HANDOFF_PATTERN.match(trimmed):
        return IntentType.HANDOFF_HUMAN, ""
    if WORK_ORDER_QUERY_FAST_PATH.match(trimmed):
        return IntentType.WORK_ORDER, "WORK_ORDER_QUERY"
    if WORK_ORDER_ACTION_FAST_PATH.match(trimmed):
        return IntentType.WORK_ORDER, "WORK_ORDER_ACTION"
    normalized = PUNCTUATION_STRIP_RE.sub("", trimmed).lower()
    if 0 < len(normalized) <= 8 and normalized in EXACT_CHITCHAT:
        return IntentType.CHITCHAT, ""
    return None


def parse_llm_intent_json(raw_text: str) -> tuple[IntentType, str] | None:
    """Parse Tier 3 LLM JSON classification output into canonical `IntentType`."""
    obj = parse_json_object_loose(raw_text)
    if not obj:
        return None
    label = str(obj.get("intent") or "").strip().upper()
    if label == "HANDOFF_HUMAN":
        return IntentType.HANDOFF_HUMAN, ""
    if label == "CHITCHAT":
        return IntentType.CHITCHAT, ""
    if label == "GENERAL":
        return IntentType.GENERAL, ""
    if label in ("WORK_ORDER", "WORK_ORDER_INVOICE", "WORK_ORDER_BUG", "WORK_ORDER_QUERY", "TASK_ACTION"):
        return IntentType.WORK_ORDER, label
    if label in ("DOMAIN_KNOWLEDGE", "KNOWLEDGE_QA"):
        return IntentType.DOMAIN_KNOWLEDGE, ""
    return None


def _build_recent_context_snippet(history: Sequence[Any] | None, max_items: int = 2) -> str:
    if not history:
        return ""
    lines: list[str] = []
    for item in reversed(history):
        if len(lines) >= max_items:
            break
        sender = (
            str(item.get("sender_type") or "")
            if isinstance(item, dict)
            else str(getattr(item, "sender_type", "") or "")
        ).upper()
        if sender not in ("CUSTOMER", "AI", "USER", "ASSISTANT"):
            continue
        content = (
            str(item.get("content") or "")
            if isinstance(item, dict)
            else str(getattr(item, "content", "") or "")
        ).strip()
        if not content:
            continue
        if len(content) > 160:
            content = content[:160]
        prefix = "用户：" if sender in ("CUSTOMER", "USER") else "助手："
        lines.append(f"{prefix}{content}")
    lines.reverse()
    return "\n".join(lines)


class IntentClassifier:
    """3-tier intent router: L1a Rule (0ms) -> L1b BERT (:18080/v1/classify) -> L1c Fast LLM."""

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
        started = time.perf_counter()
        trimmed = (question or "").strip()
        if not trimmed:
            return IntentDecision(intent=IntentType.DOMAIN_KNOWLEDGE, source="FALLBACK", elapsed_ms=0)

        # Tier 1: Deterministic Rule Fast-Path (~0ms)
        if self.config.intent_rule_fast_path_enabled:
            rule_hit = match_rule_fast_path(trimmed)
            if rule_hit is not None:
                intent, sub = rule_hit
                ms = int((time.perf_counter() - started) * 1000)
                return IntentDecision(intent=intent, source="RULE", confidence=1.0, elapsed_ms=ms, sub_intent=sub)

        wo_cue = has_strong_work_order_cue(trimmed)

        # Tier 2: Local BERT Binary Classifier (:18080/v1/classify) when no strong work-order cue
        if self.config.intent_bert_enabled and self.bge_client is not None and not wo_cue:
            bert_res = await self.bge_client.classify_intent(
                trimmed,
                previous_question=previous_question,
                timeout=self.config.intent_bert_timeout_seconds,
            )
            if bert_res is not None:
                ms = int((time.perf_counter() - started) * 1000)
                if bert_res.domain_score >= self.config.intent_bert_domain_threshold:
                    return IntentDecision(
                        intent=IntentType.DOMAIN_KNOWLEDGE,
                        source="BERT",
                        confidence=bert_res.domain_score,
                        elapsed_ms=ms,
                    )
                if bert_res.domain_score <= self.config.intent_bert_general_threshold:
                    return IntentDecision(
                        intent=IntentType.GENERAL,
                        source="BERT",
                        confidence=bert_res.general_score,
                        elapsed_ms=ms,
                    )
                logger.debug("BERT gray-zone score=%.4f, escalating to Tier 3 LLM", bert_res.domain_score)

        # Tier 3: Fast non-thinking LLM JSON classifier
        if self.llm_client is not None and self.llm_client.is_chat_configured:
            try:
                sys_prompt = resolve_prompt(system_prompts, "INTENT_CLASSIFY")
                recent_ctx = _build_recent_context_snippet(history)
                user_msg = (
                    f"最近对话背景：\n{recent_ctx}\n当前用户输入：{trimmed}"
                    if recent_ctx
                    else f"当前用户输入：{trimmed}"
                )
                outcome = await self.llm_client.complete_chat(
                    [
                        {"role": "system", "content": sys_prompt},
                        {"role": "user", "content": user_msg},
                    ],
                    temperature=0.1,
                    max_tokens=self.config.intent_llm_max_tokens,
                    enable_thinking=False,
                    timeout=self.config.intent_llm_timeout_seconds,
                )
                if outcome.ok and outcome.text:
                    parsed = parse_llm_intent_json(outcome.text)
                    if parsed is not None:
                        intent, sub = parsed
                        ms = int((time.perf_counter() - started) * 1000)
                        return IntentDecision(intent=intent, source="LLM", elapsed_ms=ms, sub_intent=sub)
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                logger.info("Tier 3 LLM intent classify degraded errorType=%s", type(exc).__name__)

        # Safe fallback: if strong work-order cue and LLM offline, route to WORK_ORDER (which uses ReAct tools), else DOMAIN_KNOWLEDGE
        ms = int((time.perf_counter() - started) * 1000)
        fallback_intent = IntentType.WORK_ORDER if wo_cue else IntentType.DOMAIN_KNOWLEDGE
        return IntentDecision(intent=fallback_intent, source="FALLBACK", elapsed_ms=ms)
