"""Tests for Knowledge ETag CAS + `.history/` backup and multimodal work-order sticky routing."""
from __future__ import annotations

from pathlib import Path
import pytest

from app.agent.intent import infer_sticky_work_order_sub_intent
from app.config import AppConfig
from app.proto_gen.omnidesk.ai.v1 import ai_engine_pb2
from app.rag.kodo_sync import (
    KnowledgeETagMismatchError,
    KodoSyncManager,
    compute_qiniu_etag,
)


@pytest.mark.asyncio
async def test_knowledge_etag_cas_and_history_backup(tmp_path: Path) -> None:
    cfg = AppConfig(
        knowledge_source_dir=str(tmp_path),
        knowledge_object_prefix="knowledge/feishu/v1/",
        qiniu_kodo_enabled=False,
    )
    mgr = KodoSyncManager(cfg)

    # 1. Create initial v1 document
    created = await mgr.save_document(
        key="knowledge/feishu/v1/finance/zh-CN/invoice.md",
        content="# 专票指南\n初始第一版正文。",
        title="专票指南",
        product="飞书财务",
    )
    assert created.etag != ""
    v1_etag = created.etag

    loaded = mgr.get_document("knowledge/feishu/v1/finance/zh-CN/invoice.md")
    assert loaded.etag == v1_etag

    # 2. Stale ETag must raise KnowledgeETagMismatchError and leave v1 untouched
    with pytest.raises(KnowledgeETagMismatchError):
        await mgr.save_document(
            key="knowledge/feishu/v1/finance/zh-CN/invoice.md",
            content="# 专票指南\n并发冲突覆盖内容。",
            title="专票指南",
            product="飞书财务",
            expected_etag="stale_etag_value",
        )

    assert "初始第一版正文" in mgr.get_document("knowledge/feishu/v1/finance/zh-CN/invoice.md").content

    # 3. Matching ETag updates to v2 and archives v1 under `.history/<sha256(key)>/<v1_etag>.md`
    updated = await mgr.save_document(
        key="knowledge/feishu/v1/finance/zh-CN/invoice.md",
        content="# 专票指南\n第二版更新后的电子专票说明。",
        title="专票指南",
        product="飞书财务",
        expected_etag=v1_etag,
    )
    assert updated.etag != ""
    assert updated.etag != v1_etag
    assert "第二版更新" in updated.content

    backups = list((tmp_path / ".history").rglob(f"{v1_etag}.md"))
    assert len(backups) == 1
    archived_bytes = backups[0].read_bytes()
    assert compute_qiniu_etag(archived_bytes) == v1_etag
    assert "初始第一版正文" in archived_bytes.decode("utf-8")

    # Ensure `.history` backup files are excluded from normal knowledge document listing/indexing
    items, _, _ = mgr.list_documents(limit=50)
    assert len(items) == 1
    assert items[0].etag == updated.etag


def test_multimodal_work_order_sticky_routing() -> None:
    # Case 1: Active bug work-order draft -> customer uploads pure screenshot `[图片]`
    bug_history = [
        ai_engine_pb2.HistoryMessage(
            message_id="m1",
            seq=1,
            sender_type="CUSTOMER",
            message_type="TEXT",
            content="我要提个 bug 工单，桌面端日历点击新建闪退",
        ),
        ai_engine_pb2.HistoryMessage(
            message_id="m2",
            seq=2,
            sender_type="AI",
            message_type="TEXT",
            content="收到，请补充一下复现步骤、操作系统版本或报错截图。",
        ),
        ai_engine_pb2.HistoryMessage(
            message_id="m3",
            seq=3,
            sender_type="CUSTOMER",
            message_type="IMAGE",
            content="",
        ),
    ]
    assert infer_sticky_work_order_sub_intent(bug_history) == "WORK_ORDER_BUG"

    # Case 2: Active invoice work-order draft -> customer uploads payment voucher screenshot
    inv_history = [
        ai_engine_pb2.HistoryMessage(
            message_id="m1",
            seq=1,
            sender_type="CUSTOMER",
            message_type="TEXT",
            content="对公转账后申请开具增值税专用发票",
        ),
        ai_engine_pb2.HistoryMessage(
            message_id="m2",
            seq=2,
            sender_type="AI",
            message_type="TEXT",
            content="请上传银行付款凭证截图，并提供抬头与税号。",
        ),
    ]
    assert infer_sticky_work_order_sub_intent(inv_history) == "WORK_ORDER_INVOICE"

    # Case 3: Work order was already submitted in last AI turn -> subsequent screenshot does NOT false-sticky
    completed_history = [
        *bug_history[:2],
        ai_engine_pb2.HistoryMessage(
            message_id="m4",
            seq=4,
            sender_type="AI",
            message_type="TEXT",
            content="工单提交成功，单号 WO12345，工程师会尽快跟进。",
        ),
        ai_engine_pb2.HistoryMessage(
            message_id="m5",
            seq=5,
            sender_type="CUSTOMER",
            message_type="IMAGE",
            content="[图片]",
        ),
    ]
    assert infer_sticky_work_order_sub_intent(completed_history) == ""


@pytest.mark.parametrize("terminal", ["工单已提交", "已为您取消了发票工单", "工单已成功创建", "工单已撤回"])
def test_completion_fences_off_visual_fallback_and_old_invoice(terminal: str) -> None:
    history = [
        {"sender_type": "USER", "content": "申请开票"},
        {"sender_type": "ASSISTANT", "content": terminal},
        {"sender_type": "CUSTOMER", "content": "[图片]；[视频]"},
    ]
    assert infer_sticky_work_order_sub_intent(history, [{"summary": "银行电子回单"}]) == ""
    history.append({"sender_type": "USER", "content": "我要提个 Bug 工单"})
    assert infer_sticky_work_order_sub_intent(history) == "WORK_ORDER_BUG"


def test_sticky_respects_lookback_and_skips_media_and_system_noise() -> None:
    history = [
        {"sender_type": "CUSTOMER", "content": "对公转账后申请开票"},
        {"sender_type": "AI", "content": "请补充截图"},
        {"sender_type": "SYSTEM", "content": "Bug 工单"},
        *[{"sender_type": "CUSTOMER", "content": "[视频]"} for _ in range(8)],
    ]
    assert infer_sticky_work_order_sub_intent(history, max_lookback_messages=2) == "WORK_ORDER_INVOICE"
    history[1]["content"] = "收到"
    assert infer_sticky_work_order_sub_intent(history, max_lookback_messages=1) == ""
    assert infer_sticky_work_order_sub_intent([], [{"summary": "银行付款凭证"}]) == "WORK_ORDER_INVOICE"
