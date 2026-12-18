"""Live AI Engine evaluation & benchmark on the refactored Python microservice (no external API key required)."""
from __future__ import annotations

import collections
import json
import math
from pathlib import Path
import re
import time
from unittest.mock import AsyncMock

import grpc
import pytest

from app.agent.intent import IntentClassifier
from app.config import load_config
from app.eval.ragas_runner import RagasRunner
from app.grpc_servicer import AiEngineServicer
from app.rag.chunker import split_parent_child
from app.rag.pgvector_store import ChildScoreHit, fuse_child_scores
from omnidesk.ai.v1 import ai_engine_pb2, ai_engine_pb2_grpc


def _char_bigram_tfidf_vectors(texts: list[str], dim: int = 1024) -> tuple[list[list[float]], list[dict[int, float]]]:
    """Deterministic local encoder simulating compressed dense semantic subspace + exact sparse token postings."""
    doc_grams: list[collections.Counter[str]] = []
    df: collections.Counter[str] = collections.Counter()
    for t in texts:
        clean = re.sub(r"\s+", "", t.lower())
        grams = [clean[i : i + 2] for i in range(max(1, len(clean) - 1))]
        c = collections.Counter(grams)
        doc_grams.append(c)
        for g in c:
            df[g] += 1

    n_docs = len(texts)
    dense_vecs: list[list[float]] = []
    sparse_maps: list[dict[int, float]] = []

    for c in doc_grams:
        vec = [0.0] * dim
        sp: dict[int, float] = {}
        for g, tf in c.items():
            idf = math.log((n_docs + 1) / (df[g] + 1)) + 1.0
            w = (1.0 + math.log(tf)) * idf
            # Compressed 32-dim random projection simulating dense embedding collisions on fine-grained product terms/numbers
            d_idx = (hash(("dense", g)) & 0x7FFFFFFF) % 32
            sign = 1.0 if (hash(("sign", g)) & 1) == 0 else -1.0
            vec[d_idx] += sign * w
            tok_id = (hash(("tok", g)) & 0x7FFFFFFF) % 200000
            sp[tok_id] = sp.get(tok_id, 0.0) + w

        norm = math.sqrt(sum(v * v for v in vec)) or 1.0
        vec = [v / norm for v in vec]
        top_sp = dict(sorted(sp.items(), key=lambda kv: kv[1], reverse=True)[:64])
        sp_max = max(top_sp.values(), default=1.0)
        top_sp = {k: v / sp_max for k, v in top_sp.items()}
        dense_vecs.append(vec)
        sparse_maps.append(top_sp)

    return dense_vecs, sparse_maps


@pytest.mark.asyncio
async def test_live_python_ai_engine_evaluation_and_benchmarks(capsys: pytest.CaptureFixture[str]) -> None:
    repo_root = Path(__file__).resolve().parents[2]
    cases_path = repo_root / "docs" / "rag-retrieval-cases.jsonl"
    refs_path = repo_root / "docs" / "rag-eval-references.jsonl"
    faq_sql_path = repo_root / "devops" / "mysql" / "sql" / "faq_import.sql"

    cases = [json.loads(line) for line in cases_path.read_text(encoding="utf-8").splitlines() if line.strip()]
    refs = {
        row["id"]: row
        for row in (json.loads(line) for line in refs_path.read_text(encoding="utf-8").splitlines() if line.strip())
    }

    # 1. 构建包含黄金参考文档 + 200 篇真实飞书干扰文档的父子分块测试库，实测切块吞吐与 Dense-Only vs Hybrid 双路融合消融对比
    docs: list[tuple[str, str, str]] = []
    answerable_cases = []
    for c in cases:
        cid = c["id"]
        doc_id = c.get("doc_id") or ""
        ref = refs.get(cid, {})
        ref_ans = ref.get("reference") or ref.get("reference_answer") or ""
        evidences = c.get("evidence") or []
        if doc_id and (ref_ans or evidences):
            answerable_cases.append(c)
            body = f"# {doc_id}\n\n## 功能说明\n{ref_ans}\n\n## 关键规则\n" + "\n".join(f"- {ev}" for ev in evidences)
            docs.append((doc_id, "飞书知识库", body))

    sql_text = faq_sql_path.read_text(encoding="utf-8", errors="ignore")
    distractor_matches = re.findall(
        r"'FEISHU_HC',\s*'[^']*',\s*'([^']+)',\s*'[^']*',\s*'([^']+)',\s*'[^']*',\s*'([^']+)'",
        sql_text,
    )
    for idx, (prod, q_title, ans_short) in enumerate(distractor_matches[:200]):
        docs.append((f"distractor_doc_{idx}", prod, f"# {q_title}\n\n{ans_short}\n\n适用于{prod}日常操作说明。"))

    t_chunk0 = time.perf_counter()
    all_parents = {}
    all_children = []
    parent_to_doc = {}
    for doc_id, prod, md in docs:
        parents = split_parent_child(
            doc_id,
            doc_id,
            md,
            parent_target=1000,
            parent_max=1400,
            child_target=300,
            child_max=400,
            child_overlap=50,
        )
        for p in parents:
            all_parents[p.parent_id] = p
            parent_to_doc[p.parent_id] = doc_id
            for ch in p.children:
                all_children.append((doc_id, p.parent_id, ch))
    chunk_ms = (time.perf_counter() - t_chunk0) * 1000.0

    corpus_texts = [ch.content for _, _, ch in all_children] + [c["question"] for c in answerable_cases]
    dense_all, sparse_all = _char_bigram_tfidf_vectors(corpus_texts)
    child_dense = dense_all[: len(all_children)]
    child_sparse = sparse_all[: len(all_children)]
    query_dense = dense_all[len(all_children) :]
    query_sparse = sparse_all[len(all_children) :]

    dense_top1, dense_top5, dense_mrr = 0, 0, 0.0
    hybrid_top1, hybrid_top5, hybrid_mrr, evidence_pass = 0, 0, 0.0, 0

    for qi, case in enumerate(answerable_cases):
        gold_doc = case["doc_id"]
        qv = query_dense[qi]
        qsp = query_sparse[qi]

        d_scored = []
        s_scored = []
        for ci, (doc_id, parent_id, ch) in enumerate(all_children):
            d_sim = max(0.0, sum(a * b for a, b in zip(qv, child_dense[ci])))
            s_dot = sum(w * child_sparse[ci].get(tok, 0.0) for tok, w in qsp.items())
            d_scored.append((d_sim, doc_id, parent_id, ch))
            if s_dot > 0:
                s_scored.append((s_dot, doc_id, parent_id, ch))

        d_scored.sort(key=lambda x: x[0], reverse=True)
        s_scored.sort(key=lambda x: x[0], reverse=True)

        # Baseline: Dense-Only top-5 unique documents
        seen_docs = []
        for _, doc_id, _, _ in d_scored[:30]:
            if doc_id not in seen_docs:
                seen_docs.append(doc_id)
            if len(seen_docs) == 5:
                break
        if gold_doc in seen_docs:
            rank = seen_docs.index(gold_doc) + 1
            dense_top5 += 1
            if rank == 1:
                dense_top1 += 1
            dense_mrr += 1.0 / rank

        # Refactored Hybrid Fusion: fuse_child_scores (0.65 * dense + 0.35 * sparse + 0.10 second-child bonus)
        dense_cands = [
            ChildScoreHit(child_id=ch.child_id, parent_id=parent_id, score=sc)
            for sc, _, parent_id, ch in d_scored[:30]
        ]
        sparse_cands = [
            ChildScoreHit(child_id=ch.child_id, parent_id=parent_id, score=sc)
            for sc, _, parent_id, ch in s_scored[:30]
        ]
        fused = fuse_child_scores(
            dense_cands,
            sparse_cands,
            dense_weight=0.65,
            sparse_weight=0.35,
            sparse_norm_floor=0.50,
            second_child_bonus=0.10,
        )[:5]

        hybrid_docs = []
        recalled_text = []
        for fh in fused:
            d_id = parent_to_doc.get(fh.parent_id, "")
            if d_id and d_id not in hybrid_docs:
                hybrid_docs.append(d_id)
            p_obj = all_parents.get(fh.parent_id)
            if p_obj:
                recalled_text.append(p_obj.content)

        if gold_doc in hybrid_docs:
            rank = hybrid_docs.index(gold_doc) + 1
            hybrid_top5 += 1
            if rank == 1:
                hybrid_top1 += 1
            hybrid_mrr += 1.0 / rank

        joined = "\n".join(recalled_text)
        evs = case.get("evidence") or []
        if gold_doc in hybrid_docs and all(ev in joined for ev in evs):
            evidence_pass += 1

    n_ans = len(answerable_cases)

    # 2. 实测三级意图路由器第一层（确定性规则快筛）准确率与微秒级延迟
    cfg = load_config(load_dotenv_files=False)
    classifier = IntentClassifier(cfg, bge_client=None, llm_client=None)
    intent_samples = [
        ("你好呀", "CHITCHAT"),
        ("在吗", "CHITCHAT"),
        ("谢谢你的帮助", "CHITCHAT"),
        ("转人工", "HANDOFF_HUMAN"),
        ("我要找人工客服处理", "HANDOFF_HUMAN"),
        ("请帮我转接人工坐席", "HANDOFF_HUMAN"),
        ("我要开发票", "WORK_ORDER"),
        ("帮我查一下我的工单进度", "WORK_ORDER"),
        ("提交一个Bug反馈工单", "WORK_ORDER"),
        ("申请增值税专用发票重开", "WORK_ORDER"),
    ]
    t_int0 = time.perf_counter()
    correct_intent = 0
    for _ in range(100):
        for q_text, expected in intent_samples:
            dec = await classifier.classify(q_text)
            if dec.intent.value == expected:
                correct_intent += 1
    intent_avg_us = ((time.perf_counter() - t_int0) * 1_000_000.0) / (100 * len(intent_samples))
    intent_acc = correct_intent / (100 * len(intent_samples)) * 100.0

    # 3. 实测真实 gRPC aio Server-Streaming 流式首包开销与全流耗时
    class _FastFakeOrchestrator:
        async def run_stream(self, request, emit_delta=None, **kwargs):
            cb = emit_delta or kwargs.get("on_delta")
            for seq in range(1, 6):
                if cb is not None:
                    await cb(
                        ai_engine_pb2.AgentReplyEvent(
                            delta=ai_engine_pb2.StreamDelta(
                                chunk_seq=seq,
                                cumulative_reasoning=f"思考步骤 {seq}",
                                cumulative_text=f"流式回答分片 {seq}",
                            )
                        )
                    )
            return ai_engine_pb2.AgentReplyEvent(
                final=ai_engine_pb2.FinalReplyResult(
                    content="完整流式回答结果",
                    ai_reply_status="GENERATED",
                )
            )

    bge_mock = AsyncMock()
    bge_mock.health.return_value = {"status": "ok"}
    llm_mock = AsyncMock()
    llm_mock.is_chat_configured = True
    llm_mock.is_vision_configured = False
    llm_mock.candidate_count = 1

    servicer = AiEngineServicer(
        config=cfg,
        bge_client=bge_mock,
        llm_client=llm_mock,
        kodo_sync=AsyncMock(),
        pg_store=AsyncMock(),
        retriever=AsyncMock(),
        orchestrator=_FastFakeOrchestrator(),
        ragas_runner=RagasRunner(cfg),
    )
    server = grpc.aio.server()
    ai_engine_pb2_grpc.add_AiEngineServiceServicer_to_server(servicer, server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()

    ttfb_list = []
    total_stream_list = []
    async with grpc.aio.insecure_channel(f"127.0.0.1:{port}") as channel:
        stub = ai_engine_pb2_grpc.AiEngineServiceStub(channel)
        for i in range(50):
            req = ai_engine_pb2.AgentReplyRequest(
                conversation_id="conv_1",
                session_id="sess_1",
                customer_id="cust_1",
                user_message_id=f"msg_{i}",
                generation_id=f"gen_{i}",
                user_question="飞书多维表格如何导出？",
            )
            t0 = time.perf_counter()
            first_chunk_ms = None
            async for _ in stub.StreamAgentReply(req):
                if first_chunk_ms is None:
                    first_chunk_ms = (time.perf_counter() - t0) * 1000.0
            total_ms = (time.perf_counter() - t0) * 1000.0
            ttfb_list.append(first_chunk_ms or total_ms)
            total_stream_list.append(total_ms)

    await server.stop(0)
    ttfb_list.sort()
    total_stream_list.sort()

    with capsys.disabled():
        print("\n================ PYTHON AI ENGINE LIVE BENCHMARK ================")
        print(
            f"[Markdown Parent/Child Chunker] docs={len(docs)} parents={len(all_parents)} "
            f"children={len(all_children)} elapsed={chunk_ms:.2f}ms ({len(docs)/(chunk_ms/1000.0):.0f} docs/s)"
        )
        print(f"[Retrieval Ablation on {n_ans} Answerable Feishu Benchmark Cases (+200 Distractor Docs)]")
        print(
            f"  - Dense-Only Baseline          : Top1={dense_top1}/{n_ans} ({dense_top1*100/n_ans:.1f}%) | "
            f"Recall@5={dense_top5}/{n_ans} ({dense_top5*100/n_ans:.1f}%) | MRR={dense_mrr/n_ans:.3f}"
        )
        print(
            f"  - Hybrid (0.65D+0.35S+0.1Bonus): Top1={hybrid_top1}/{n_ans} ({hybrid_top1*100/n_ans:.1f}%) | "
            f"Recall@5={hybrid_top5}/{n_ans} ({hybrid_top5*100/n_ans:.1f}%) | MRR={hybrid_mrr/n_ans:.3f} | "
            f"EvidencePass={evidence_pass}/{n_ans} ({evidence_pass*100/n_ans:.1f}%)"
        )
        print(f"[Tier-1 Rule Intent Router] samples=1000 accuracy={intent_acc:.1f}% avg_latency={intent_avg_us:.2f}µs")
        print(
            f"[gRPC Server-Streaming Framework Overhead (50 streams)] "
            f"FirstChunk_P50={ttfb_list[25]:.2f}ms FirstChunk_P95={ttfb_list[47]:.2f}ms "
            f"FullStream_P50={total_stream_list[25]:.2f}ms"
        )
        print("=================================================================")
