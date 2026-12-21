"""Normalize protobuf and mapping inputs once at the conversation boundary."""
from __future__ import annotations

import re
from collections.abc import Mapping, Sequence
from dataclasses import dataclass, field
from typing import Literal

_SECRET_RE = re.compile(
    r"bearer\s+\S+|sk-[a-z0-9_-]{12,}|"
    r"(?:token|password|ticket|auth_ref|密码|验证码)\s*[:：=]\s*[^\s,，;；]+|"
    r"https?://\S*?[?&](?:sign|signature|token|auth|e=)\S*",
    re.IGNORECASE,
)
_MEDIA_ONLY = re.compile(r"(?:\[(?:图片|视频|附件|媒体)\][\s；;，,]*)+")
_SENDERS = {"CUSTOMER", "USER", "AI", "ASSISTANT", "STAFF"}


def mask_secrets(text: str) -> str:
    """Redact credentials and signed URLs before summarization or model input."""
    return _SECRET_RE.sub("[已隐藏凭证]", text or "")


def is_pure_media(text: str) -> bool:
    stripped = (text or "").strip()
    return not stripped or _MEDIA_ONLY.fullmatch(stripped) is not None


def value(raw: object, key: str) -> object:
    return raw.get(key) if isinstance(raw, Mapping) else getattr(raw, key, None)


def text_field(raw: object, key: str) -> str:
    return str(value(raw, key) or "").strip()


@dataclass(frozen=True, slots=True)
class HistoryTurn:
    message_id: str
    role: Literal["user", "assistant"]
    text: str
    attachments: Sequence[object] = field(default_factory=tuple)
    media_type: str = ""

    @classmethod
    def read(cls, raw: object, index: int = 0) -> HistoryTurn | None:
        sender = text_field(raw, "sender_type").upper()
        kind = text_field(raw, "message_type").upper()
        if sender not in _SENDERS or kind == "SYSTEM":
            return None
        attachments = value(raw, "attachments")
        return cls(
            message_id=text_field(raw, "message_id") or f"h{index + 1}",
            role="user" if sender in {"CUSTOMER", "USER"} else "assistant",
            text=mask_secrets(text_field(raw, "content")),
            attachments=attachments if isinstance(attachments, Sequence) else (),
            media_type=kind,
        )
