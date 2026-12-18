"""Tests for Markdown frontmatter/chunker, local Kodo doc manager, hybrid score fusion, and RAG retriever."""
from __future__ import annotations

import json
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock

import pytest

from app.clients.bge_models import EmbeddingResult, RerankHit
from app.config import load_config
from app.rag.chunker import (
    parse_markdown_document,
    render_markdown_with_frontmatter,
    sha256_hex,
    split_parent_child,
)
from app.rag.kodo_sync import KodoSyncManager
from app.rag.pgvector_store import (
    ChildScoreHit,
    EncodedDocumentChunks,
    IndexStats,
    ParentChunkRecord,
    PgVectorStore,
    fuse_child_scores,
)
from app.rag.retriever import FaqCandidateInput, KnowledgeRetriever


def test_markdown_frontmatter_parsing_and_parent_child_chunking() -> None:
    code_snippet = "```bash\n# 代码块里的注释不应改变标题路径\nfeishu-cli export --format csv\n```"
    table_block = (
        "| 版本 | 单表行数上限 | 备注 |\n"
        "| --- | --- | --- |\n"
        "| 基础版 | 20,000 行 | 适合轻量团队 |\n"
        "| 企业版 | 100,000 行 | 支持高级权限与自动化 |\n"
    )
    long_sec = "。".join(f"步骤{i}：在多维表格右上角点击导出并确认权限范围与筛选视图设置" for i in range(1, 28)) + "。"
    body = (
        f"# 飞书多维表格使用指南\n\n"
        f"## 容量与版本限制\n\n{table_block}\n\n"
        f"### CLI 导出命令\n\n{code_snippet}\n\n"
        f"## 批量导出详细操作\n\n{long_sec}"
    )
    rendered = render_markdown_with_frontmatter(
        body,
        key="knowledge/feishu/v1/bitable/zh-CN/doc_bitable.md",
        doc_id="doc_bitable",
        title="飞书多维表格使用指南",
        product="飞书多维表格",
        app_name="bitable",
        source_url="https://www.feishu.cn/hc/zh-CN/articles/doc_bitable",
    )

    parsed = parse_markdown_document(rendered, key="knowledge/feishu/v1/bitable/zh-CN/doc_bitable.md", strict_hash=True)
    assert parsed is not None
    assert parsed.doc_id == "doc_bitable"
    assert parsed.product == "飞书多维表格"
    assert parsed.content_sha256 == sha256_hex(parsed.body)

    # needs_review documents return None so they never leak into vector index
    needs_review_doc = rendered.replace("ingest_status: ready", "ingest_status: needs_review")
    assert parse_markdown_document(needs_review_doc) is None

    parents = split_parent_child(
        parsed.doc_id,
        parsed.title,
        parsed.body,
        parent_target=1000,
        parent_max=1400,
        child_target=300,
        child_max=400,
        child_overlap=50,
    )
    assert len(parents) >= 2
    for p in parents:
        assert len(p.content) <= 1400
        assert p.parent_id.startswith("doc_bitable#p")
        assert len(p.children) >= 1
        for c in p.children:
            assert len(c.content) <= 400
            assert c.content.startswith("# ")

    # Code comment inside ```bash must NOT pollute heading_path
    cli_parents = [p for p in parents if "CLI 导出命令" in p.heading_path]
    assert cli_parents
    assert "代码块里的注释" not in cli_parents[0].heading_path
    assert "飞书多维表格使用指南 / 容量与版本限制 / CLI 导出命令" == cli_parents[0].heading_path

    # Long section parent should split into multiple overlapping children
    export_parents = [p for p in parents if "批量导出详细操作" in p.heading_path]
    assert export_parents and len(export_parents[0].children) >= 2


def test_kodo_sync_local_crud_pagination_and_path_traversal_guard(tmp_path: Path) -> None:
    cfg = load_config(
        environ={"KNOWLEDGE_SOURCE_DIR": str(tmp_path), "QINIU_KODO_ENABLED": "false"},
        load_dotenv_files=False,
    )
    mgr = KodoSyncManager(cfg)

    with pytest.raises(ValueError):
        mgr.get_document("../outside.md")

    import asyncio

    async def _exercise() -> None:
        d1 = await mgr.save_document(
            key="knowledge/feishu/v1/docs/zh-CN/doc_alpha.md",
            content="## 权限管理\n\n云文档支持查看与编辑权限。",
            title="云文档权限说明",
            product="飞书云文档",
        )
        d2 = await mgr.save_document(
            key="knowledge/feishu/v1/sheets/zh-CN/doc_beta.md",
            content="## 函数计算\n\n电子表格支持 VLOOKUP 函数。",
            title="电子表格函数指南",
            product="飞书电子表格",
        )
        assert d1.doc_id == "doc_alpha" and d1.product == "飞书云文档"
        assert d2.doc_id == "doc_beta"

        page1, next_marker, has_more = mgr.list_documents(limit=1)
        assert len(page1) == 1 and has_more is True and next_marker != ""

        page2, next_marker2, has_more2 = mgr.list_documents(marker=next_marker, limit=1)
        assert len(page2) == 1 and has_more2 is False and next_marker2 == ""
        assert {page1[0].doc_id, page2[0].doc_id} == {"doc_alpha", "doc_beta"}

        filtered, _, _ = mgr.list_documents(prefix="电子表格")
        assert len(filtered) == 1 and filtered[0].doc_id == "doc_beta"

        loaded = mgr.get_document("knowledge/feishu/v1/docs/zh-CN/doc_alpha.md")
        assert "云文档支持查看与编辑权限" in loaded.content

    asyncio.run(_exercise())


def test_hybrid_score_fusion_formula_and_second_child_bonus() -> None:
    # Parent A has two matching children:
    #   c1: dense=0.80, sparse=1.00 (max_sparse=1.00 -> sparse_norm=1.00) -> fused = 0.65*0.80 + 0.35*1.00 = 0.87
    #   c2: dense=0.60, sparse=0.50 (sparse_norm=0.50) -> fused = 0.65*0.60 + 0.35*0.50 = 0.565
    #   parent_A = 0.87 + 0.10 * 0.565 = 0.9265
    # Parent B has one matching child:
    #   c3: dense=0.90, sparse=0.80 (sparse_norm=0.80) -> fused = 0.65*0.90 + 0.35*0.80 = 0.865
    #   parent_B = 0.865 + 0.10 * 0 = 0.865
    dense = [
        ChildScoreHit(child_id="docA#p0#c0", parent_id="docA#p0", score=0.80),
        ChildScoreHit(child_id="docA#p0#c1", parent_id="docA#p0", score=0.60),
        ChildScoreHit(child_id="docB#p0#c0", parent_id="docB#p0", score=0.90),
    ]
    sparse = [
        ChildScoreHit(child_id="docA#p0#c0", parent_id="docA#p0", score=1.00),
        ChildScoreHit(child_id="docA#p0#c1", parent_id="docA#p0", score=0.50),
        ChildScoreHit(child_id="docB#p0#c0", parent_id="docB#p0", score=0.80),
    ]
    fused = fuse_child_scores(
        dense,
        sparse,
        dense_weight=0.65,
        sparse_weight=0.35,
        sparse_norm_floor=0.50,
        second_child_bonus=0.10,
    )
    assert [f.parent_id for f in fused] == ["docA#p0", "docB#p0"]
    assert pytest.approx(fused[0].score, rel=1e-6) == 0.9265
    assert pytest.approx(fused[1].score, rel=1e-6) == 0.865

    # Verify sparse_norm_floor=0.50 prevents weak sparse noise (0.10) from normalizing to 1.0
    weak_fused = fuse_child_scores(
        [],
        [ChildScoreHit(child_id="docC#p0#c0", parent_id="docC#p0", score=0.10)],
        sparse_norm_floor=0.50,
    )
    # sparse_norm = 0.10 / 0.50 = 0.20 -> 0.35 * 0.20 = 0.07
    assert pytest.approx(weak_fused[0].score, rel=1e-6) == 0.07


async def test_pgvector_incremental_sha256_rebuild_and_hybrid_retriever_with_faq_bridge(tmp_path: Path) -> None:
    cfg = load_config(environ={"KNOWLEDGE_SOURCE_DIR": str(tmp_path), "RAG_EMBED_DIM": "4"}, load_dotenv_files=False)
    kodo = KodoSyncManager(cfg)
    await kodo.save_document(
        key="docs/zh-CN/doc_unchanged.md",
        content="未变更知识正文。",
        title="未变更文档",
        product="飞书云文档",
    )
    await kodo.save_document(
        key="docs/zh-CN/doc_changed.md",
        content="新版知识正文：多维表格支持一键导出 Excel。",
        title="多维表格导出",
        product="飞书多维表格",
    )
    docs = kodo.iter_indexable_documents()
    unchanged_doc = next(d for d in docs if d.doc_id == "doc_unchanged")

    bge_mock = AsyncMock()
    bge_mock.embedding_fingerprint = lambda: "bge-m3/BAAI/bge-m3/4/0.05/256"
    bge_mock.embed.return_value = [EmbeddingResult(dense=[1.0, 0.0, 0.0, 0.0], sparse=[(10, 0.8)])]

    store = PgVectorStore(cfg)
    target_sig = store.current_target_signature(bge_mock)
    store.get_active_signature = AsyncMock(return_value=target_sig)  # type: ignore[method-assign]
    store.list_document_hashes = AsyncMock(  # type: ignore[method-assign]
        return_value={
            "doc_unchanged": unchanged_doc.content_sha256,
            "doc_changed": "old_stale_sha256",
            "doc_removed": "removed_sha256",
        }
    )
    replaced_batches: list[list[EncodedDocumentChunks]] = []
    deleted_ids: list[list[str]] = []
    store.replace_documents = AsyncMock(side_effect=lambda batch: replaced_batches.append(list(batch)))  # type: ignore[method-assign]
    store.delete_documents = AsyncMock(side_effect=lambda ids: deleted_ids.append(list(ids)))  # type: ignore[method-assign]
    store.finalize_index = AsyncMock(  # type: ignore[method-assign]
        return_value=IndexStats(doc_count=2, parent_count=2, child_count=2, signature=target_sig)
    )

    stats = await store.rebuild_incremental(docs, bge_mock, force_full=False)
    assert stats.doc_count == 2
    # Only `doc_changed` was encoded & replaced; `doc_unchanged` was skipped; `doc_removed` was deleted!
    assert len(replaced_batches) == 1 and [d.doc_id for d in replaced_batches[0]] == ["doc_changed"]
    assert deleted_ids == [["doc_removed"]]

    # Now verify `KnowledgeRetriever.search` with FAQ bridge + hybrid recall + reranking
    store.list_products = AsyncMock(return_value={"飞书多维表格", "飞书云文档"})  # type: ignore[method-assign]
    store.search_dense = AsyncMock(  # type: ignore[method-assign]
        return_value=[ChildScoreHit(child_id="doc_changed#p0#c0", parent_id="doc_changed#p0", score=0.84)]
    )
    store.search_sparse = AsyncMock(  # type: ignore[method-assign]
        return_value=[ChildScoreHit(child_id="doc_changed#p0#c0", parent_id="doc_changed#p0", score=0.90)]
    )
    store.find_parents_by_ids = AsyncMock(  # type: ignore[method-assign]
        return_value={
            "doc_changed#p0": ParentChunkRecord(
                parent_id="doc_changed#p0",
                doc_id="doc_changed",
                product="飞书多维表格",
                title="多维表格导出",
                heading_path="多维表格导出",
                source_url="https://www.feishu.cn/hc/zh-CN/articles/doc_changed",
                content="# 多维表格导出\n\n多维表格支持一键导出 Excel 与 CSV。",
            )
        }
    )
    bge_mock.embed_one.return_value = EmbeddingResult(dense=[0.6, 0.8, 0.0, 0.0], sparse=[(10, 0.8)])
    bge_mock.rerank.return_value = [
        RerankHit(index=0, relevance_score=0.95),
        RerankHit(index=1, relevance_score=0.81),
    ]

    retriever = KnowledgeRetriever(cfg, bge_client=bge_mock, pg_store=store, llm_client=None)
    res = await retriever.search(
        "多维表格怎么导出 Excel？",
        faq_candidates=[
            FaqCandidateInput(
                faq_id="faq_101",
                product="飞书多维表格",
                question="如何导出多维表格数据？",
                answer_short="在右上角菜单选择导出为 Excel。",
                source_url="https://www.feishu.cn/hc/zh-CN/articles/faq_101",
                score=0.79,
            )
        ],
    )
    assert res.rerank_status == "OK"
    assert res.faq_bridged is True
    assert {h.doc_id for h in res.hits} == {"doc:doc_changed", "faq:faq_101"}
    ctx_list: list[dict[str, Any]] = json.loads(res.retrieved_contexts_json)
    assert len(ctx_list) == 2
    assert {item["docId"] for item in ctx_list} == {"doc:doc_changed", "faq:faq_101"}
