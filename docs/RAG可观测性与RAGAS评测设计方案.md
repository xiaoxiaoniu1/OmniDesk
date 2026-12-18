# RAG 可观测性与 RAGAS 评测设计方案

## 1. 背景与建设目标

OmniDesk 已构建起完整的 **`Go L0 无锁 FAQ + Python L1 LangGraph Agentic RAG`** 双通道智能问答体系：

- **L0 FAQ 毫秒直答通道（`backend-go/internal/faqengine/`）**：规范化精确映射 -> 本地 LRU + Redis 正负缓存 + `singleflight` -> 纯 Go `Bleve` CJK BM25（`atomic.Pointer` 无锁快照热切换）-> 本地 `:18080` 语义向量补召回；高置信直出标准答案，灰区候选组装为 `FaqBridgeCandidate` 桥接进入 L1 文档精排。
- **L1 Agentic RAG 通道（`ai-python/app/`）**：三级意图路由 -> 4 类检索策略（`DIRECT` / `DECOMPOSE` / `STEP_BACK` / `HYDE`）-> PostgreSQL + `pgvector` 父子切片（`BAAI/bge-m3` 1024 维稠密 + 稀疏倒排内积混合召回）+ FAQ 灰区 RRF 融合 -> `BAAI/bge-reranker-v2-m3` 交叉编码重排 -> DeepSeek 开启深度思考流式生成与 `[资料N]` 来源归属提取。

为将离线基准验证（如仓库内置的 `docs/rag-retrieval-cases.jsonl` 验收用例集）与线上真实会话流量观测融为一体，本方案落地了 **Phase 1（离线双通道基准评测闭环） + Phase 2（线上真实流量 Trace 观测、无参考抽样评测与 Bad Case 沉淀闭环）**：

1. **内聚跨语言评测架构**：Go `backend-go/internal/service/eval/` 负责数据集管理、真实双通道生产链回放、线上 Trace 采集、批次并发互斥与版本对比；Python `ai-python/app/eval/ragas_runner.py` 集成 **RAGAS 0.4.4** 并通过 `AiEngineService.ScoreRagBatch` gRPC 接口提供高并发批量算分与逐句白盒审计，无需额外维护零散的评测旁路进程。
2. **异构裁判模型防同源偏见**：裁判模型（Judge LLM）默认采用 **火山方舟 `doubao-seed-2-1-pro-260915`**（与线上主回答模型 DeepSeek 异构），向量计算复用本地 `tools/rag-models`（`:18080` `BAAI/bge-m3`），兼顾客观性、确定性与零外部向量 API 成本。
3. **后台可视化大盘与白盒抽屉**：在 `frontend/admin` 管理后台提供「可观测性 -> RAG 评测」工作台，支持趋势折线图、双版本对比柱状图、通道分布饼图以及逐句 `statements` & `verdicts` 白盒归因诊断。

---

## 2. 总体架构与执行时序

```mermaid
flowchart LR
    UI["管理后台 frontend/admin<br/>可观测性 -> RAG 评测"] -->|"REST /api/admin/eval/**"| H["Go handler/eval<br/>管理员权限校验 (access=admin)"]
    H --> SVC["Go service/eval<br/>Dataset / Run / Compare / Trace"]
    SVC --> RUNNER["Go eval/runner.go (后台异步协程)<br/>Redis 批次互斥锁 + 逐题进度持久化"]

    RUNNER -->|"阶段1: 复用真实生产双通道"| FAQ["Go FAQPort (Bleve 快照)"]
    RUNNER -->|"阶段1: gRPC StreamAgentReply"| PY_AGENT["ai-python (:50051)<br/>LangGraph + PGVector 混合检索"]
    RUNNER -->|"阶段2: gRPC ScoreRagBatch"| PY_EVAL["ai-python RagasRunner<br/>RAGAS 0.4.4 + DiskCacheBackend"]

    PY_EVAL -->|"HTTP /v1/embeddings"| MOD["tools/rag-models (:18080)<br/>BAAI/bge-m3"]
    PY_EVAL -->|"Judge LLM (temp=0, 禁思考)"| ARK["火山方舟 Ark<br/>doubao-seed-2-1-pro-260915"]

    SVC & RUNNER --> MY[("MySQL 8.0<br/>rag_eval_* 5 张核心表")]
    LIVE["线上问答 eventbus/ai_handler.go<br/>& im 客户点赞/点踩反馈"] -->|"EvalTraceRecorder"| MY
```

### 2.1 双通道离线评测执行流程

```mermaid
sequenceDiagram
    participant Admin as 管理员 (frontend/admin)
    participant GoEval as Go service/eval (runner.go)
    participant FAQ as Go FAQPort (Bleve)
    participant PyAI as ai-python (:50051 gRPC)
    participant DB as MySQL 8.0

    Admin->>GoEval: POST /api/admin/eval/runs (指定数据集 / DUAL_CHANNEL 或 RAG_ONLY / 指标)
    GoEval->>DB: 创建 rag_eval_run (QUEUED)，启动后台协程抢占 Redis 评测互斥锁
    GoEval->>DB: 更新状态为 GENERATING，冻结当前生效 Prompt 版本与通道配置快照

    loop 阶段 1：逐题回放真实生产链路
        alt DUAL_CHANNEL 且非指代型上文追问
            GoEval->>FAQ: MatchQuestion(question)
        end
        alt FAQ 高置信直中 (DirectHit)
            GoEval->>DB: 写入 rag_eval_result (actual_channel=FAQ_DIRECT) 并递增 generated_cases
        else 未直中 FAQ 或 RAG_ONLY 模式
            GoEval->>PyAI: StreamAgentReply(history, question, faq_candidates, channel_mode)
            PyAI-->>GoEval: FinalReplyResult + TraceSnapshot (改写查询/意图/策略/步骤轨迹/完整召回片段)
            GoEval->>DB: 写入 rag_eval_result 并实时更新 generated_cases 进度
        end
    end

    GoEval->>DB: 更新状态为 SCORING
    GoEval->>PyAI: ScoreRagBatch(samples, metrics, timeout_seconds, concurrency)
    PyAI-->>GoEval: ScoreRagBatchResponse (scores + null_metrics + metric_details_json + judge_fingerprint)
    GoEval->>DB: 逐题回写 5 项指标分值与逐句白盒审计明细，更新 scored_cases
    GoEval->>DB: 汇总 summary_json (各指标均分/路由准确率/黄金证据命中率/P50/P95) 并置终态 SUCCEEDED
```

### 2.2 线上流量观测与抽样闭环（Phase 2）

- **全量无感 Trace 采集**：线上 `eventbus/ai_handler.go` 在 FAQ 直答或 LangGraph 回复事务提交后，立即通过 `port.EvalTraceRecorder.RecordTrace` 将完整问答观测快照（含 `intent`、`retrieval_strategy`、`agent_trace_json`、`retrieved_contexts_json`、`used_source_ids_json`、`prompt_revisions_json`、`index_signature`、`elapsed_ms`、`rerank_ms`）写入 `rag_eval_trace`。
- **客户反馈实时关联**：当客户在前端对 AI 回复点击有用/无用（`UP` / `DOWN`）时，Go 侧调用 `UpdateFeedbackByAIMessage` 回填 `rag_eval_trace.feedback`。
- **线上无参考抽样与 Bad Case 沉淀**：管理员可在后台按点踩 `DOWN`、无依据 `NO_EVIDENCE`、灰区桥接 `faqBridged` 或关键词筛选线上 Trace，发起 `ONLINE_SAMPLE` 批次执行无参考指标（`faithfulness` + `response_relevancy`）打分，并通过 `POST /api/admin/eval/traces/:traceId/promote` 一键将典型 Bad Case 沉淀进离线回归测试集。

---

## 3. 评测指标体系与裁判指纹设计

### 3.1 异构裁判约束与 `judge_fingerprint` 防误对比

在 `ai-python/app/eval/ragas_runner.py` 中，`RagasRunner` 使用独立配置项 `RAGAS_JUDGE_*`（绝不混用线上主对话模型密钥），强制保证评测尺度的可复现性：

- **确定性推理参数**：固定 `temperature = 0`，使用 `instructor.Mode.JSON`（可选 `MD_JSON`）；针对火山方舟 / Doubao 模型自动注入 `extra_body = {"thinking": {"type": "disabled"}}` 关闭思维链，避免冗余推理拖慢批处理或污染结构化 JSON。
- **指纹分桶磁盘缓存**：对公开裁判配置（`model`、`base_url`、`temperature`、`mode`、`disable_thinking`、`ragas` 版本、`embedding_model`、`factual_correctness` 参数）按排序键计算 SHA-256 得到 `judge_fingerprint`，在 `RAGAS_CACHE_DIR/{judge_fingerprint}` 下挂载 `DiskCacheBackend`，相同样本重复评测零额外 Token 消耗。
- **跨批次对比强校验**：每个 `rag_eval_run` 持久化脱敏后的 `judge_config_json`；调用 `GET /api/admin/eval/runs/compare` 对比两个批次时，Go 服务端校验双方的 `judge_fingerprint`，严防跨不同裁判模型或不同参数口径产生失真的涨跌结论。
- **本地 BGE-M3 向量适配**：通过 `BgeM3HttpEmbeddings`（继承 `BaseRagasEmbedding`）调用本地 `http://127.0.0.1:18080/v1/embeddings`，为 `AnswerRelevancy` 提供高质量 1024 维中文句向量。

### 3.2 三层评测指标口径

| 指标分层 | 指标标识 | 指标含义 | 计算前置条件 | 适用范围 |
| :--- | :--- | :--- | :--- | :--- |
| **RAGAS 核心指标** | `faithfulness` | 回答忠实度（生成的事实陈述是否均可由召回上下文推导，核心防幻觉指标） | 存在非空 `retrieved_contexts`、非 `FAQ_DIRECT` 且正常生成 | 离线 RAG / 线上抽样 |
| | `response_relevancy` | 回答切题度（逆向生成伪问题与原提问的句向量余弦相似度） | 正常生成（`GENERATED` / `FAQ`）且本地 `:18080` Embedding 可达 | 全通道离线 / 线上抽样 |
| | `context_precision` | 召回排序精确率（高相关片段是否排在 Top-K 前列） | 存在 `retrieved_contexts` + 标准参考答案 `reference` | 离线 RAG |
| | `context_recall` | 召回覆盖率（参考答案所需关键信息是否被召回片段完整覆盖） | 存在 `retrieved_contexts` + 标准参考答案 `reference` | 离线 RAG |
| | `factual_correctness` | 事实正确性（`mode="f1", atomicity="low", coverage="high"`） | 存在 `reference` 且正常生成（可精准揪出 FAQ 误直答） | 离线双通道 (RAG + FAQ) |
| **双通道与工程指标** | `routing_accuracy` | 预期通道（`expected_channel`）与实际命中通道（`actual_channel`）一致率 | 用例标注了 `expected_channel` | `DUAL_CHANNEL` |
| | `source_evidence_pass_rate` | 黄金来源文档 `golden_doc_id` 与必含事实词 `evidence_json` 命中通过率 | 用例标注了 `golden_doc_id` / `evidence` | 离线基准集 |
| | `faq_direct_rate` / `faq_bridged_rate` | L0 FAQ 直答率 / FAQ 灰区候选成功桥接进精排占比 | 批次与大盘统计维度 | 双通道 & 线上大盘 |
| | `rerank_ok_rate` & `latency_p50/p95` | BGE 精排健康率与端到端响应延迟 P50 / P95 分位值 | 批次与大盘统计维度 | 全链路 |
| **白盒审计与人工复核** | `metric_details_json` | `AuditedFaithfulness` / `AuditedCorrectness` 拦截留存的逐句拆解 `statements` 与逐条真值判定 `verdicts` | 通过 Python `contextvars.ContextVar` 在协程内无侵入采集 | 全部 RAGAS 计分样本 |
| | `review_status` | 边界拒答题（`NO_ANSWER` / `OUT_OF_SCOPE` -> 自动标 `MANUAL`）、生成失败题（`GENERATION_FAILURE`）及人工复核结论 | 系统自动分流 + 管理员在诊断抽屉提交复核 | 全部评测结果 |

---

## 4. MySQL 数据库表设计（`devops/mysql/sql/final.sql`）

5 张评测与可观测业务表统一定义于 `devops/mysql/sql/final.sql`（遵循自增主键 `id` + 32 位业务唯一键 + 可空唯一键 GORM `*string` 规范）：

1. **`rag_eval_dataset`**：评测数据集表（`dataset_id`、`name`、`description`、`case_count`、`created_by`、`created_at`、`updated_at`）。
2. **`rag_eval_case`**：评测基准用例表（`case_id`、`dataset_id`、`external_id`、`question`、`previous_question`、`expected_channel`、`expected_behavior`、`expected_faq_id`、`golden_doc_id`、`evidence_json`、`reference_answer`、`answer_check`、`enabled`、`created_at`、`updated_at`）。
3. **`rag_eval_run`**：评测运行批次表（`run_id`、`name`、`run_type` [`OFFLINE` | `ONLINE_SAMPLE`]、`channel_mode` [`DUAL_CHANNEL` | `RAG_ONLY`]、`include_faq_bridge`、`dataset_id`、`status` [`QUEUED` | `GENERATING` | `SCORING` | `SUCCEEDED` | `FAILED` | `CANCELLED`]、`total_cases`、`generated_cases`、`scored_cases`、`failed_cases`、`metrics_json`、`config_snapshot_json`、`judge_config_json`、`summary_json`、`error_message`、`created_by`、`started_at`、`finished_at`、`created_at`）。
4. **`rag_eval_result`**：逐题评测明细与白盒判定表（包含 `rewritten_queries_json`、`intent`、`retrieval_strategy`、`agent_trace_json`、`expected_channel`、`actual_channel`、`routing_matched`、`retrieved_contexts_json`、`used_source_ids_json`、`source_evidence_passed`、`missing_evidence_json`、5 项 RAGAS 浮点指标列、`metric_details_json`、`errors_json`、`review_status`、`review_note`）。
5. **`rag_eval_trace`**：线上真实对话全量观测快照表（保存会话与消息关联 ID、实际走通通道、意图与检索策略、LangGraph 步骤轨迹、完整召回父块原文、生效提示词版本字典、PGVector 索引签名 `index_signature`、总耗时与精排耗时、客户 `UP`/`DOWN` 反馈）。

---

## 5. Python `RagasRunner` gRPC 服务设计

取代传统独立 HTTP 评测小脚本，OmniDesk 将 RAGAS 0.4.4 评测执行器直接内聚在 `ai-python/app/eval/ragas_runner.py` 中，通过 `proto/omnidesk/ai/v1/ai_engine.proto` 的强类型 gRPC 接口对外服务：

```protobuf
service AiEngineService {
  rpc Health(HealthRequest) returns (HealthResponse);
  rpc ScoreRagBatch(ScoreRagBatchRequest) returns (ScoreRagBatchResponse);
}
```

### 关键工程特性

1. **白盒审计钩子（`AuditedFaithfulness` & `AuditedCorrectness`）**：继承 RAGAS 0.4.4 `ragas.metrics.collections` 中的 `Faithfulness` 与 `FactualCorrectness`，重写 `_create_statements`、`_create_verdicts` 与 `_verify_claims`，利用协程安全的 `METRIC_AUDIT: ContextVar` 实时捕获裁判模型拆解出的每一个事实子句及其判定理由，序列化入 `EvalSampleScore.metric_details_json`。
2. **单样本单指标容错隔离**：通过 `asyncio.Semaphore(concurrency)` 控制并发度，每个指标独立包裹 `asyncio.wait_for(..., eff_timeout)`；单个指标超时或返回越界值仅将该指标记入 `null_metrics` 并记录异常类型名至 `errors`，**绝不中断同样本其他指标或整批任务**。
3. **严格隐私与密钥脱敏**：`judge_signature` 严格剥离 `api_key`；异常日志仅打印 `sampleId`、`metric` 与 `type(exc).__name__`，绝不输出提问原文、召回正文或密钥。

---

## 6. Go 后端分层与 19 个管理端 HTTP 接口

### 6.1 Go 代码落位（遵循 `AGENTS.md`）

```text
backend-go/internal/
├── handler/eval/
│   ├── handler.go         # /api/admin/eval/** 19 个 Gin HTTP 路由与管理员角色鉴权
│   └── handler_test.go    # 接口鉴权、路由匹配与参数校验单测
└── service/eval/
    ├── dto.go             # 数据集、用例、批次、白盒明细、双批次对比与 Trace DTO
    ├── service.go         # EvalTraceRecorder 实现、数据集 CRUD、JSONL 导入、默认题库初始化与 Trace 沉淀
    ├── runner.go          # 离线双通道回放协程、线上抽样协程、Redis 批次锁与取消控制
    ├── summary.go         # 5 项指标均值、路由准确率、黄金证据核验、P50/P95 分位与双批次 Delta 计算
    └── service_test.go    # 全链路评测编排与对比单测
```

### 6.2 HTTP 接口清单（前缀 `/api/admin/eval`，要求登录且 `access == "admin"`）

| 序号 | 方法与路径 | 接口职责 |
| :---: | :--- | :--- |
| 1 | `GET /api/admin/eval/health` | 探测 `ai-python` RAGAS 裁判引擎连通性、裁判模型、Embedding 可达性与 `judgeFingerprint` |
| 2 | `GET /api/admin/eval/overview` | 获取近 N 次成功批次指标趋势、最新批次摘要、近 7 天线上通道流量分布与点赞/点踩统计 |
| 3 | `GET /api/admin/eval/datasets` | 查询全部评测数据集列表 |
| 4 | `POST /api/admin/eval/datasets` | 新建评测数据集 |
| 5 | `POST /api/admin/eval/datasets/bootstrap-default` | 一键导入仓库内置的 `docs/rag-retrieval-cases.jsonl` 默认基准测试集 |
| 6 | `DELETE /api/admin/eval/datasets/:datasetId` | 删除指定评测数据集及其下属用例 |
| 7 | `GET /api/admin/eval/datasets/:datasetId/cases` | 分页与多条件筛选数据集下的评测用例 |
| 8 | `POST /api/admin/eval/datasets/:datasetId/cases` | 在数据集下新增单条评测用例 |
| 9 | `POST /api/admin/eval/datasets/:datasetId/import` | 批量导入 `casesJsonl` 与可选 `referencesJsonl` 用例 |
| 10 | `PUT /api/admin/eval/cases/:caseId` | 编辑单条评测用例（含补充 `referenceAnswer`、`expectedChannel`、`goldenDocId`、`evidence`） |
| 11 | `DELETE /api/admin/eval/cases/:caseId` | 删除单条评测用例 |
| 12 | `GET /api/admin/eval/runs` | 分页筛选评测批次列表（按 `runType`、`status`、`datasetId`） |
| 13 | `POST /api/admin/eval/runs` | 发起离线数据集评测批次（可选 `DUAL_CHANNEL` / `RAG_ONLY`、`includeFaqBridge`、目标指标集） |
| 14 | `POST /api/admin/eval/runs/online-sample` | 发起线上 Trace 抽样无参考评测批次（按指定 Trace ID 列表或过滤条件随机抽样） |
| 15 | `GET /api/admin/eval/runs/compare` | 对比同裁判指纹的两个批次（`beforeRunId` vs `afterRunId`），返回全局与逐题指标 Delta |
| 16 | `GET /api/admin/eval/runs/:runId` | 查询单个评测批次详情、冻结快照与实时阶段进度 |
| 17 | `POST /api/admin/eval/runs/:runId/cancel` | 安全取消正在执行中的评测批次 |
| 18 | `GET /api/admin/eval/runs/:runId/results` | 分页筛选批次下的逐题评测结果（支持 `lowScoreOnly`、实际通道、复核状态、关键词过滤） |
| 19 | `GET /api/admin/eval/results/:resultId` & `POST .../review` / `GET /traces` & `POST /traces/:traceId/promote` | 查看单题完整白盒审计明细并提交人工复核；分页检索线上问答 Trace 并一键沉淀为数据集回归用例 |

*(注：静态路径 `/runs/compare` 与 `/runs/online-sample` 均在参数路由 `/runs/:runId` 之前精确挂载。)*

---

## 7. 管理后台可视化设计（`frontend/admin`）

管理后台在「可观测性 -> RAG 评测」（`/observability/rag-eval`，权限 `canAdmin`）严格使用 `@ant-design/pro-components`、`antd` 与 `@ant-design/charts` 原生组件 props 和主题 Token 构建 4 个核心工作视图：

1. **评测总览与版本对比**：顶部展示裁判引擎健康状态灯、批次切换器、「发起离线评测」弹窗、「双批次对比」选择器及实时进度条；中部通过 `StatisticCard.Group` 呈现 5 项 RAGAS 均分（带基线涨跌 Delta）与路由准确率、证据通过率、P50/P95 延迟；图表区集成 `@ant-design/charts` 的 **趋势折线图（`Line`）**、**对比分组柱状图（`Column`）** 与 **近 7 天线上通道占比环形图（`Pie`）**；底部 `Descriptions` 展示冻结的 Prompt 版本、PGVector 索引签名与 `judgeFingerprint`。
2. **逐题白盒诊断明细**：`ProTable` 支持一键筛选低分题或错路由题；点击行打开右侧宽幅 `Drawer`，完整展示识别意图、检索策略、LangGraph 逐步工具耗时 `Timeline`、召回父块列表（区分 `doc:` 与 `faq:` 来源、精排分、是否被最终回答引用、黄金证据词命中状态）以及 **RAGAS 逐句 `statements` & `verdicts` 真值核验表**，并支持管理员提交复核结论。
3. **评测数据集管理**：支持一键初始化仓库默认飞书基准集、JSONL 批量导入及单题标准答案在线编辑。
4. **线上 Trace 观测与抽样**：支持按点踩 `DOWN`、`NO_EVIDENCE`、`faqBridged`、时间区间检索线上真实问答快照，勾选或按条件抽样发起 `ONLINE_SAMPLE` 评测，并支持单题一键「沉淀到测试集」形成数据飞轮。

---

## 8. 启动与验证说明

1. **环境配置**：在根目录 `.env` 中配置 `RAGAS_JUDGE_API_KEY`、`RAGAS_JUDGE_MODEL=doubao-seed-2-1-pro-260915`、`RAGAS_JUDGE_BASE_URL=https://ark.cn-beijing.volces.com/api/v3`；按需启动 `tools/rag-models`（`:18080`）提供本地 `BAAI/bge-m3` 向量服务。
2. **服务启动**：依次启动 `ai-python`（`:50051`）与 `backend-go`（`:8091`），即可在管理后台 `:8000` 使用全部离线与线上评测功能。
3. **自动化测试回归**：
   - Python 单测：`cd ai-python && uv run pytest`（覆盖 `RagasRunner` 裁判指纹稳定性、`BgeM3HttpEmbeddings` 适配、方舟禁用思考参数、逐句白盒审计捕获与异常脱敏）。
   - Go 单测：`cd backend-go && go test -v -race ./internal/service/eval/... ./internal/handler/eval/...`（覆盖 19 个管理端路由鉴权、双通道评测回放、汇总分位计算、同指纹对比校验、线上 Trace 采集与一键沉淀）。
