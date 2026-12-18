"""验证本地 RAG 模型推理服务的路由、Dense+Sparse 输出解析与 Rerank 排序行为（无需下载真实权重）。"""

from fastapi.testclient import TestClient

from server import LocalModelEngine, create_app


class FakeTokenizer:
    def convert_tokens_to_ids(self, token: str) -> int:
        return {"飞书": 888, "权限": 999}.get(token, -1)


class FakeEmbedModel:
    tokenizer = FakeTokenizer()

    def __init__(self) -> None:
        self.last_batch_size: int | None = None
        self.last_max_length: int | None = None

    def encode(self, texts, batch_size, max_length, return_dense, return_sparse, return_colbert_vecs):
        self.last_batch_size = batch_size
        self.last_max_length = max_length
        dense = [[3.0, 4.0, 0.0, 0.0] for _ in texts]
        sparse = [{"101": 0.42, "303": 0.88, "飞书": 0.65, "bad": 0.0} for _ in texts]
        return {"dense_vecs": dense, "lexical_weights": sparse}


class FakeRerankModel:
    def compute_score(self, pairs, max_length, normalize):
        if len(pairs) == 1:
            return 0.77
        return [0.21, 0.95, 0.60][: len(pairs)]


def _client() -> TestClient:
    engine = LocalModelEngine(
        embed_model_name="BAAI/bge-m3",
        rerank_model_name="BAAI/bge-reranker-v2-m3",
        device="cpu",
        use_fp16=False,
        embed_model=FakeEmbedModel(),
        rerank_model=FakeRerankModel(),
    )
    return TestClient(create_app(engine=engine, preload=False))


def test_health() -> None:
    resp = _client().get("/health")
    assert resp.status_code == 200
    body = resp.json()
    assert body["status"] == "ok"
    assert body["embedding_model"] == "BAAI/bge-m3"
    assert body["rerank_model"] == "BAAI/bge-reranker-v2-m3"


def test_embeddings_batch_dense_and_sparse() -> None:
    resp = _client().post(
        "/v1/embeddings",
        json={"model": "BAAI/bge-m3", "input": ["文本一", "文本二"], "return_dense": True, "return_sparse": True},
    )
    assert resp.status_code == 200
    body = resp.json()
    assert len(body["data"]) == 2
    first = body["data"][0]
    assert first["index"] == 0
    assert first["embedding"] == [3.0, 4.0, 0.0, 0.0]
    assert first["sparse_embedding"] == [
        {"index": 303, "value": 0.88},
        {"index": 888, "value": 0.65},
        {"index": 101, "value": 0.42},
    ]


def test_rerank_multi_and_single_doc() -> None:
    client = _client()
    resp = client.post(
        "/v1/rerank",
        json={"model": "BAAI/bge-reranker-v2-m3", "query": "权限", "documents": ["甲", "乙", "丙"], "top_n": 2},
    )
    assert resp.status_code == 200
    assert resp.json()["results"] == [
        {"index": 1, "relevance_score": 0.95},
        {"index": 2, "relevance_score": 0.6},
    ]

    single = client.post(
        "/v1/rerank",
        json={"model": "BAAI/bge-reranker-v2-m3", "query": "权限", "documents": ["甲"], "top_n": 1},
    )
    assert single.status_code == 200
    assert single.json()["results"] == [{"index": 0, "relevance_score": 0.77}]


def test_reject_empty_inputs() -> None:
    client = _client()
    assert client.post("/v1/embeddings", json={"input": []}).status_code == 400
    assert client.post("/v1/rerank", json={"query": " ", "documents": ["甲"]}).status_code == 400


def test_default_limits_and_periodic_mps_cache_cleanup() -> None:
    fake_embed = FakeEmbedModel()
    cleaned = []
    engine = LocalModelEngine(
        embed_model_name="BAAI/bge-m3",
        rerank_model_name="BAAI/bge-reranker-v2-m3",
        device="mps",
        use_fp16=True,
        embed_model=fake_embed,
        rerank_model=FakeRerankModel(),
        embed_internal_batch_size=2,
        mps_empty_cache_every=2,
        mps_cache_cleaner=lambda: cleaned.append("cleaned"),
    )
    client = TestClient(create_app(engine=engine, preload=False))

    health = client.get("/health").json()
    assert health["embed_max_length"] == 1024
    assert health["embed_internal_batch_size"] == 2
    assert health["mps_empty_cache_every"] == 2
    assert health["embed_loaded"] is True
    assert health["rerank_loaded"] is True

    # 一次传入 3 条文本，服务端内部 batch_size 应被封顶为 2，且第 1 次调用不触发 MPS 缓存清理
    resp1 = client.post("/v1/embeddings", json={"input": ["一", "二", "三"]})
    assert resp1.status_code == 200
    assert fake_embed.last_batch_size == 2
    assert fake_embed.last_max_length == 1024
    assert len(cleaned) == 0

    # 第 2 次调用（每 2 次清理一次）准确触发 MPS 缓存清理
    resp2 = client.post("/v1/embeddings", json={"input": ["四"]})
    assert resp2.status_code == 200
    assert fake_embed.last_batch_size == 1
    assert len(cleaned) == 1


def test_direct_rerank_single_pass_length_bucketing() -> None:
    import types
    import torch

    recorded_batches: list[list[str]] = []

    class FakeDirectTokenizer:
        def __call__(self, queries, docs, padding, truncation, max_length, return_tensors):
            assert truncation == "only_second"
            assert max_length == 1024
            recorded_batches.append(list(docs))
            # 用文本长度作为输入张量，方便模型产出可预测的 logit
            return {"lengths": torch.tensor([float(len(d)) for d in docs])}

    class FakeDirectTorchModel:
        def __call__(self, lengths, return_dict=True):
            # 长度 5 给最高 logit，长度 10 次之，长度 2 最低
            logits = torch.tensor([3.0 if int(v) == 5 else (1.0 if int(v) == 10 else -2.0) for v in lengths])
            return types.SimpleNamespace(logits=logits)

    direct_reranker = types.SimpleNamespace(tokenizer=FakeDirectTokenizer(), model=FakeDirectTorchModel())
    engine = LocalModelEngine(
        device="cpu",
        use_fp16=False,
        embed_model=FakeEmbedModel(),
        rerank_model=direct_reranker,
        rerank_internal_batch_size=2,
    )
    client = TestClient(create_app(engine=engine, preload=False))
    resp = client.post(
        "/v1/rerank",
        json={"query": "权限", "documents": ["1234567890", "12", "12345"], "top_n": 2},
    )
    assert resp.status_code == 200
    # 应按长度升序分 2 批单次前向计算，而不是重复计算两遍
    assert recorded_batches == [["12", "12345"], ["1234567890"]]
    results = resp.json()["results"]
    assert [item["index"] for item in results] == [2, 0]
    assert results[0]["relevance_score"] > results[1]["relevance_score"] > 0.5


def test_intent_classify_disabled_returns_503() -> None:
    client = _client()
    health = client.get("/health").json()
    assert health["intent_enabled"] is False
    assert health["intent_loaded"] is False
    resp = client.post("/v1/classify", json={"text": "多维表格最多多少行"})
    assert resp.status_code == 503


def test_intent_classify_enabled_and_validation() -> None:
    def fake_classifier(text: str, previous_question: str) -> tuple[float, float]:
        if "飞书" in text or "表格" in previous_question:
            return 0.93, 0.07
        return 0.12, 0.88

    engine = LocalModelEngine(
        device="cpu",
        use_fp16=False,
        embed_model=FakeEmbedModel(),
        rerank_model=FakeRerankModel(),
        intent_model_path="local-bert-intent",
        intent_model=fake_classifier,
    )
    client = TestClient(create_app(engine=engine, preload=False))
    assert client.get("/health").json()["intent_enabled"] is True
    assert client.post("/v1/classify", json={"text": "   "}).status_code == 400

    domain_resp = client.post("/v1/classify", json={"text": "那手机端怎么操作", "previous_question": "多维表格权限"})
    assert domain_resp.status_code == 200
    body = domain_resp.json()
    assert body["label"] == "DOMAIN_KNOWLEDGE"
    assert body["domain_score"] == 0.93
    assert body["general_score"] == 0.07

    general_resp = client.post("/v1/classify", json={"text": "今天天气不错"})
    assert general_resp.status_code == 200
    assert general_resp.json()["label"] == "GENERAL"
