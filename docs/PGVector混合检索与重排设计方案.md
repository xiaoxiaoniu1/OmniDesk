# PGVector 混合检索与重排设计方案（双引擎第二段：Python 知识检索引擎）

> **定位**：承接 [FAQ通道设计方案.md](./FAQ通道设计方案.md)（双引擎第一段：`backend-go` 进程内无锁检索内核）与 [客服FAQ与RAG问答技术说明.md](./客服FAQ与RAG问答技术说明.md)，详细说明 `ai-python` 与 `tools/rag-models` 如何基于 **PostgreSQL 16 + `pgvector` + `BAAI/bge-m3`（1024 维稠密向量 + 稀疏词权）+ 结构化两级父子切片 + 稀疏倒排表精确内积 + `BAAI/bge-reranker-v2-m3` 二次精排** 构建高召回、低幻觉的企业级知识库检索架构。
>
> **服务边界约束**：严格遵循根目录 [AGENTS.md](../AGENTS.md)。向量库与业务主库 MySQL 物理隔离；`ai-python` 通过异步连接池直连 PostgreSQL 向量库，并通过 `proto/omnidesk/ai/v1/ai_engine.proto` 定义的 gRPC 服务向 `backend-go` 暴露知识管理与混合检索能力。

---

## 0. 结论先行与核心架构决策

### 0.1 双引擎协同目标与落地方案

| 核心目标 | 落地架构与分工 |
| --- | --- |
| **第一段：高频 FAQ 极速直答**<br>标准问与口语变体 `<100ms` 确定性直出，灰区候选平滑桥接 | 由 `backend-go`（`internal/faqengine` + `internal/service/faq`）承载：L1 本地过期 LRU + `singleflight` + L2 Redis 正负缓存 + 纯 Go `bleve/v2` CJK 内存 BM25 + `atomic.Pointer[Snapshot]` 无锁热切换。未达直出阈值时，提取最多 3 条灰区 `FaqBridgeCandidate` 随 gRPC `StreamAgentReply` 传给 `ai-python`。 |
| **第二段：PGVector 混合检索与二次精排**<br>语义召回 + 精确关键词词权召回 + 完整章节父块回查 + Cross-Encoder 重排 | 由 `ai-python`（`app/rag/`）与独立算力服务 `tools/rag-models`（`:18080`）承载：`BAAI/bge-m3` 一次推理同时产出 1024 维 Dense 向量与 Sparse 词权；子块在 PGVector 中并行执行 `IVFFlat` 余弦检索与稀疏倒排表精确内积，经 `0.65 * Dense + 0.35 * Sparse + 0.10 * SecondChildBonus` 聚合并回查完整父块，融合 FAQ 灰区后交由 `BAAI/bge-reranker-v2-m3` 精排输出 Top-5 证据。 |

### 0.2 三项关键技术选型决策

1. **为什么将模型推理拆分为独立进程 `tools/rag-models`（`:18080`）并选用 `BAAI/bge-m3`？**
   - `BAAI/bge-m3` 在单次前向推理中即可同时输出 **1024 维稠密向量（Dense）** 与 **词法稀疏权重（Sparse `lexical_weights`）**，天然契合稠密语义与专有名词/报错码精确匹配的双路融合需求，且本地推理零云端 Token 计费、支持 CUDA 与 Apple Silicon MPS FP16 加速。
   - PyTorch 张量计算属于 CPU/GPU 密集型阻塞操作，将其隔离在独立的 FastAPI 推理进程（`:18080`）后，`ai-python`（`:50051`）的 `grpc.aio` 异步事件循环可保持纯异步非阻塞，高并发流式对话不受批量文档入库编码影响。

2. **为什么 Sparse 索引采用「PostgreSQL 稀疏倒排表」而非 `pgvector` 的 `sparsevec + HNSW`？**
   - `pgvector` 原生不支持在 `sparsevec` 上建立倒排索引（仅支持 HNSW 图近似索引，且单向量非零维度存在上限）。
   - 在同一 PostgreSQL 实例内建立稀疏倒排表 `rag_child_sparse_posting (token_id, child_id, product, language, weight)`，配合复合覆盖索引 `idx_rag_sparse_inverted ON (token_id, language, product) INCLUDE (child_id, weight)`，查询时按非零 `token_id` 联查累加 `SUM(p.weight * q.q_weight)`：**底层机制与 Milvus `SPARSE_INVERTED_INDEX` 完全等价**，实现 100% 精确稀疏内积、天然支持 `product` 前置过滤与 PostgreSQL Index-Only Scan，无需额外运维外部向量数据库集群。

3. **为什么采用「子块检索（300 字）+ 父块生成（1,000 字）」两级结构？**
   - 单级大块（1,000+ 字）包含多个子主题，向量表示被稀释，细粒度条件容易漏召回；单级小块（300 字）虽然命中精准，但经常截断 Markdown 表格与上下游前置条件，导致大模型断章取义。
   - 两级结构让 300 字子块专注高信噪比混合召回，命中后按 `parent_id` 聚合去重（并对同一父块命中多个子块给予 `+0.10 * top2` 奖励），批量回查 1,000 字完整章节父块送入重排器与生成模型，兼顾召回精度与上下文完整性。

---

## 1. 端到端离线入库与在线混合检索链路

```mermaid
flowchart TD
    subgraph 离线与后台增量同步链路 ["离线与后台增量同步链路 (backend-go -> ai-python -> PGVector)"]
        K1["本地知识缓存 / 七牛 Kodo<br/>knowledge/feishu/v1/**/zh-CN/*.md"] --> K2["KodoSyncManager (kodo_sync.py)<br/>ETag 增量下载 + YAML Frontmatter & SHA-256 校验"]
        K2 --> K3["split_parent_child (chunker.py)<br/>父块 1000字 (#pN) / 子块 300字重叠50字 (#pN#cM)"]
        K3 --> K4["BgeModelsClient -> :18080/v1/embeddings<br/>按长度分桶批编码 BAAI/bge-m3 (1024d Dense + Top-256 Sparse)"]
        K4 --> K5["PgVectorStore.replace_documents (pgvector_store.py)<br/>单事务级联写入 parent / child / sparse_posting"]
        K5 --> K6["finalize_index 更新 rag_index_meta 签名<br/>按 sqrt(child_count) 动态重建 IVFFlat 余弦索引 + ANALYZE"]
    end

    subgraph 在线双引擎混合问答链路 ["在线双引擎混合问答链路"]
        U["客户提问 message.send"] --> F1["backend-go FAQ 快车道<br/>L1 LRU + singleflight + Redis L2 + Bleve CJK BM25"]
        F1 -->|"高置信命中"| F2["Go 单事务直出标准答案"]
        F1 -->|"未直中 (附带最多 3 条灰区 FaqBridgeCandidate)"| G1["gRPC StreamAgentReply -> ai-python LangGraph"]
        G1 --> R1["KnowledgeRetriever.search (retriever.py)<br/>DIRECT / DECOMPOSE / STEP_BACK / HYDE + QUERY_REWRITE"]
        R1 --> R2[":18080 BAAI/bge-m3 编码查询 (Dense 1024d + Sparse Top-64)"]
        R2 --> D1["Dense 并发召回 (rag_child_chunk)<br/>SET LOCAL ivfflat.probes=10<br/>余弦相似度 >= 0.38 Top-30"]
        R2 --> S1["Sparse 并发召回 (rag_child_sparse_posting)<br/>unnest 覆盖索引精确内积 Top-30"]
        D1 & S1 --> M1["fuse_child_scores 归一化加权融合<br/>子块: 0.65*Dense + 0.35*Sparse<br/>父块聚合: top1 + 0.10*top2"]
        M1 --> P1["批量回查 rag_parent_chunk 完整父块正文去重 (Top-20)"]
        P1 --> P2["多查询分支 + FAQ 灰区候选 RRF (1/(1+rank)) 合并 (Top-12)"]
        P2 --> RR[":18080 BAAI/bge-reranker-v2-m3 二次精排<br/>(离线/超时自动无损回退融合排序)"]
        RR --> GEN["多产品保底覆盖 (cover_multiple_products) -> Top-5<br/>DeepSeek 流式回答 + [资料N] 来源精确归因"]
    end
```

---

## 2. 核心模块详细设计

### 2.1 本地 BGE-M3 与 Reranker 推理接入（`tools/rag-models/` & `bge_models.py`）

- **独立推理服务端（`tools/rag-models/server.py`，默认 `:18080`）**：
  - 自动探测硬件加速设备（`cuda` -> `mps` -> `cpu`），在 GPU/MPS 上默认开启 FP16 半精度推理。
  - `POST /v1/embeddings`：调用 `BAAI/bge-m3` 输出 `embedding`（1024 维浮点数组）与 `sparse_embedding`（`[{index: token_id, value: weight}]`）。
  - `POST /v1/rerank`：调用 `BAAI/bge-reranker-v2-m3` 对 `(query, documents)` 交叉编码打分并归一化至 `[0, 1]`。
- **异步客户端与长度分桶批处理（`ai-python/app/clients/bge_models.py` `BgeModelsClient`）**：
  - **L2 归一化与稀疏剪枝**：对返回的 1024 维稠密向量严格校验有限值并执行 L2 单位化；对稀疏词项按 `rag_sparse_min_weight = 0.05` 过滤低权噪声词，按权重降序保留前 `rag_sparse_max_terms = 256` 项。
  - **长度排序分桶（Length-Sorted Batching）**：全量入库编码大批量子块时，先按文本长度排序再按 `rag_embed_batch_size = 32` 切批请求，大幅减少 Transformer Attention 的无效 Padding 开销，编码完成后按原始下标精确还原。

### 2.2 结构感知型两级父子切片（`ai-python/app/rag/chunker.py`）

切块器版本标识为 `PARENT_CHILD_VERSION = "markdown-parent-child-v4"`，生成的确定性索引签名格式为：
`bge-m3/BAAI/bge-m3/1024/0.05/256/markdown-parent-child-v4/1000/1400/300/400/50`。

1. **Frontmatter 校验（`parse_markdown_document`）**：
   - 解析头部 YAML 元数据，仅放行 `language == "zh-CN"` 且 `ingest_status == "ready"` 的文档（自动跳过 `needs_review` 草稿）；保存编辑时通过 `render_markdown_with_frontmatter` 自动重算并写入正文 `content_sha256`。
2. **结构化父块切分（`_MarkdownBlockSplitter`，`{doc_id}#p{i}`）**：
   - 目标 `1,000` 字符，硬上限 `1,400` 字符，每块头部自动注入 `# 文档标题 / 一级章节 / 二级章节` 层级路径前缀。
   - **代码块保护**：围栏代码块（```` ``` ```` / `~~~`）优先完整保留；超长代码块跨片切分时自动在每片首尾补全代码围栏。
   - **Markdown 表格保真**：按行切分跨片表格时自动在每片重复表头（含双层合并子表头识别）；遇到单行超过 `1,400` 字的宽表巨型行时，自动按列展开为 `表格第 X 行，第 Y 列 / 行标识 / 列名` 结构化片段，绝不破坏行列对应关系。
   - **同章节紧凑合并**：同一标题路径下相邻短段落只要合并后不超过 `1,400` 字会自动打包，减少碎片。
3. **重叠子块细分（`_split_children_from_parent`，`{doc_id}#p{i}#c{j}`）**：
   - 若父块总长 `<= 400` 字符，直接生成 1 个等价子块 `#c0`，不强行拆碎。
   - 较长父块在剥离标题前缀后，按目标 `300` 字符、上限 `400` 字符、相邻重叠 `50` 字符滑动切分，优先在中文句末标点（`。！？；\n`）断句，并为每个子块补齐相同的 `# 标题路径` 前缀，确保子块脱离父块时仍具备完整主题指代。

### 2.3 PostgreSQL + `pgvector` 存储与增量重建（`01-rag-pgvector.sql` & `pgvector_store.py`）

四张核心表通过外键级联删除（`ON DELETE CASCADE`）保持严格引用一致：

- **`rag_index_meta`**：记录 `meta_key = 'active'` 的当前索引签名 `signature`、`embedding_dim (1024)`、`doc_count`、`parent_count`、`child_count` 与 `ivfflat_lists`。
- **`rag_parent_chunk`**：主键 `parent_id`，存储完整父块正文 `content`、`doc_id`、`product`、`title`、`heading_path`、`source_url` 与 `content_sha256`。
- **`rag_child_chunk`**：主键 `child_id`，外键 `parent_id REFERENCES rag_parent_chunk ON DELETE CASCADE`，存储子块正文与 `dense_vec vector(1024)`。
- **`rag_child_sparse_posting`**：联合主键 `(token_id, child_id)`，外键 `child_id REFERENCES rag_child_chunk ON DELETE CASCADE`，建有覆盖索引 `idx_rag_sparse_inverted ON (token_id, language, product) INCLUDE (child_id, weight)`。

增量与全量同步策略（`PgVectorStore`）：
- **SHA-256 增量跳过（`rebuild_incremental`）**：当 `force_full=False` 且库内活跃 `signature` 与当前配置一致时，先查出库内所有文档的 `doc_id -> content_sha256`，哈希未变的文档直接跳过编码；新增或修改的文档按 50 篇一批滑动窗口分批编码并在单事务内 `DELETE FROM rag_parent_chunk WHERE doc_id = ANY(...)` 级联替换，同时自动清理已从源目录移除的过期 `doc_id`。
- **动态 IVFFlat 聚类重建（`finalize_index`）**：仅当发生文档变更或全量重建时，按 `lists = clamp(floor(sqrt(child_count)), 10, 256)`（少于 10 行的小表自动跳过建索引走精确扫描）重建 `idx_rag_child_dense_ivfflat USING ivfflat (dense_vec vector_cosine_ops)`，并立即执行 `ANALYZE rag_child_chunk` 与 `ANALYZE rag_child_sparse_posting`。
- **单篇秒级热更（`refresh_single_document`）**：管理后台编辑保存单篇文档并点击同步时，仅在单事务内级联替换该 `doc_id` 的父子块与倒排项，不触发全表 `IVFFlat` 重建，秒级生效。

### 2.4 双路召回、父子加权融合与 Cross-Encoder 精排（`retriever.py`）

1. **多策略查询规划与改写**：
   - 支持 LangGraph Agent 按问题复杂度选择四种检索策略：常规查询 `DIRECT`（自动结合上轮问题执行 `QUERY_REWRITE` 消解代词，输出最多 2 条独立检索词）、多产品/复合问题拆解 `DECOMPOSE`（2~3 条子查询并发检索后 RRF 汇总）、上位概念回溯 `STEP_BACK` 以及假设性文档扩展 `HYDE`（黄金准则：生成的假设段落**仅用于向量召回**，绝不记入审计查询列表，更不作为 Rerank 的查询锚点）。
   - 产品范围推断（`_infer_product_scope`）仅基于用户当前真实提问原文匹配已知产品集合，若模型传入了不存在的产品名会自动置空防幻觉零命中。

2. **单查询分支内的双路并发召回与父块聚合（`_recall_single_query` + `fuse_child_scores`）**：
   - **Dense 路**：在只读事务内设置 `SET LOCAL ivfflat.probes = 10`，计算 `1.0 - (dense_vec <=> query::vector)` 余弦相似度，取 Top-30 并过滤掉低于 `rag_similarity_threshold = 0.38` 的弱相关块。
   - **Sparse 路**：取查询权重最高的前 `64` 个词项，通过 `unnest(%s::int4[], %s::float4[])` 命中 `idx_rag_sparse_inverted` 覆盖索引精确计算内积 Top-30；若稀疏路异常则自动无感降级为纯 Dense 路。
   - **分数归一化与父块打分公式**：
     $$\text{dense\_norm} = \text{clamp}(\text{score}_{\text{dense}}, 0, 1)$$
     $$\text{sparse\_norm} = \text{clamp}\left(\frac{\text{score}_{\text{sparse}}}{\max(\max \text{score}_{\text{sparse}}, 0.50)}, 0, 1\right)$$
     $$\text{child\_fused} = 0.65 \times \text{dense\_norm} + 0.35 \times \text{sparse\_norm}$$
     $$\text{parent\_score} = \text{child\_top1} + 0.10 \times \text{child\_top2}$$
     其中 `sparse_norm_floor = 0.50` 防止整批全为极低分噪声词时被归一化放大为 `1.0`；`0.10 * child_top2` 奖励同一章节内多个子块同时印证查询的高密度父块。随后批量回查 `rag_parent_chunk` 完整文本并去重保留 Top-20。

3. **跨分支 RRF 融合 + FAQ 灰区桥接 + 二次精排**：
   - 将各查询分支召回的父块列表与 `backend-go` 传入的 FAQ 灰区候选（格式化为 `faq:<faq_id>` 标准问答证据文本）通过倒数排名融合 **RRF（$\sum \frac{1}{1 + \text{rank}}$）** 统一归并，截取前 `rag_rerank_max_candidates = 12` 条送入精排。
   - 调用 `:18080/v1/rerank`（`BAAI/bge-reranker-v2-m3`），**严格以用户原始提问作为 Query 锚点**对候选完整文本打分重排；若 `:18080` 重排超时或离线，`rerank_status` 标记为 `FALLBACK` 并自动保留混合融合排序结果。
   - 若用户提问同时点名多个产品（如对比「云文档」与「多维表格」），`cover_multiple_products` 会先为每个被提及且有候选的产品保底锁定其最高排名证据，再按总分补齐剩余名额，最终截取 Top-5 片段注入生成上下文。

---

## 3. 涉及文件与配置清单

| 层级 | 文件路径 | 说明 |
| --- | --- | --- |
| **基础设施** | `devops/docker-compose.yml`<br>`devops/postgres/init/01-rag-pgvector.sql` | `pgvector` 容器编排（`:15432`）与 4 张向量/稀疏倒排表初始化 DDL |
| **跨语言契约** | `proto/omnidesk/ai/v1/ai_engine.proto` | 定义 `StreamAgentReply`、`SearchKnowledge`、`List/Get/SaveKnowledgeDocument`、`Trigger/GetKnowledgeRefreshStatus` RPC |
| **本地推理进程** | `tools/rag-models/server.py` | FastAPI `:18080`，托管 `BAAI/bge-m3`（Dense+Sparse）与 `BAAI/bge-reranker-v2-m3` |
| **Python 检索引擎** | `ai-python/app/config.py`<br>`ai-python/app/clients/bge_models.py`<br>`ai-python/app/rag/chunker.py`<br>`ai-python/app/rag/kodo_sync.py`<br>`ai-python/app/rag/pgvector_store.py`<br>`ai-python/app/rag/retriever.py`<br>`ai-python/app/grpc_servicer.py` | 配置加载、BGE 异步客户端、两级父子切片器、本地/七牛 Kodo 文档同步、PGVector 异步仓储、多策略混合检索重排器与 gRPC 服务端 |
| **Go 网关适配层** | `backend-go/internal/port/ports.go`<br>`backend-go/internal/adapter/pygrpc/client.go`<br>`backend-go/internal/service/knowledge/service.go`<br>`backend-go/internal/handler/knowledge/handler.go` | `AiEnginePort` 接口定义、gRPC 客户端适配器与 `/api/admin/rag/**` 管理后台 HTTP 接口 |

---

## 4. 本地联调与验收步骤

1. **启动基础设施与推理服务**：
   ```bash
   # 1. 启动 PostgreSQL(pgvector)、MySQL、Redis、Kafka
   make run-infra

   # 2. 启动本地 BGE-M3 + BGE-Reranker 推理服务 (:18080，自动启用 Apple MPS / CUDA)
   cd tools/rag-models && uv sync && uv run uvicorn server:app --host 0.0.0.0 --port 18080
   ```
2. **恢复或构建向量索引**：
   - 若已有备份文件，直接按 [PGVector向量库导出与复原手册.md](./PGVector向量库导出与复原手册.md) 秒级 `pg_restore` 复原；
   - 或启动 `ai-python` 与 `backend-go` 后，在管理后台「RAG 知识库管理」页面点击「同步知识库」（调用 `POST /api/admin/rag/refresh`）完成增量/全量切片入库。
3. **运行自动化测试验证切块、融合公式与检索降级**：
   ```bash
   cd ai-python && uv run pytest -v
   cd backend-go && go test -race ./internal/service/knowledge/... ./internal/handler/knowledge/...
   ```
