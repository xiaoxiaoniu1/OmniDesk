"""本地 RAG 模型推理服务：托管 BAAI/bge-m3 (Dense + Sparse) 与 BAAI/bge-reranker-v2-m3。"""

from __future__ import annotations

import inspect
import logging
import os
import threading
import time
from contextlib import asynccontextmanager
from typing import Any, Callable

from fastapi import FastAPI, HTTPException
from pydantic import BaseModel, Field

logging.basicConfig(
    level=os.getenv("RAG_LOG_LEVEL", "INFO"),
    format="%(asctime)s %(levelname)s %(name)s - %(message)s",
)
logger = logging.getLogger("rag-models")


class EmbeddingRequest(BaseModel):
    model: str = Field(default="BAAI/bge-m3")
    input: str | list[str]
    return_dense: bool = Field(default=True)
    return_sparse: bool = Field(default=True)


class SparseTerm(BaseModel):
    index: int
    value: float


class EmbeddingItem(BaseModel):
    index: int
    embedding: list[float]
    sparse_embedding: list[SparseTerm] = Field(default_factory=list)


class EmbeddingResponse(BaseModel):
    model: str
    data: list[EmbeddingItem]


class RerankRequest(BaseModel):
    model: str = Field(default="BAAI/bge-reranker-v2-m3")
    query: str
    documents: list[str]
    top_n: int | None = Field(default=None, ge=1)


class RerankItem(BaseModel):
    index: int
    relevance_score: float


class RerankResponse(BaseModel):
    model: str
    results: list[RerankItem]


class ClassifyRequest(BaseModel):
    text: str
    previous_question: str = Field(default="")


class ClassifyResponse(BaseModel):
    model: str
    label: str
    domain_score: float
    general_score: float
    elapsed_ms: int


def resolve_device() -> str:
    configured = os.getenv("RAG_DEVICE", "auto").strip().lower()
    if configured and configured != "auto":
        return configured
    try:
        import torch
    except ModuleNotFoundError:
        return "cpu"

    if torch.cuda.is_available():
        return "cuda"
    if getattr(torch.backends, "mps", None) is not None and torch.backends.mps.is_available():
        return "mps"
    return "cpu"


def resolve_fp16(device: str) -> bool:
    raw = os.getenv("RAG_USE_FP16", "").strip().lower()
    if raw in ("1", "true", "yes"):
        return True
    if raw in ("0", "false", "no"):
        return False
    return device in ("cuda", "mps")


def _device_kwargs(cls: type, device: str) -> dict[str, Any]:
    """兼容 FlagEmbedding 不同版本的 device / devices 参数名。"""
    params = inspect.signature(cls.__init__).parameters
    if "devices" in params:
        return {"devices": [device]}
    if "device" in params:
        return {"device": device}
    return {}


def extract_sparse_terms(weights: dict[Any, Any] | None, tokenizer: Any = None) -> list[SparseTerm]:
    """把 BGE-M3 的 lexical_weights 转为整型 token_id 列表，供 PGVector 稀疏倒排表使用。"""
    if not weights:
        return []
    terms: list[SparseTerm] = []
    for raw_key, raw_val in weights.items():
        val = float(raw_val)
        if val <= 0.0:
            continue
        token_id: int | None = None
        if isinstance(raw_key, int):
            token_id = raw_key
        elif isinstance(raw_key, str):
            if raw_key.isdigit():
                token_id = int(raw_key)
            elif tokenizer is not None:
                converted = tokenizer.convert_tokens_to_ids(raw_key)
                if isinstance(converted, int) and converted >= 0:
                    token_id = converted
        if token_id is not None and token_id >= 0:
            terms.append(SparseTerm(index=token_id, value=val))
    terms.sort(key=lambda item: item.value, reverse=True)
    return terms


class LocalModelEngine:
    """统一管理 BGE-M3 与 BGE-Reranker-v2-M3 实例，并用锁保护 MPS/GPU 并发推理。"""

    def __init__(
        self,
        embed_model_name: str | None = None,
        rerank_model_name: str | None = None,
        intent_model_path: str | None = None,
        device: str | None = None,
        use_fp16: bool | None = None,
        embed_model: Any = None,
        rerank_model: Any = None,
        intent_model: Any = None,
        embed_max_length: int | None = None,
        embed_internal_batch_size: int | None = None,
        rerank_internal_batch_size: int | None = None,
        mps_empty_cache_every: int | None = None,
        mps_cache_cleaner: Callable[[], None] | None = None,
    ) -> None:
        self.embed_model_name = embed_model_name or os.getenv("RAG_EMBED_MODEL", "BAAI/bge-m3")
        self.rerank_model_name = rerank_model_name or os.getenv("RAG_RERANK_MODEL", "BAAI/bge-reranker-v2-m3")
        self.intent_model_path = (
            os.getenv("RAG_INTENT_MODEL_PATH", "").strip()
            if intent_model_path is None
            else intent_model_path.strip()
        )
        self.intent_max_length = max(64, int(os.getenv("RAG_INTENT_MAX_LENGTH", "256")))
        self.device = device or resolve_device()
        self.use_fp16 = resolve_fp16(self.device) if use_fp16 is None else use_fp16
        # 子块上限 400 字符，默认 1024 token 足够覆盖并避免异常长文本触发 O(L^2) 显存暴涨
        self.embed_max_length = max(64, int(os.getenv("RAG_EMBED_MAX_LENGTH", "1024")) if embed_max_length is None else embed_max_length)
        self.embed_internal_batch_size = max(
            1,
            int(os.getenv("RAG_EMBED_INTERNAL_BATCH_SIZE", "32"))
            if embed_internal_batch_size is None
            else embed_internal_batch_size,
        )
        self.rerank_max_length = max(128, int(os.getenv("RAG_RERANK_MAX_LENGTH", "1024")))
        self.rerank_internal_batch_size = max(
            1,
            int(os.getenv("RAG_RERANK_INTERNAL_BATCH_SIZE", "8"))
            if rerank_internal_batch_size is None
            else rerank_internal_batch_size,
        )
        self.mps_empty_cache_every = max(
            0,
            int(os.getenv("RAG_MPS_EMPTY_CACHE_EVERY", "10"))
            if mps_empty_cache_every is None
            else mps_empty_cache_every,
        )
        self._mps_cache_cleaner = mps_cache_cleaner
        self._mps_calls = 0
        self._embed_model = embed_model
        self._rerank_model = rerank_model
        self._intent_model = intent_model
        self._lock = threading.Lock()

    @property
    def intent_enabled(self) -> bool:
        return self._intent_model is not None or bool(self.intent_model_path)

    def load_all(self) -> None:
        self._ensure_embed_model()
        self._ensure_rerank_model()
        if self.intent_enabled:
            self._ensure_intent_model()

    def _ensure_intent_model(self) -> Any:
        """按需加载微调后的中文 BERT 意图二分类模型（label 0=GENERAL, 1=DOMAIN_KNOWLEDGE）。"""
        if self._intent_model is not None:
            return self._intent_model
        if not self.intent_model_path:
            raise RuntimeError("意图分类模型未配置 RAG_INTENT_MODEL_PATH")
        import types
        import torch
        from transformers import AutoModelForSequenceClassification, AutoTokenizer

        logger.info("加载本地意图分类模型 path=%s device=%s", self.intent_model_path, self.device)
        tokenizer = AutoTokenizer.from_pretrained(self.intent_model_path)
        model = AutoModelForSequenceClassification.from_pretrained(self.intent_model_path)
        model.to(self.device)
        if self.use_fp16 and self.device in ("cuda", "mps"):
            model.half()
        model.eval()
        self._intent_model = types.SimpleNamespace(tokenizer=tokenizer, model=model)
        return self._intent_model

    def classify_intent(self, text: str, previous_question: str = "") -> tuple[str, float, float]:
        """执行通用/专业知识二分类，返回 (label, domain_score, general_score)。"""
        if not self.intent_enabled:
            raise RuntimeError("意图分类模型未启用")
        with self._lock:
            holder = self._ensure_intent_model()
            if callable(holder):
                domain_score, general_score = holder(text, previous_question)
            else:
                import torch

                tokenizer = holder.tokenizer
                torch_model = holder.model
                # 1. 多轮追问采用 [CLS] previous_question [SEP] text [SEP] 拼接，避免代词追问被误判为通用闲聊
                if previous_question.strip():
                    encoded = tokenizer(
                        previous_question.strip(),
                        text.strip(),
                        truncation=True,
                        max_length=self.intent_max_length,
                        return_tensors="pt",
                    )
                else:
                    encoded = tokenizer(
                        text.strip(),
                        truncation=True,
                        max_length=self.intent_max_length,
                        return_tensors="pt",
                    )
                inputs = {key: val.to(self.device) for key, val in encoded.items()}
                with torch.inference_mode():
                    logits = torch_model(**inputs, return_dict=True).logits.view(-1).float()
                    probs = torch.softmax(logits, dim=-1).cpu().tolist()
                if len(probs) >= 2:
                    general_score = float(probs[0])
                    domain_score = float(probs[1])
                else:
                    domain_score = float(torch.sigmoid(logits[0]).item())
                    general_score = 1.0 - domain_score
            self._maybe_empty_mps_cache()

        domain_score = max(0.0, min(1.0, float(domain_score)))
        general_score = max(0.0, min(1.0, float(general_score)))
        label = "DOMAIN_KNOWLEDGE" if domain_score >= general_score else "GENERAL"
        return label, round(domain_score, 6), round(general_score, 6)

    def _ensure_embed_model(self) -> Any:
        if self._embed_model is not None:
            return self._embed_model
        from FlagEmbedding import BGEM3FlagModel

        started = time.perf_counter()
        logger.info("正在加载向量模型 model=%s device=%s fp16=%s", self.embed_model_name, self.device, self.use_fp16)
        kwargs = _device_kwargs(BGEM3FlagModel, self.device)
        self._embed_model = BGEM3FlagModel(self.embed_model_name, use_fp16=self.use_fp16, **kwargs)
        logger.info("向量模型加载完成 elapsed=%.2fs", time.perf_counter() - started)
        return self._embed_model

    def _ensure_rerank_model(self) -> Any:
        if self._rerank_model is not None:
            return self._rerank_model
        from FlagEmbedding import FlagReranker

        started = time.perf_counter()
        logger.info("正在加载精排模型 model=%s device=%s fp16=%s", self.rerank_model_name, self.device, self.use_fp16)
        kwargs = _device_kwargs(FlagReranker, self.device)
        reranker = FlagReranker(self.rerank_model_name, use_fp16=self.use_fp16, **kwargs)
        torch_model = getattr(reranker, "model", None)
        if torch_model is not None:
            if self.use_fp16 and self.device != "cpu":
                torch_model.half()
            torch_model.to(self.device)
            torch_model.eval()
        self._rerank_model = reranker
        logger.info("精排模型加载完成 elapsed=%.2fs", time.perf_counter() - started)
        return self._rerank_model

    def _maybe_empty_mps_cache(self) -> None:
        if self.device != "mps" or self.mps_empty_cache_every <= 0:
            return
        self._mps_calls += 1
        if self._mps_calls % self.mps_empty_cache_every != 0:
            return
        if self._mps_cache_cleaner is not None:
            self._mps_cache_cleaner()
            return
        try:
            import torch

            if hasattr(torch, "mps") and hasattr(torch.mps, "empty_cache"):
                torch.mps.empty_cache()
        except Exception:
            logger.debug("清理 MPS 缓存失败，已忽略", exc_info=True)

    def embed(self, texts: list[str], return_dense: bool = True, return_sparse: bool = True) -> list[EmbeddingItem]:
        with self._lock:
            model = self._ensure_embed_model()
            output = model.encode(
                texts,
                batch_size=min(len(texts), self.embed_internal_batch_size),
                max_length=self.embed_max_length,
                return_dense=return_dense,
                return_sparse=return_sparse,
                return_colbert_vecs=False,
            )
            tokenizer = getattr(model, "tokenizer", None)
            self._maybe_empty_mps_cache()

        dense_vecs = output.get("dense_vecs") if return_dense else None
        lexical_weights = output.get("lexical_weights") if return_sparse else None
        items: list[EmbeddingItem] = []
        for idx in range(len(texts)):
            dense: list[float] = []
            if dense_vecs is not None:
                row = dense_vecs[idx]
                dense = [float(x) for x in (row.tolist() if hasattr(row, "tolist") else row)]
            sparse = extract_sparse_terms(
                lexical_weights[idx] if lexical_weights is not None else None,
                tokenizer=tokenizer,
            )
            items.append(EmbeddingItem(index=idx, embedding=dense, sparse_embedding=sparse))
        return items

    def _compute_rerank_scores_direct(self, reranker: Any, query: str, documents: list[str]) -> list[float]:
        """直接单次前向计算精排分，绕过 FlagReranker 每次请求重复跑 OOM 试探前向导致的双倍耗时。"""
        import torch

        tokenizer = reranker.tokenizer
        torch_model = reranker.model
        # 按文档长度升序分桶，避免短 FAQ 候选与超长父块混排导致无谓 padding
        order = sorted(range(len(documents)), key=lambda i: len(documents[i]))
        scores = [0.0] * len(documents)
        batch_size = self.rerank_internal_batch_size
        with torch.inference_mode():
            for start in range(0, len(order), batch_size):
                chunk_indices = order[start : start + batch_size]
                batch_docs = [documents[i] for i in chunk_indices]
                encoded = tokenizer(
                    [query] * len(batch_docs),
                    batch_docs,
                    padding=True,
                    truncation="only_second",
                    max_length=self.rerank_max_length,
                    return_tensors="pt",
                )
                inputs = {key: val.to(self.device) for key, val in encoded.items()}
                logits = torch_model(**inputs, return_dict=True).logits.view(-1).float()
                probs = torch.sigmoid(logits).cpu().tolist()
                if isinstance(probs, float):
                    probs = [probs]
                for idx, prob in zip(chunk_indices, probs):
                    scores[idx] = float(prob)
        return scores

    def rerank(self, query: str, documents: list[str], top_n: int | None = None) -> list[RerankItem]:
        if not documents:
            return []
        with self._lock:
            model = self._ensure_rerank_model()
            if getattr(model, "model", None) is not None and getattr(model, "tokenizer", None) is not None:
                scores = self._compute_rerank_scores_direct(model, query, documents)
            else:
                pairs = [[query, doc] for doc in documents]
                raw_scores = model.compute_score(pairs, max_length=self.rerank_max_length, normalize=True)
                if isinstance(raw_scores, (int, float)):
                    scores = [float(raw_scores)]
                elif hasattr(raw_scores, "tolist"):
                    converted = raw_scores.tolist()
                    scores = [float(converted)] if isinstance(converted, (int, float)) else [float(s) for s in converted]
                else:
                    scores = [float(s) for s in raw_scores]
            self._maybe_empty_mps_cache()

        if len(scores) != len(documents):
            raise RuntimeError(f"精排返回数量不匹配 expected={len(documents)} actual={len(scores)}")

        ranked = [
            RerankItem(index=idx, relevance_score=max(0.0, min(1.0, score)))
            for idx, score in enumerate(scores)
        ]
        ranked.sort(key=lambda item: (-item.relevance_score, item.index))
        return ranked if top_n is None else ranked[: min(top_n, len(ranked))]


def create_app(engine: LocalModelEngine | None = None, preload: bool | None = None) -> FastAPI:
    active_engine = engine or LocalModelEngine()
    should_preload = (
        os.getenv("RAG_LAZY_LOAD", "false").strip().lower() not in ("1", "true", "yes")
        if preload is None
        else preload
    )

    @asynccontextmanager
    async def lifespan(_app: FastAPI):
        if should_preload:
            active_engine.load_all()
        yield

    app = FastAPI(title="Local RAG Models Service", version="1.0.0", lifespan=lifespan)

    @app.get("/health")
    def health() -> dict[str, Any]:
        return {
            "status": "ok",
            "device": active_engine.device,
            "use_fp16": active_engine.use_fp16,
            "embedding_model": active_engine.embed_model_name,
            "rerank_model": active_engine.rerank_model_name,
            "embed_max_length": active_engine.embed_max_length,
            "embed_internal_batch_size": active_engine.embed_internal_batch_size,
            "mps_empty_cache_every": active_engine.mps_empty_cache_every,
            "embed_loaded": active_engine._embed_model is not None,
            "rerank_loaded": active_engine._rerank_model is not None,
            "intent_enabled": active_engine.intent_enabled,
            "intent_model": active_engine.intent_model_path,
            "intent_loaded": active_engine._intent_model is not None,
        }

    @app.post("/v1/embeddings", response_model=EmbeddingResponse)
    def embeddings(req: EmbeddingRequest) -> EmbeddingResponse:
        texts = [req.input] if isinstance(req.input, str) else req.input
        if not texts or any(not isinstance(t, str) or not t.strip() for t in texts):
            raise HTTPException(status_code=400, detail="input 不能为空")
        started = time.perf_counter()
        items = active_engine.embed(texts, return_dense=req.return_dense, return_sparse=req.return_sparse)
        logger.debug("embeddings count=%d elapsedMs=%d", len(texts), int((time.perf_counter() - started) * 1000))
        return EmbeddingResponse(model=active_engine.embed_model_name, data=items)

    @app.post("/v1/rerank", response_model=RerankResponse)
    def rerank(req: RerankRequest) -> RerankResponse:
        if not req.query.strip() or not req.documents:
            raise HTTPException(status_code=400, detail="query 与 documents 不能为空")
        started = time.perf_counter()
        results = active_engine.rerank(req.query, req.documents, top_n=req.top_n)
        logger.debug(
            "rerank docs=%d topN=%s elapsedMs=%d",
            len(req.documents),
            req.top_n,
            int((time.perf_counter() - started) * 1000),
        )
        return RerankResponse(model=active_engine.rerank_model_name, results=results)

    @app.post("/v1/classify", response_model=ClassifyResponse)
    def classify(req: ClassifyRequest) -> ClassifyResponse:
        if not req.text.strip():
            raise HTTPException(status_code=400, detail="text 不能为空")
        if not active_engine.intent_enabled:
            raise HTTPException(status_code=503, detail="意图分类模型未启用")
        started = time.perf_counter()
        label, domain_score, general_score = active_engine.classify_intent(req.text, req.previous_question)
        elapsed_ms = int((time.perf_counter() - started) * 1000)
        logger.debug("classify label=%s domainScore=%.4f elapsedMs=%d", label, domain_score, elapsed_ms)
        return ClassifyResponse(
            model=active_engine.intent_model_path or "bert-intent-binary",
            label=label,
            domain_score=domain_score,
            general_score=general_score,
            elapsed_ms=elapsed_ms,
        )

    return app


app = create_app()


if __name__ == "__main__":
    import uvicorn

    host = os.getenv("RAG_HOST", "127.0.0.1")
    port = int(os.getenv("RAG_PORT", "18080"))
    uvicorn.run(app, host=host, port=port, log_level=os.getenv("RAG_LOG_LEVEL", "info").lower())
