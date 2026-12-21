"""Tests for Markdown frontmatter/chunker, local Kodo doc manager, hybrid score fusion, and RAG retriever."""
from __future__ import annotations

import asyncio
from contextlib import asynccontextmanager
import json
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock, Mock

import pytest

from app.clients.bge_models import EmbeddingResult, RerankHit
from app.config import AppConfig, load_config
from app.rag.chunker import (
    parse_markdown_document,
    render_markdown_with_frontmatter,
    sha256_hex,
    split_parent_child,
)
from app.rag.kodo_sync import KnowledgeETagMismatchError, KodoSyncManager, compute_qiniu_etag
from app.rag.pgvector_store import (
    ChildScoreHit,
    EncodedDocumentChunks,
    IndexStats,
    ParentChunkRecord,
    PgVectorStore,
    fuse_child_scores,
)
from app.rag.retriever import FaqCandidateInput, KnowledgeRetriever, RetrievedHit, merge_branches_rrf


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


def test_structured_children_preserve_table_header_and_fences() -> None:
    table = "| 列 | 数值 |\n| --- | --- |\n" + "\n".join(f"| 行{i} | 内容{i} |" for i in range(24))
    code = "~~~python\n# 不是标题\n" + "\n".join(f"print({i})" for i in range(30)) + "\n~~~"
    parents = split_parent_child(
        "doc", "手册", f"## 表格\n{table}\n\n## 示例\n{code}",
        child_max=96, child_target=80, child_overlap=1000,
    )
    assert len(parents) == 2
    assert all(len(p.children) > 1 and all(len(c.content) <= 96 for c in p.children) for p in parents)
    assert all("| 列 | 数值 |\n| --- | --- |" in c.content for c in parents[0].children)
    assert all("~~~python" in c.content and c.content.endswith("~~~") for c in parents[1].children)
    assert all(c.heading_path == "手册 / 示例" for c in parents[1].children)
    assert sum(c.content.count("print(") for c in parents[1].children) == 30
    doc = parse_markdown_document(code + "\n# 真标题\n正文")
    assert doc and doc.title == "真标题"
    with pytest.raises(ValueError):
        parse_markdown_document("---\ntitle: [\n---\ntext")


async def test_local_concurrent_cas_aliases_and_single_history(tmp_path: Path) -> None:
    mgr = KodoSyncManager(AppConfig(knowledge_source_dir=tmp_path))
    key = "knowledge/feishu/v1/docs/zh-CN/a.md"
    previous = await mgr.save_document(key=key, content="original")
    original = (tmp_path / key).read_bytes()
    outcomes = await asyncio.gather(*(
        mgr.save_document(
            key=key if i % 2 else "docs/zh-CN/a", content=f"revision {i}", expected_etag=previous.etag,
        )
        for i in range(12)
    ), return_exceptions=True)
    assert sum(isinstance(r, KnowledgeETagMismatchError) for r in outcomes) == 11
    winner, = [r for r in outcomes if not isinstance(r, BaseException)]
    assert mgr.get_document(key) == winner
    backup = tmp_path / ".history" / sha256_hex(key) / f"{previous.etag}.md"
    assert backup.read_bytes() == original
    with pytest.raises(ValueError):
        mgr.get_document(backup.relative_to(tmp_path).as_posix())
    assert len(mgr.iter_indexable_documents()) == 1


@pytest.mark.parametrize("remote", ["missing", "changed", "upload_error"])
async def test_remote_cas_and_failed_upload_preserve_local(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, remote: str,
) -> None:
    cfg = AppConfig(knowledge_source_dir=tmp_path, qiniu_kodo_access_key="a", qiniu_kodo_secret_key="b")
    mgr = KodoSyncManager(cfg)
    first = await mgr.save_document(key="a.md", content="old")
    cfg.qiniu_kodo_enabled = True
    etags = {
        "missing": [""],
        "changed": [first.etag, "remote-update"],
        "upload_error": [first.etag, first.etag],
    }
    monkeypatch.setattr(mgr, "_stat_kodo_etag_sync", Mock(side_effect=etags[remote]))
    uploaded: list[str] = []

    def upload(path: Path, key: str) -> None:
        uploaded.append(key)
        if key == "a.md":
            assert "new" in path.read_text()
            raise RuntimeError("upload unavailable")
        assert key.endswith(f".history/{sha256_hex('a.md')}/{first.etag}.md")
        assert compute_qiniu_etag(path.read_bytes()) == first.etag

    monkeypatch.setattr(mgr, "_upload_to_kodo_sync", upload)
    with pytest.raises(RuntimeError if remote == "upload_error" else KnowledgeETagMismatchError):
        await mgr.save_document(key="a.md", content="new", expected_etag=first.etag)
    assert len(uploaded) == {"missing": 0, "changed": 1, "upload_error": 2}[remote]
    assert mgr.get_document("a.md") == first
    assert not list(tmp_path.rglob(".staged-*"))


async def test_snapshot_stale_hash_and_manifest_update(tmp_path: Path) -> None:
    snapshot = tmp_path / "snapshot"
    snapshot.mkdir()
    target = snapshot / "a.md"
    target.write_text("# 标题\n原文", encoding="utf-8")
    (tmp_path / "current.json").write_text(json.dumps({"directory": "snapshot"}))
    manifest = snapshot / "manifest.json"
    manifest.write_text(json.dumps({
        "version": 42, "documents": [{"path": "a.md", "key": "guide.md", "etag": "stale"}],
    }))
    mgr = KodoSyncManager(AppConfig(knowledge_source_dir=tmp_path))
    read = mgr.get_document("guide")
    assert read.etag == compute_qiniu_etag(target.read_bytes())
    with pytest.raises(KnowledgeETagMismatchError):
        await mgr.save_document(key="guide", content="正文", expected_etag="stale")
    saved = await mgr.save_document(key="guide", content="正文", expected_etag=read.etag)
    assert json.loads(manifest.read_text())["version"] == 42
    for path in (manifest, tmp_path / "current.json"):
        row, = json.loads(path.read_text())["documents"]
        assert row["etag"] == saved.etag
        assert row["file_sha256"] == sha256_hex(target.read_bytes())
    assert len(mgr.list_documents()[0]) == 1


def test_fusion_duplicate_nonfinite_and_rrf_ties() -> None:
    dense = [ChildScoreHit("a", "A", 0.5), ChildScoreHit("a", "A", 0.9), ChildScoreHit("b", "B", 0.9)]
    sparse = [ChildScoreHit("c", "C", float("nan")), ChildScoreHit("a", "A", float("inf"))]
    fused = fuse_child_scores(dense, sparse)
    assert [f.parent_id for f in fused] == ["A", "B"]
    assert [f.score for f in fused] == pytest.approx([0.585, 0.585])
    assert not fuse_child_scores([], [])
    a = RetrievedHit("A", "", "", "", "same  text", 0.7)
    b = RetrievedHit("B", "", "", "", "same\ntext", 0.5)
    c = RetrievedHit("C", "", "", "", "different", 0.3)
    merged = merge_branches_rrf([[a, a, c], [b, c]])
    assert [h.doc_id for h in merged] == ["A", "C"]
    assert [h.score for h in merged] == pytest.approx([1.0, 2 / 3])
    assert a.score == 0.7


async def test_full_rebuild_rolls_back_on_second_window(tmp_path: Path) -> None:
    cfg = AppConfig(knowledge_source_dir=tmp_path, rag_embed_dim=2)
    mgr = KodoSyncManager(cfg)
    for key in ["a", "b"]:
        await mgr.save_document(key=key, content=key)
    bge = AsyncMock()
    bge.embedding_fingerprint = lambda: "sig"
    bge.embed.side_effect = [[EmbeddingResult([1.0, 0.0], [(3, 0.4)])], None]
    pool = Mock()
    conn = Mock()
    cursor = AsyncMock()
    transaction_events = []

    @asynccontextmanager
    async def resource(value):
        yield value

    @asynccontextmanager
    async def transaction():
        try:
            yield
        except RuntimeError:
            transaction_events.append("rollback")
            raise
        else:
            transaction_events.append("commit")

    pool.connection.side_effect = lambda: resource(conn)
    conn.transaction.side_effect = transaction
    conn.cursor.side_effect = lambda: resource(cursor)
    store = PgVectorStore(cfg, pool=pool)
    with pytest.raises(RuntimeError, match="encode"):
        await store.rebuild_incremental(mgr.iter_indexable_documents(), bge, force_full=True, flush_window=1)
    assert transaction_events == ["rollback"]
    assert cursor.executemany.await_count == 3
    cursor.execute.assert_awaited_once_with("DELETE FROM rag_parent_chunk")
    await store.close()
    pool.close.assert_not_called()


@pytest.mark.parametrize("failed_route", ["dense", "sparse", "both"])
async def test_parallel_recall_degradation_and_hyde_evidence(failed_route: str) -> None:
    cfg = AppConfig()
    bge, pg, llm = AsyncMock(), AsyncMock(), AsyncMock()
    pg.list_products.return_value = {"飞书云文档"}
    pg.get_active_signature.return_value = "active"
    bge.embed_one.return_value = EmbeddingResult([0.0] * 1024, [(4, 0.6)])
    bge.rerank.return_value = None
    llm.is_chat_configured = True
    llm.complete_chat.return_value = Mock(ok=True, text="hypothetical passage")
    arrived = {"dense": asyncio.Event(), "sparse": asyncio.Event()}

    async def recall(route: str) -> list[ChildScoreHit]:
        arrived[route].set()
        await asyncio.wait_for(arrived["sparse" if route == "dense" else "dense"].wait(), 1)
        if failed_route in {route, "both"}:
            raise TimeoutError
        return [ChildScoreHit("doc#p0#c1", "doc#p0", 0.8)]

    async def dense(*args, **kwargs):
        return await recall("dense")

    async def sparse(*args, **kwargs):
        return await recall("sparse")

    pg.search_dense.side_effect = dense
    pg.search_sparse.side_effect = sparse
    pg.find_parents_by_ids.return_value = {
        "doc#p0": ParentChunkRecord("doc#p0", "doc", "飞书云文档", "指南", "标题", "url", "完整父块"),
    }
    result = await KnowledgeRetriever(cfg, bge, pg, llm).search("原始问题", strategy="HYDE")
    assert result.rewritten_queries == ["原始问题"]
    assert "hypothetical" not in result.retrieved_contexts_json
    assert {c.args[0] for c in bge.embed_one.await_args_list} == {"原始问题", "hypothetical passage"}
    if failed_route == "both":
        assert not result.hits and result.unavailable
        bge.rerank.assert_not_called()
    else:
        assert not result.unavailable and result.rerank_status == "FALLBACK"
        assert result.hits[0].doc_id == "doc:doc"
        assert result.hits[0].snippet == "完整父块"
        assert bge.rerank.await_args.args == ("原始问题", ["完整父块"])


async def test_pg_pool_concurrent_open_close_and_sparse_query(monkeypatch: pytest.MonkeyPatch) -> None:
    pool = Mock()
    pool.open = AsyncMock()
    pool.close = AsyncMock()
    factory = Mock(return_value=pool)
    monkeypatch.setattr("app.rag.pgvector_store.AsyncConnectionPool", factory)
    store = PgVectorStore(AppConfig())
    assert await store.search_sparse([(-1, 1.0), (3, 0.0), (9, float("nan"))]) == []
    factory.assert_not_called()
    clients = await asyncio.gather(*(store._ensure_pool() for _ in range(20)))
    assert all(client is pool for client in clients)
    factory.assert_called_once()
    pool.open.assert_awaited_once()
    await asyncio.gather(store.close(), store.close())
    pool.close.assert_awaited_once()
    with pytest.raises(RuntimeError):
        await store._ensure_pool()


async def test_single_refresh_never_mixes_chunk_versions() -> None:
    store = PgVectorStore(AppConfig())
    bge = AsyncMock()
    bge.embedding_fingerprint = lambda: "bge-m3/test"
    signature = store.current_target_signature(bge)
    store.get_active_signature = AsyncMock(return_value=signature.replace("child-v5", "child-v4"))
    store.replace_documents = AsyncMock()
    doc = parse_markdown_document("# 标题\n内容", key="a.md")
    assert doc
    with pytest.raises(RuntimeError, match="full refresh required"):
        await store.refresh_single_document(doc, bge)
    bge.embed.assert_not_awaited()
    store.replace_documents.assert_not_awaited()


async def test_search_cancellation_drains_both_recall_branches() -> None:
    pg, bge = AsyncMock(), AsyncMock()
    pg.list_products.return_value = set()
    pg.get_active_signature.return_value = "active"
    bge.embed_one.return_value = EmbeddingResult([1.0], [(1, 1.0)])
    running = set()
    started = asyncio.Event()

    async def wait_for_cancel(*args, **kwargs):
        task = asyncio.current_task()
        running.add(task)
        if len(running) == 2:
            started.set()
        try:
            await asyncio.Event().wait()
        finally:
            running.remove(task)

    pg.search_sparse.side_effect = pg.search_dense.side_effect = wait_for_cancel
    retriever = KnowledgeRetriever(AppConfig(), bge, pg)
    search = asyncio.create_task(retriever.search("q"))
    await asyncio.wait_for(started.wait(), 1)
    search.cancel()
    with pytest.raises(asyncio.CancelledError):
        await search
    assert not running
    pg.find_parents_by_ids.assert_not_called()
    bge.rerank.assert_not_called()
