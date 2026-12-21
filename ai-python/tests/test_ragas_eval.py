"""Tests for RAGAS 0.4.4 judge fingerprint, factory wiring, white-box audit, and batch scoring."""
from __future__ import annotations

import asyncio
import json
import logging
from pathlib import Path
import types
from typing import Any
from unittest.mock import AsyncMock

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


def _sample(key: str) -> ai_engine_pb2.EvalSampleInput:
    return ai_engine_pb2.EvalSampleInput(
        id=key, user_input=key, response="回答", reference="参考答案", retrieved_contexts=["依据"],
    )


async def test_native_metrics_use_correct_formula_and_collect_judge_decisions() -> None:
    """Drive real RAGAS collections with structured model fixtures and orthogonal answer vectors."""
    from ragas.metrics.collections import AnswerCorrectness, FactualCorrectness

    class Judge:
        async def agenerate(self, prompt: str, response_model: type) -> Any:
            verdict = {"statement": "断言", "reason": "有依据", "verdict": 1}
            fixtures = {
                "StatementGeneratorOutput": {"statements": ["断言"]},
                "NLIStatementOutput": {"statements": [verdict]},
                "ClaimDecompositionOutput": {"claims": ["断言"]},
                "ClassificationWithReason": {"TP": [verdict], "FP": [], "FN": []},
                "AnswerRelevanceOutput": {"question": "问题", "noncommittal": 0},
                "ContextPrecisionOutput": {"reason": "相关", "verdict": 1},
                "ContextRecallOutput": {"classifications": [{"statement": "断言", "reason": "相关", "attributed": 1}]},
            }
            return response_model(**fixtures[response_model.__name__])

    emb = build_ragas_embeddings("http://unused", "local")
    emb.aembed_text = AsyncMock(side_effect=lambda text: [0.0, 1.0] if text == "参考答案" else [1.0, 0.0])
    emb.aembed_texts = AsyncMock(side_effect=lambda texts: [[1.0, 0.0] for _ in texts])
    native = ["faithfulness", "answer_relevancy", "context_precision", "context_recall", "answer_correctness"]
    scorers = build_scorers(Judge(), emb, [*ALL_METRICS, *native])
    assert isinstance(scorers["answer_correctness"], AnswerCorrectness)
    assert isinstance(scorers["factual_correctness"], FactualCorrectness)
    runner = RagasRunner(load_config(load_dotenv_files=False))
    for names in (native, list(ALL_METRICS)):
        request = ai_engine_pb2.ScoreRagBatchRequest(samples=[_sample("问题")], metrics=names)
        response = await runner.score_batch(request, scorers_override=scorers)
        result = response.results[0]
        assert not result.errors and not result.null_metrics
        assert set(result.scores) == set(names)
        details = json.loads(result.metric_details_json)
        assert set(details["_metric_seconds"]) == set(names)
        assert details["faithfulness"]["statements"] == ["断言"]
        assert details["faithfulness"]["verdicts"]["statements"][0]["verdict"] == 1
        assert details[names[1]]["questions"][0]["noncommittal"] == 0
        assert details["context_precision"]["verdicts"][0]["verdict"] == 1
        assert details["context_recall"]["classifications"][0]["attributed"] == 1
        assert all(result.scores[n] == 1.0 for n in names[:4])
        if names == native:
            assert result.scores["answer_correctness"] == 0.75
            assert len(details["answer_correctness"]["classification"]["TP"]) == 1
        else:
            assert result.scores["factual_correctness"] == 1.0
            assert len(details["factual_correctness"]["verifications"]) == 2


async def test_batch_preserves_order_isolates_failed_metrics_and_audit() -> None:
    running = peak = 0

    class JudgeFailure(Exception):
        pass

    async def score(user_input: str, **kwargs: Any) -> float:
        nonlocal running, peak
        audit = METRIC_AUDIT.get()
        assert audit is not None
        audit["key"] = user_input
        running += 1
        peak = max(peak, running)
        try:
            await asyncio.sleep(0)
            if user_input == "bad":
                raise JudgeFailure("sensitive customer text")
            if user_input == "slow":
                await asyncio.Event().wait()
            if user_input == "invalid":
                return float("nan")
            if user_input == "broken-audit":
                audit["key"] = object()
            return 0.625
        finally:
            running -= 1

    keys = ["slow", "bad", "ok", "invalid", "broken-audit", "last"]
    req = ai_engine_pb2.ScoreRagBatchRequest(
        metrics=["faithfulness", "answer_relevancy", "faithfulness"], samples=[_sample(k) for k in keys],
        concurrency=2, timeout_seconds=0.05,
    )
    scorers = {
        "faithfulness": types.SimpleNamespace(ascore=score),
        "answer_relevancy": types.SimpleNamespace(ascore=AsyncMock(return_value=0.0)),
    }
    runner = RagasRunner(load_config(load_dotenv_files=False), scorers_factory=lambda names: scorers)
    response = await asyncio.wait_for(runner.score_batch(req), timeout=2)
    assert peak == 2 and running == 0
    assert METRIC_AUDIT.get() is None
    assert [row.id for row in response.results] == keys
    failures = {"bad": "JudgeFailure", "slow": "TimeoutError", "invalid": "ValueError"}
    for row in response.results:
        assert "answer_relevancy" in row.scores and row.scores["answer_relevancy"] == 0.0
        details = json.loads(row.metric_details_json)["faithfulness"]
        if row.id == "broken-audit":
            assert details == {"audit_error": "InvalidAudit"}
        else:
            assert details == {"key": row.id}
        if row.id in failures:
            assert list(row.null_metrics) == ["faithfulness"]
            assert dict(row.errors) == {"faithfulness": failures[row.id]}
            assert "faithfulness" not in row.scores
        else:
            assert row.scores["faithfulness"] == 0.625
    assert "sensitive customer text" not in str(response)


async def test_batch_cancel_stops_active_scorers_and_never_starts_queued_samples() -> None:
    entered = asyncio.Event()
    calls: list[str] = []
    stopped: set[str] = set()

    async def block(user_input: str, **kwargs: Any) -> None:
        calls.append(user_input)
        if len(calls) == 2:
            entered.set()
        try:
            await asyncio.Event().wait()
        finally:
            stopped.add(user_input)

    req = ai_engine_pb2.ScoreRagBatchRequest(
        metrics=["faithfulness"], samples=[_sample(str(i)) for i in range(20)], concurrency=2,
    )
    runner = RagasRunner(load_config(load_dotenv_files=False))
    task = asyncio.create_task(runner.score_batch(
        req, scorers_override={"faithfulness": types.SimpleNamespace(ascore=block)},
    ))
    await asyncio.wait_for(entered.wait(), 2)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(task, 2)
    assert sorted(calls) == ["0", "1"]
    assert stopped == {"0", "1"}
    assert METRIC_AUDIT.get() is None
