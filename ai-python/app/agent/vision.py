"""Ordered attachment analysis. Only complete structured summaries enter the LRU."""
from __future__ import annotations

import json
import logging
from collections import OrderedDict
from collections.abc import Mapping, Sequence
from dataclasses import dataclass, field, replace
from typing import Any, TypeAlias

import httpx
from openai import OpenAIError

from app.agent.history import mask_secrets, text_field
from app.agent.prompts import resolve_prompt, vision_prompt
from app.clients.llm import LLMClient, parse_json_object_loose
from app.config import AppConfig

logger = logging.getLogger("omnidesk.agent.vision")


@dataclass(slots=True)
class AttachmentInput:
    """Normalized attachment metadata from current turn or conversation history."""

    attachment_id: str
    name: str = ""
    mime: str = ""
    size: int = 0
    signed_url: str = field(default="", repr=False)

    @property
    def media_type(self) -> str:
        lower_mime = (self.mime or "").lower()
        lower_name = (self.name or "").lower()
        if lower_mime.startswith("video/") or lower_name.endswith((".mp4", ".mov", ".webm", ".mkv")):
            return "VIDEO"
        return "IMAGE"


@dataclass(slots=True)
class MediaSummaryItem:
    """Structured visual summary of an attachment delivered into main agent context."""

    media_index: int
    attachment_id: str
    media_type: str
    product_module: str = "未知"
    error_code: str = ""
    summary: str = ""

    def to_context_line(self) -> str:
        err_part = f" | 错误码={self.error_code}" if self.error_code else ""
        return (
            f"- [media_{self.media_index}] attachment_id={self.attachment_id} "
            f"| 类型={self.media_type} | 模块={self.product_module}{err_part} | 摘要：{self.summary}"
        )


def coerce_attachment(raw: Any) -> AttachmentInput | None:
    if isinstance(raw, AttachmentInput):
        return raw if raw.attachment_id.strip() else None
    attachment_id = text_field(raw, "attachment_id") or text_field(raw, "id")
    if not attachment_id:
        return None
    return AttachmentInput(
        attachment_id=attachment_id,
        name=text_field(raw, "name"),
        mime=text_field(raw, "mime"),
        size=int(text_field(raw, "size") or 0),
        signed_url=text_field(raw, "signed_url") or text_field(raw, "url"),
    )


def _parse_batch(raw: str, count: int) -> list[object]:
    if count == 1:
        return [parse_json_object_loose(raw)]
    # Never copy the first image's fields into other slots when the provider
    # returns a single object or drops an element in a multi-image response.
    try:
        items = json.loads(raw[raw.index("["):raw.rindex("]") + 1])
    except ValueError:
        return [None] * count
    return items if isinstance(items, list) and len(items) == count else [None] * count


_CacheKey: TypeAlias = tuple[str, str, str, str]
_Batch: TypeAlias = list[tuple[AttachmentInput, MediaSummaryItem]]


class VisionAnalyzer:
    def __init__(self, config: AppConfig, client: LLMClient | None, capacity: int) -> None:
        self.config = config
        self.client = client
        self.capacity = max(1, capacity)
        self.cache: OrderedDict[_CacheKey, MediaSummaryItem] = OrderedDict()

    async def summarize(
        self, attachments: Sequence[AttachmentInput], prompts: Mapping[str, str] | None,
    ) -> list[MediaSummaryItem]:
        results: list[MediaSummaryItem] = []
        batches: dict[str, _Batch] = {"IMAGE": [], "VIDEO": []}
        system = resolve_prompt(prompts, "VISION_REPLY")
        extract = resolve_prompt(prompts, "MEDIA_SUMMARY_EXTRACT")

        for index, att in enumerate(attachments, 1):
            key = (att.attachment_id, att.media_type, system, extract)
            if cached := self.cache.get(key):
                self.cache.move_to_end(key)
                results.append(replace(cached, media_index=index))
                continue
            item = MediaSummaryItem(index, att.attachment_id, att.media_type)
            results.append(item)
            if not self.client or not self.client.is_vision_configured:
                label = mask_secrets(att.name) or att.media_type
                item.summary = f"已上传附件（{label}），视觉预处理未启用"
            elif not att.signed_url:
                item.summary = "附件缺少可用签名链接，暂无法提取视觉摘要"
            else:
                batches[att.media_type].append((att, item))

        for kind, group in batches.items():
            size = max(1, self.config.vision_batch_size) if kind == "IMAGE" else 1
            for start in range(0, len(group), size):
                await self._analyze(group[start:start + size], kind, system, prompts)
        return results

    async def _analyze(
        self, batch: _Batch, kind: str, system: str, prompts: Mapping[str, str] | None,
    ) -> None:
        assert self.client is not None
        try:
            raw = await self.client.analyze_media(
                [att.signed_url for att, _ in batch], vision_prompt(prompts, len(batch)), media_type=kind,
                system_prompt=system, timeout=min(20.0, self.config.vision_llm_timeout_seconds),
            )
        except (OSError, RuntimeError, ValueError, httpx.HTTPError, OpenAIError) as exc:
            logger.warning("Vision batch failed", extra={"media_type": kind, "error_type": type(exc).__name__})
            raw = ""

        for (att, item), data in zip(batch, _parse_batch(raw, len(batch)), strict=True):
            item.product_module = mask_secrets(text_field(data, "productModule"))[:80] or "未知"
            item.error_code = mask_secrets(text_field(data, "errorCode"))[:80]
            item.summary = mask_secrets(text_field(data, "summary"))[:160]
            if not item.summary:
                fallback = mask_secrets(raw)[:160] if len(batch) == 1 else ""
                item.summary = fallback or "未能提取清晰的视觉摘要，可调用 inspect_attachment 核查"
                continue
            key = (att.attachment_id, kind, system, resolve_prompt(prompts, "MEDIA_SUMMARY_EXTRACT"))
            self.cache[key] = replace(item)
            if len(self.cache) > self.capacity:
                self.cache.popitem(last=False)
