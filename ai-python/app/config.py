"""Centralized configuration loader for OmniDesk Python AI Engine."""
from __future__ import annotations

from dataclasses import dataclass, field
import os
from pathlib import Path
from typing import Mapping

from dotenv import dotenv_values

AI_PYTHON_ROOT = Path(__file__).resolve().parents[1]
REPO_ROOT = AI_PYTHON_ROOT.parent


def _parse_bool(raw: str | None, default: bool) -> bool:
    if raw is None:
        return default
    val = raw.strip().lower()
    if val in ("1", "true", "yes", "on"):
        return True
    if val in ("0", "false", "no", "off"):
        return False
    return default


def _parse_int(raw: str | None, default: int) -> int:
    if raw is None or not raw.strip():
        return default
    try:
        return int(raw.strip())
    except ValueError:
        return default


def _parse_float(raw: str | None, default: float) -> float:
    if raw is None or not raw.strip():
        return default
    try:
        return float(raw.strip())
    except ValueError:
        return default


def _parse_csv(raw: str | None, default: list[str] | None = None) -> list[str]:
    if raw is None:
        return list(default) if default else []
    items: list[str] = []
    seen: set[str] = set()
    for part in raw.split(","):
        cleaned = part.strip()
        if cleaned and not cleaned.startswith("${") and cleaned not in seen:
            seen.add(cleaned)
            items.append(cleaned)
    if not items and default is not None and not raw.strip():
        return list(default)
    return items


def _clean_secret(raw: str | None) -> str:
    if raw is None:
        return ""
    val = raw.strip()
    if val.startswith("${") and val.endswith("}"):
        return ""
    return val


def _resolve_dir(raw_path: str, base_dir: Path = AI_PYTHON_ROOT) -> Path:
    candidate = Path(raw_path)
    if candidate.is_absolute():
        return candidate
    return (base_dir / candidate).resolve()


DEFAULT_VISION_MODELS = [
    "doubao-seed-2-1-lite-260915",
    "doubao-seed-2-1-turbo-260628",
    "doubao-seed-2-1-pro-260915",
]


@dataclass(slots=True)
class AppConfig:
    """Immutable-style runtime configuration for AI Engine services."""

    # Primary Chat LLM (DeepSeek OpenAI-compatible)
    llm_base_url: str = "https://api.deepseek.com"
    llm_model: str = "deepseek-chat"
    llm_api_key: str = ""
    llm_timeout_seconds: float = 90.0
    llm_thinking_enabled: bool = True
    llm_planning_disable_thinking: bool = True

    # Fallback Chat LLM (Volcengine Ark / multi-key rotation)
    llm_fallback_enabled: bool = False
    llm_fallback_base_url: str = "https://ark.cn-beijing.volces.com/api/v3"
    llm_fallback_model: str = "deepseek-v4-1-flash-261017"
    llm_fallback_api_keys: list[str] = field(default_factory=list)
    llm_fallback_cooldown_seconds: float = 120.0
    llm_fallback_timeout_seconds: float = 90.0

    # Vision Multimodal LLM (Volcengine Ark model fallback chain)
    vision_llm_base_url: str = "https://ark.cn-beijing.volces.com/api/v3"
    vision_llm_models: list[str] = field(default_factory=lambda: list(DEFAULT_VISION_MODELS))
    vision_llm_api_key: str = ""
    vision_llm_timeout_seconds: float = 60.0
    vision_batch_size: int = 4

    # RAGAS Judge (independent credentials)
    ragas_judge_base_url: str = "https://ark.cn-beijing.volces.com/api/v3"
    ragas_judge_model: str = "doubao-seed-2-1-pro-260915"
    ragas_judge_api_key: str = ""
    ragas_judge_mode: str = "json"
    ragas_judge_disable_thinking: bool = True
    ragas_cache_dir: Path = field(default_factory=lambda: REPO_ROOT / "data" / "ragas" / "cache")

    # PostgreSQL + pgvector
    pg_dsn: str = "postgresql://rag_user:rag_password@127.0.0.1:15432/customer_service_rag"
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
    knowledge_source_dir: Path = field(default_factory=lambda: (AI_PYTHON_ROOT / "../data/knowledge-cache").resolve())
    knowledge_object_prefix: str = "knowledge/feishu/v1/"
    qiniu_kodo_enabled: bool = False
    qiniu_kodo_access_key: str = ""
    qiniu_kodo_secret_key: str = ""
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


def load_config(
    environ: Mapping[str, str] | None = None,
    *,
    load_dotenv_files: bool = True,
    extra_dotenv_paths: list[Path] | None = None,
) -> AppConfig:
    """Load configuration from `../.env`, `.env`, and environment variables.

    Precedence (lowest to highest):
    1. Repo root `../.env`
    2. Local `ai-python/.env` (and any `extra_dotenv_paths`)
    3. Explicit `environ` mapping (defaults to `os.environ`)
    """
    merged: dict[str, str] = {}
    if load_dotenv_files:
        dotenv_candidates = [
            REPO_ROOT / ".env",
            AI_PYTHON_ROOT / ".env",
        ]
        cwd_env = Path.cwd() / ".env"
        if cwd_env not in dotenv_candidates:
            dotenv_candidates.append(cwd_env)
        if extra_dotenv_paths:
            dotenv_candidates.extend(extra_dotenv_paths)
        for env_path in dotenv_candidates:
            if env_path.is_file():
                for key, val in dotenv_values(env_path).items():
                    if key and val is not None:
                        merged[key] = val

    active_env = os.environ if environ is None else environ
    for key, val in active_env.items():
        if val is not None:
            merged[key] = val

    def get(name: str, default: str = "") -> str:
        raw = merged.get(name)
        if raw is None or raw == "":
            return default
        return raw.strip()

    rag_models_base = get("RAG_MODELS_BASE_URL", "http://127.0.0.1:18080").rstrip("/")
    judge_mode = get("RAGAS_JUDGE_MODE", "json").lower()
    if judge_mode not in ("json", "md_json"):
        judge_mode = "json"

    raw_source_dir = get("KNOWLEDGE_SOURCE_DIR", "../data/knowledge-cache")
    raw_cache_dir = get("RAGAS_CACHE_DIR", str(REPO_ROOT / "data" / "ragas" / "cache"))

    vision_models = _parse_csv(merged.get("VISION_LLM_MODELS"), default=DEFAULT_VISION_MODELS)
    if not vision_models:
        vision_models = list(DEFAULT_VISION_MODELS)

    return AppConfig(
        llm_base_url=get("LLM_BASE_URL", "https://api.deepseek.com").rstrip("/"),
        llm_model=get("LLM_MODEL", "deepseek-chat"),
        llm_api_key=_clean_secret(merged.get("LLM_API_KEY")),
        llm_timeout_seconds=_parse_float(merged.get("LLM_TIMEOUT_SECONDS"), 90.0),
        llm_thinking_enabled=_parse_bool(merged.get("LLM_THINKING_ENABLED"), True),
        llm_planning_disable_thinking=_parse_bool(merged.get("LLM_PLANNING_DISABLE_THINKING"), True),
        llm_fallback_enabled=_parse_bool(merged.get("LLM_FALLBACK_ENABLED"), False),
        llm_fallback_base_url=get("LLM_FALLBACK_BASE_URL", "https://ark.cn-beijing.volces.com/api/v3").rstrip("/"),
        llm_fallback_model=get("LLM_FALLBACK_MODEL", "deepseek-v4-1-flash-261017"),
        llm_fallback_api_keys=_parse_csv(merged.get("LLM_FALLBACK_API_KEYS")),
        llm_fallback_cooldown_seconds=_parse_float(merged.get("LLM_FALLBACK_COOLDOWN_SECONDS"), 120.0),
        llm_fallback_timeout_seconds=_parse_float(merged.get("LLM_FALLBACK_TIMEOUT_SECONDS"), 90.0),
        vision_llm_base_url=get("VISION_LLM_BASE_URL", "https://ark.cn-beijing.volces.com/api/v3").rstrip("/"),
        vision_llm_models=vision_models,
        vision_llm_api_key=_clean_secret(merged.get("VISION_LLM_API_KEY")),
        vision_llm_timeout_seconds=_parse_float(merged.get("VISION_LLM_TIMEOUT_SECONDS"), 60.0),
        vision_batch_size=max(1, _parse_int(merged.get("VISION_BATCH_SIZE"), 4)),
        ragas_judge_base_url=get("RAGAS_JUDGE_BASE_URL", "https://ark.cn-beijing.volces.com/api/v3").rstrip("/"),
        ragas_judge_model=get("RAGAS_JUDGE_MODEL", "doubao-seed-2-1-pro-260915"),
        ragas_judge_api_key=_clean_secret(merged.get("RAGAS_JUDGE_API_KEY")),
        ragas_judge_mode=judge_mode,
        ragas_judge_disable_thinking=_parse_bool(merged.get("RAGAS_JUDGE_DISABLE_THINKING"), True),
        ragas_cache_dir=_resolve_dir(raw_cache_dir),
        pg_dsn=get("PG_DSN", "postgresql://rag_user:rag_password@127.0.0.1:15432/customer_service_rag"),
        pg_max_pool_size=max(1, _parse_int(merged.get("PG_MAX_POOL_SIZE"), 10)),
        pg_ivfflat_lists=max(0, _parse_int(merged.get("PG_IVFFLAT_LISTS"), 0)),
        pg_ivfflat_probes=max(1, _parse_int(merged.get("PG_IVFFLAT_PROBES"), 10)),
        rag_models_base_url=rag_models_base,
        rag_embed_model=get("RAG_EMBED_MODEL", "BAAI/bge-m3"),
        rag_embed_dim=max(1, _parse_int(merged.get("RAG_EMBED_DIM"), 1024)),
        rag_embed_batch_size=max(1, _parse_int(merged.get("RAG_EMBED_BATCH_SIZE"), 32)),
        rag_embed_timeout_seconds=_parse_float(merged.get("RAG_EMBED_TIMEOUT_SECONDS"), 5.0),
        rag_embed_ingest_timeout_seconds=_parse_float(merged.get("RAG_EMBED_INGEST_TIMEOUT_SECONDS"), 60.0),
        rag_sparse_min_weight=_parse_float(merged.get("RAG_SPARSE_MIN_WEIGHT"), 0.05),
        rag_sparse_max_terms=max(1, _parse_int(merged.get("RAG_SPARSE_MAX_TERMS"), 256)),
        rag_rerank_model=get("RAG_RERANK_MODEL", "BAAI/bge-reranker-v2-m3"),
        rag_rerank_max_candidates=max(1, _parse_int(merged.get("RAG_RERANK_MAX_CANDIDATES"), 12)),
        rag_rerank_timeout_seconds=_parse_float(merged.get("RAG_RERANK_TIMEOUT_SECONDS"), 5.0),
        rag_top_k=max(1, _parse_int(merged.get("RAG_TOP_K"), 5)),
        rag_candidate_top_k=max(1, _parse_int(merged.get("RAG_CANDIDATE_TOP_K"), 20)),
        rag_dense_top_k=max(1, _parse_int(merged.get("RAG_DENSE_TOP_K"), 30)),
        rag_sparse_top_k=max(1, _parse_int(merged.get("RAG_SPARSE_TOP_K"), 30)),
        rag_similarity_threshold=_parse_float(merged.get("RAG_SIMILARITY_THRESHOLD"), 0.38),
        rag_dense_weight=_parse_float(merged.get("RAG_DENSE_WEIGHT"), 0.65),
        rag_sparse_weight=_parse_float(merged.get("RAG_SPARSE_WEIGHT"), 0.35),
        rag_sparse_norm_floor=_parse_float(merged.get("RAG_SPARSE_NORM_FLOOR"), 0.50),
        rag_second_child_bonus=_parse_float(merged.get("RAG_SECOND_CHILD_BONUS"), 0.10),
        rag_parent_target_chars=max(100, _parse_int(merged.get("RAG_PARENT_TARGET_CHARS"), 1000)),
        rag_parent_max_chars=max(200, _parse_int(merged.get("RAG_PARENT_MAX_CHARS"), 1400)),
        rag_child_target_chars=max(50, _parse_int(merged.get("RAG_CHILD_TARGET_CHARS"), 300)),
        rag_child_max_chars=max(80, _parse_int(merged.get("RAG_CHILD_MAX_CHARS"), 400)),
        rag_child_overlap_chars=max(0, _parse_int(merged.get("RAG_CHILD_OVERLAP_CHARS"), 50)),
        rag_query_rewrite_enabled=_parse_bool(merged.get("RAG_QUERY_REWRITE_ENABLED"), True),
        knowledge_source_dir=_resolve_dir(raw_source_dir),
        knowledge_object_prefix=get("KNOWLEDGE_OBJECT_PREFIX", "knowledge/feishu/v1/"),
        qiniu_kodo_enabled=_parse_bool(merged.get("QINIU_KODO_ENABLED"), False),
        qiniu_kodo_access_key=_clean_secret(merged.get("QINIU_KODO_ACCESS_KEY")),
        qiniu_kodo_secret_key=_clean_secret(merged.get("QINIU_KODO_SECRET_KEY")),
        qiniu_kodo_bucket=get("QINIU_KODO_BUCKET", "zhinengkefu"),
        qiniu_kodo_region=get("QINIU_KODO_REGION", "z2"),
        qiniu_kodo_domain=get("QINIU_KODO_DOMAIN", ""),
        qiniu_kodo_allow_http=_parse_bool(merged.get("QINIU_KODO_ALLOW_HTTP"), False),
        go_tool_grpc_addr=get("GO_TOOL_GRPC_ADDR", "127.0.0.1:50052"),
        ai_grpc_host=get("AI_GRPC_HOST", "0.0.0.0"),
        ai_grpc_port=_parse_int(merged.get("AI_GRPC_PORT"), 50051),
        agent_max_steps=max(1, _parse_int(merged.get("AGENT_MAX_STEPS"), 3)),
        agent_max_tool_calls_per_step=max(1, _parse_int(merged.get("AGENT_MAX_TOOL_CALLS_PER_STEP"), 3)),
        agent_tool_timeout_seconds=_parse_float(merged.get("AGENT_TOOL_TIMEOUT_SECONDS"), 8.0),
        agent_history_char_budget=max(500, _parse_int(merged.get("AGENT_HISTORY_CHAR_BUDGET"), 12000)),
        agent_message_max_length=max(200, _parse_int(merged.get("AGENT_MESSAGE_MAX_LENGTH"), 4000)),
        intent_rule_fast_path_enabled=_parse_bool(merged.get("INTENT_RULE_FAST_PATH_ENABLED"), True),
        intent_bert_enabled=_parse_bool(merged.get("INTENT_BERT_ENABLED"), True),
        intent_bert_timeout_seconds=_parse_float(merged.get("INTENT_BERT_TIMEOUT_SECONDS"), 0.6),
        intent_bert_domain_threshold=_parse_float(merged.get("INTENT_BERT_DOMAIN_THRESHOLD"), 0.70),
        intent_bert_general_threshold=_parse_float(merged.get("INTENT_BERT_GENERAL_THRESHOLD"), 0.30),
        intent_llm_timeout_seconds=_parse_float(merged.get("INTENT_LLM_TIMEOUT_SECONDS"), 2.5),
        intent_llm_max_tokens=max(32, _parse_int(merged.get("INTENT_LLM_MAX_TOKENS"), 80)),
    )
