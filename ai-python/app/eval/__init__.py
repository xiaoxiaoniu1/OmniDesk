"""RAGAS 0.4.4 offline & online batch evaluation module."""
from __future__ import annotations

import os

os.environ.setdefault("RAGAS_DO_NOT_TRACK", "true")

from app.eval.ragas_runner import (  # noqa: E402
    ALL_METRICS, METRIC_AUDIT, EvalSampleData, RagasRunner, SampleEvalOutcome,
    build_ragas_embeddings, build_scorers, metric_arguments, score_samples_with_scorers,
)

__all__ = [
    "ALL_METRICS", "METRIC_AUDIT", "EvalSampleData", "RagasRunner", "SampleEvalOutcome",
    "build_ragas_embeddings", "build_scorers", "metric_arguments", "score_samples_with_scorers",
]
