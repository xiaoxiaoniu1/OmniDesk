"""Centralized configuration loader for OmniDesk Python AI Engine."""
from __future__ import annotations

import math
import os
from collections.abc import Mapping
from dataclasses import dataclass, field, fields
from pathlib import Path

from dotenv import dotenv_values

AI_PYTHON_ROOT = Path(__file__).resolve().parents[1]
REPO_ROOT = AI_PYTHON_ROOT.parent

DEFAULT_VISION_MODELS = [
    "doubao-seed-2-1-lite-260915",
    "doubao-seed-2-1-turbo-260628",
    "doubao-seed-2-1-pro-260915",
]


@dataclass(slots=True)
class AppConfig:
    """Typed runtime configuration for AI Engine services."""

    # Primary Chat LLM (DeepSeek OpenAI-compatible)
    llm_base_url: str = "https://api.deepseek.com"
    llm_model: str = "deepseek-chat"
    llm_api_key: str = field(default="", repr=False)
    llm_timeout_seconds: float = 90.0
    llm_thinking_enabled: bool = True
    llm_planning_disable_thinking: bool = True

    # Fallback Chat LLM (Volcengine Ark / multi-key rotation)
    llm_fallback_enabled: bool = False
    llm_fallback_base_url: str = "https://ark.cn-beijing.volces.com/api/v3"
    llm_fallback_model: str = "deepseek-v4-1-flash-261017"
    llm_fallback_api_keys: list[str] = field(default_factory=list, repr=False)
    llm_fallback_cooldown_seconds: float = 120.0
    llm_fallback_timeout_seconds: float = 90.0

    # Vision Multimodal LLM (Volcengine Ark model fallback chain)
    vision_llm_base_url: str = "https://ark.cn-beijing.volces.com/api/v3"
    vision_llm_models: list[str] = field(default_factory=lambda: list(DEFAULT_VISION_MODELS))
    vision_llm_api_key: str = field(default="", repr=False)
    vision_llm_timeout_seconds: float = 60.0
    vision_batch_size: int = 4

    # RAGAS Judge (independent credentials)
    ragas_judge_base_url: str = "https://ark.cn-beijing.volces.com/api/v3"
    ragas_judge_model: str = "doubao-seed-2-1-pro-260915"
    ragas_judge_api_key: str = field(default="", repr=False)
    ragas_judge_mode: str = "json"
    ragas_judge_disable_thinking: bool = True
    ragas_cache_dir: Path = field(default_factory=lambda: REPO_ROOT / "data" / "ragas" / "cache")

    # PostgreSQL + pgvector
    pg_dsn: str = field(default="postgresql://rag_user:rag_password@127.0.0.1:15432/customer_service_rag", repr=False)
    pg_max_pool_size: int = 10
    pg_ivfflat_lists: int = 0
    pg_ivfflat_probes: int = 10

    # Local BGE Models Service (:18080)
    rag_models_base_url: str = "http://127.0.0.1:18080"
    rag_embed_model: str = "BAAI/bge-m3"
    rag_embed_dim: int = 1024
    rag_embed_batch_size: int = 32
    rag_embed_timeout_seconds: float = 5.0
    rag_embed_ingest_timeout_seconds: float = 60.0
    rag_sparse_min_weight: float = 0.05
    rag_sparse_max_terms: int = 256
    rag_rerank_model: str = "BAAI/bge-reranker-v2-m3"
    rag_rerank_max_candidates: int = 12
    rag_rerank_timeout_seconds: float = 5.0

    # Hybrid RAG chunking & fusion parameters
    rag_top_k: int = 5
    rag_candidate_top_k: int = 20
    rag_dense_top_k: int = 30
    rag_sparse_top_k: int = 30
    rag_similarity_threshold: float = 0.38
    rag_dense_weight: float = 0.65
    rag_sparse_weight: float = 0.35
    rag_sparse_norm_floor: float = 0.50
    rag_second_child_bonus: float = 0.10
    rag_parent_target_chars: int = 1000
    rag_parent_max_chars: int = 1400
    rag_child_target_chars: int = 300
    rag_child_max_chars: int = 400
    rag_child_overlap_chars: int = 50
    rag_query_rewrite_enabled: bool = True

    # Knowledge cache & Qiniu Kodo sync
    knowledge_source_dir: Path = field(default_factory=lambda: REPO_ROOT / "data" / "knowledge-cache")
    knowledge_object_prefix: str = "knowledge/feishu/v1/"
    qiniu_kodo_enabled: bool = False
    qiniu_kodo_access_key: str = field(default="", repr=False)
    qiniu_kodo_secret_key: str = field(default="", repr=False)
    qiniu_kodo_bucket: str = "zhinengkefu"
    qiniu_kodo_region: str = "z2"
    qiniu_kodo_domain: str = ""
    qiniu_kodo_allow_http: bool = False

    # gRPC endpoints
    go_tool_grpc_addr: str = "127.0.0.1:50052"
    ai_grpc_host: str = "0.0.0.0"
    ai_grpc_port: int = 50051

    # Agent & Intent orchestration
    agent_max_steps: int = 3
    agent_max_tool_calls_per_step: int = 3
    agent_tool_timeout_seconds: float = 8.0
    agent_history_char_budget: int = 12000
    agent_message_max_length: int = 4000
    intent_rule_fast_path_enabled: bool = True
    intent_bert_enabled: bool = True
    intent_bert_timeout_seconds: float = 0.6
    intent_bert_domain_threshold: float = 0.70
    intent_bert_general_threshold: float = 0.30
    intent_llm_timeout_seconds: float = 2.5
    intent_llm_max_tokens: int = 80

    @property
    def rag_embedding_url(self) -> str:
        return self.rag_models_base_url.rstrip("/") + "/v1/embeddings"


# Other count/size settings are positive integers.
_MINIMUM = {
    "pg_ivfflat_lists": 0,
    "rag_parent_target_chars": 100,
    "rag_parent_max_chars": 200,
    "rag_child_target_chars": 50,
    "rag_child_max_chars": 80,
    "rag_child_overlap_chars": 0,
    "agent_history_char_budget": 500,
    "agent_message_max_length": 200,
    "intent_llm_max_tokens": 32,
}
_FLAGS = {"true": True, "yes": True, "on": True, "1": True,
          "false": False, "no": False, "off": False, "0": False}


def _parse_setting(name: str, raw: str, default: object) -> object:
    """Use the declared default as the type and fallback for an environment override."""
    if not raw:
        return default
    if isinstance(default, bool):
        return _FLAGS.get(raw.lower(), default)
    if isinstance(default, int):
        value = int(raw)
        if name == "ai_grpc_port":
            return value if 0 <= value <= 65535 else default
        return max(_MINIMUM.get(name, 1), value)
    if isinstance(default, float):
        number = float(raw)
        if not math.isfinite(number) or (name.endswith("_timeout_seconds") and number <= 0):
            return default
        return number
    if isinstance(default, list):
        values = (part.strip() for part in raw.split(","))
        return list(dict.fromkeys(v for v in values if v and not v.startswith("${"))) or default
    if isinstance(default, Path):
        path = Path(raw)
        return path if path.is_absolute() else (AI_PYTHON_ROOT / path).resolve()
    if name.endswith("_base_url"):
        return raw.rstrip("/")
    if name == "ragas_judge_mode":
        return raw.lower() if raw.lower() in {"json", "md_json"} else default
    if name.endswith("_key") and raw.startswith("${") and raw.endswith("}"):
        return ""
    return raw


def load_config(
    environ: Mapping[str, str] | None = None,
    *,
    load_dotenv_files: bool = True,
    extra_dotenv_paths: list[Path] | None = None,
) -> AppConfig:
    """Overlay repo, service, cwd and extra dotenv files, then the selected environment."""
    merged: dict[str, str] = {}
    if load_dotenv_files:
        paths = [REPO_ROOT / ".env", AI_PYTHON_ROOT / ".env", Path.cwd() / ".env"]
        for path in [*dict.fromkeys(paths), *(extra_dotenv_paths or [])]:
            if path.is_file():
                merged.update((k, v) for k, v in dotenv_values(path).items() if v is not None)
    merged.update(os.environ if environ is None else environ)

    config = AppConfig()
    for setting in fields(config):
        name = setting.name
        raw = merged.get(name.upper())
        if raw is not None:
            try:
                value = _parse_setting(name, raw.strip(), getattr(config, name))
            except ValueError:
                continue  # Keep this field's default for malformed numeric overrides.
            setattr(config, name, value)
    return config
