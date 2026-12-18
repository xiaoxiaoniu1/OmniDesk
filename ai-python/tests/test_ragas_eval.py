"""Tests for RAGAS 0.4.4 judge fingerprint, factory wiring, white-box audit, and batch scoring."""
from __future__ import annotations

import json
import logging
from pathlib import Path
import types

import instructor
from openai import AsyncOpenAI
import pytest
from ragas.embeddings.base import BaseRagasEmbedding
from ragas.llms import llm_factory

from app.config import load_config
from app.eval.ragas_runner import (
    ALL_METRICS,
    METRIC_AUDIT,
    RagasRunner,
    build_ragas_embeddings,
    build_scorers,
    judge_llm_kwargs,
    judge_settings_from_config,
    judge_signature,
    metric_arguments,
)
from omnidesk.ai.v1 import ai_engine_pb2


def test_judge_signature_fingerprint_determinism_and_secret_isolation(tmp_path: Path) -> None:
    # Missing RAGAS_JUDGE_API_KEY must NEVER borrow LLM_API_KEY or VISION_LLM_API_KEY
    cfg_no_judge = load_config(
        environ={
            "LLM_API_KEY": "sk-chat-secret",
            "VISION_LLM_API_KEY": "sk-vision-secret",
            "RAGAS_CACHE_DIR": str(tmp_path),
        },
        load_dotenv_files=False,
    )
    settings_no_judge = judge_settings_from_config(cfg_no_judge)
    assert settings_no_judge["api_key"] == ""

    s1 = dict(settings_no_judge, api_key="sk-judge-secret-1", ragas_version="0.4.4")
    s2 = dict(settings_no_judge, api_key="sk-judge-secret-2", ragas_version="0.4.4")

    sig_left = judge_signature(s1, ["faithfulness"])
    sig_right = judge_signature(s2, ["factual_correctness", "context_recall"])

    assert sig_left["fingerprint"] == sig_right["fingerprint"]
    assert len(sig_left["fingerprint"]) == 64
    assert "sk-judge-secret" not in json.dumps(sig_left)
    assert sig_left["factual_correctness"] == {"mode": "f1", "atomicity": "low", "coverage": "high"}

    # Changing judge model must change the SHA-256 fingerprint
    sig_diff = judge_signature(dict(s1, model="another-judge-model"))
    assert sig_diff["fingerprint"] != sig_left["fingerprint"]


def test_real_ragas_044_factory_embeddings_and_scorers_wiring(tmp_path: Path) -> None:
    cfg = load_config(
        environ={
            "RAGAS_JUDGE_API_KEY": "sk-test-judge",
            "RAGAS_JUDGE_BASE_URL": "https://ark.cn-beijing.volces.com/api/v3",
            "RAGAS_JUDGE_MODEL": "doubao-seed-2-1-pro-260915",
            "RAGAS_CACHE_DIR": str(tmp_path),
        },
        load_dotenv_files=False,
    )
    runner = RagasRunner(cfg)
    cache1 = runner._get_cache("fp-bucket")
    cache2 = runner._get_cache("fp-bucket")
    assert cache1 is cache2

    emb = build_ragas_embeddings(cfg.rag_embedding_url, cfg.rag_embed_model)
    assert isinstance(emb, BaseRagasEmbedding)

    kwargs = judge_llm_kwargs(runner.settings, instructor.Mode.JSON, cache=cache1)
    assert kwargs["extra_body"] == {"thinking": {"type": "disabled"}}

    client = AsyncOpenAI(api_key="sk-test", base_url=cfg.ragas_judge_base_url)
    llm = llm_factory(cfg.ragas_judge_model, client=client, **kwargs)
    scorers = build_scorers(llm, emb, list(ALL_METRICS))
    assert set(scorers.keys()) == set(ALL_METRICS)


async def test_ragas_batch_scoring_whitebox_audit_null_metrics_and_error_masking(tmp_path: Path) -> None:
    cfg = load_config(
        environ={
            "RAGAS_JUDGE_API_KEY": "sk-secret-judge-key",
            "RAGAS_CACHE_DIR": str(tmp_path),
        },
        load_dotenv_files=False,
    )
    runner = RagasRunner(cfg)

    class AuditedFaithfulnessStub:
        async def ascore(self, **kwargs):
            audit = METRIC_AUDIT.get()
            assert audit is not None
            audit["statements"] = ["多维表格支持导出 Excel"]
            audit["verdicts"] = {"statements": [{"statement": "多维表格支持导出 Excel", "verdict": 1}]}
            return types.SimpleNamespace(value=0.91666666)

    class BrokenRelevancyStub:
        async def ascore(self, **kwargs):
            raise TimeoutError("sk-secret-judge-key sensitive user question leaked!")

    class ConstantScorerStub:
        def __init__(self, val: float) -> None:
            self.val = val

        async def ascore(self, **kwargs):
            return types.SimpleNamespace(value=self.val)

    scorers = {
        "faithfulness": AuditedFaithfulnessStub(),
        "response_relevancy": BrokenRelevancyStub(),
        "context_precision": ConstantScorerStub(1.0),
        "context_recall": ConstantScorerStub(0.85),
        "factual_correctness": ConstantScorerStub(0.88),
    }

    req = ai_engine_pb2.ScoreRagBatchRequest(
        metrics=list(ALL_METRICS),
        timeout_seconds=5.0,
        concurrency=2,
        samples=[
            # Sample 1: Full RAG_DOC sample WITH reference -> scores faithfulness, precision, recall, correctness; relevancy errors
            ai_engine_pb2.EvalSampleInput(
                id="s_full",
                user_input="多维表格如何导出？",
                response="多维表格支持导出 Excel。",
                retrieved_contexts=["多维表格右上角菜单支持导出 Excel。"],
                reference="在右上角菜单选择导出 Excel。",
                expected_behavior="ANSWER",
                status="GENERATED",
                actual_channel="RAG_DOC",
            ),
            # Sample 2: Online trace WITHOUT reference -> reference metrics go into `null_metrics`, NOT fake 0.0!
            ai_engine_pb2.EvalSampleInput(
                id="s_no_ref",
                user_input="无参考答案样本",
                response="多维表格支持导出 Excel。",
                retrieved_contexts=["多维表格支持导出 Excel。"],
                reference="",
                expected_behavior="ANSWER",
                status="GENERATED",
                actual_channel="RAG_DOC",
            ),
            # Sample 3: NO_EVIDENCE sample -> review="MANUAL", all metrics in null_metrics
            ai_engine_pb2.EvalSampleInput(
                id="s_manual",
                user_input="超出范围的问题",
                response="请补充具体的操作目标。",
                expected_behavior="ANSWER",
                status="NO_EVIDENCE",
                actual_channel="NO_EVIDENCE",
            ),
        ],
    )

    log_messages: list[str] = []

    class CaptureHandler(logging.Handler):
        def emit(self, record: logging.LogRecord) -> None:
            log_messages.append(record.getMessage())

    handler = CaptureHandler()
    logging.getLogger("omnidesk.eval.ragas").addHandler(handler)
    try:
        resp = await runner.score_batch(req, scorers_override=scorers)
    finally:
        logging.getLogger("omnidesk.eval.ragas").removeHandler(handler)

    assert len(resp.judge_fingerprint) == 64
    assert "sk-secret-judge-key" not in resp.judge_config_json

    by_id = {r.id: r for r in resp.results}

    r_full = by_id["s_full"]
    assert pytest.approx(r_full.scores["faithfulness"], rel=1e-5) == 0.916667
    assert pytest.approx(r_full.scores["context_precision"], rel=1e-5) == 1.0
    assert pytest.approx(r_full.scores["context_recall"], rel=1e-5) == 0.85
    assert pytest.approx(r_full.scores["factual_correctness"], rel=1e-5) == 0.88
    assert "response_relevancy" not in r_full.scores
    assert "response_relevancy" in r_full.null_metrics
    assert r_full.errors["response_relevancy"] == "TimeoutError"
    details = json.loads(r_full.metric_details_json)
    assert details["faithfulness"]["statements"] == ["多维表格支持导出 Excel"]

    r_no_ref = by_id["s_no_ref"]
    assert "faithfulness" in r_no_ref.scores
    assert {"context_precision", "context_recall", "factual_correctness"}.issubset(set(r_no_ref.null_metrics))
    assert "context_recall" not in r_no_ref.scores

    r_manual = by_id["s_manual"]
    assert r_manual.review == "MANUAL"
    assert len(r_manual.scores) == 0
    assert set(r_manual.null_metrics) == set(ALL_METRICS)

    # Error logs must only contain exception type name, NEVER secret key or user question
    joined_logs = "\n".join(log_messages)
    assert "sk-secret-judge-key" not in joined_logs
    assert "sensitive user question" not in joined_logs

    # FAQ_DIRECT skips context metrics (`faithfulness`) while allowing `factual_correctness`
    faq_sample = RagasRunner._coerce_sample(
        {
            "id": "s_faq",
            "user_input": "问题",
            "response": "答案",
            "retrieved_contexts": ["片段"],
            "reference": "答案",
            "status": "FAQ",
            "actual_channel": "FAQ_DIRECT",
        }
    )
    assert metric_arguments("faithfulness", faq_sample) is None
    assert metric_arguments("factual_correctness", faq_sample) is not None
