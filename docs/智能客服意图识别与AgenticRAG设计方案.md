# 智能客服意图识别与 Agentic RAG 设计方案

> **文档状态**：已落地实施  
> **适用范围**：Go 核心业务与实时网关（`backend-go/`）、Python AI 编排与混合检索服务（`ai-python/`）、跨语言 gRPC 契约（`proto/omnidesk/`）、本地算力推理服务（`tools/rag-models/`）、客户页卡片协议（`frontend/api/`）及 RAG 可观测评测体系  
> **关联文档**：[智能客服Agent设计.md](智能客服Agent设计.md)、[智能客服上下文与会话记忆技术设计.md](智能客服上下文与会话记忆技术设计.md)、[FAQ通道设计方案.md](FAQ通道设计方案.md)、[PGVector混合检索与重排设计方案.md](PGVector混合检索与重排设计方案.md)、[RAG可观测性与RAGAS评测设计方案.md](RAG可观测性与RAGAS评测设计方案.md)

---

## 1. 背景、系统能力与核心架构决策

### 1.1 双栈协同的 L0 FAQ + L1 Agentic RAG 体系

OmniDesk 采用 **`Go（高并发网关、无锁 FAQ 与事务状态机） + Python（原生 LangGraph 状态图、PGVector 混合检索与多模态编排）`** 双栈协同架构，构建了高低快慢互补的智能问答主链路：

1. **L0 Go 进程内 FAQ 毫秒直出通道**（`backend-go/internal/faqengine/` & `internal/service/faq/`）：纯文本客户消息先经规范化精确映射、本地过期 LRU + Redis 正负缓存 + `singleflight` 防击穿、纯 Go `Bleve`（CJK 分词 BM25，通过 `atomic.Pointer[Snapshot]` 无锁热切换）与本地 `:18080` 语义向量补召回；高置信命中时直接在 Go 侧单事务落库回复（**0 次大模型调用**），灰区候选则组装为 `FaqBridgeCandidate` 随 gRPC 流请求桥接至 Python。
2. **L1 Python 双路父子块混合检索与精排底座**（`ai-python/app/rag/`）：基于 `psycopg_pool` 异步直连 PostgreSQL + `pgvector`，执行 Markdown 结构感知父子切片、`BAAI/bge-m3` 1024 维稠密余弦召回 + 稀疏词项倒排内积召回、多分支 RRF（Reciprocal Rank Fusion）融合（含 Go 透传的 `faq:` 灰区桥接候选）、`BAAI/bge-reranker-v2-m3` 统一交叉编码精排以及多产品 Top-1 覆盖保护。
3. **高可用多模型候选与视觉降级链**（`ai-python/app/clients/llm.py`）：基于 `AsyncOpenAI` 封装 DeepSeek 主对话模型 + 多组火山方舟（Volcengine Ark）备用 Key 失败冷却自动轮转，以及火山方舟多模态视觉模型链（`lite -> turbo -> pro`）。
4. **内部引用剥离与流式推送协议**（`StreamDeltaFlusher` & `backend-go/internal/ws/`）：支持 `[资料N]` 内部引用标签在流式推送期间实时剥离与最终来源归属提取（最多保留 2 篇高频主文档），通过 gRPC `StreamDelta` -> WebSocket `ai.message.delta`（含累计 `reasoning` 与累计 `text`）低延迟推送。
5. **独立本地推理与评测闭环**：`tools/rag-models`（FastAPI + PyTorch / MPS / CUDA，端口 `:18080`）物理隔离托管 Embedding、Reranker 与微调意图 BERT；`ai-python/app/eval/ragas_runner.py` 集成 RAGAS 0.4.4 支撑离线基准与线上 Trace 抽样评测。

### 1.2 核心架构决策矩阵

| 决策维度 | 最终落地结论 |
| :--- | :--- |
| **编排框架与跨语言边界** | Python `ai-python` 采用原生 **`langgraph.graph.StateGraph`** 构建 8 节点状态图；Go `backend-go` 通过 `internal/port.AiEnginePort` 接口隔离底层 gRPC 适配器（`internal/adapter/pygrpc`），所有 MySQL 业务副作用由 Python 回调 Go `:50052` `BusinessToolService` 执行。 |
| **工具设计与双通道关系** | **不拆散现有双通道**：保留 Go L0 FAQ 毫秒快车道；进入 Python L1 Agent 后将 **文档 RAG + FAQ 灰区桥接合并为统一的 `search_knowledge` 工具**，配合按需原图细查 `inspect_attachment`、转人工 `transfer_to_human` 及 3 个工单工具（`create_work_order` / `cancel_work_order` / `query_work_orders`），共 6 个高内聚工具（`RAG_ONLY` 评测模式下仅暴露 `search_knowledge`）。 |
| **意图路由与检索策略** | 落地 **三级意图路由漏斗（`<1µs` 确定性规则快路径 -> `<30ms` 本地微调 BERT 二分类 -> 灰区非思考轻量 LLM）**，并在 `search_knowledge` 内部封装 **`DIRECT`、`DECOMPOSE`、`STEP_BACK`、`HYDE`** 四类检索策略。 |
| **上下文工程与多图处理** | 遵循 **外置、隔离、按需加载、阈值压缩 + 稳定前缀缓存**：多图/视频原件外置七牛云 Kodo，由 `ContextCompactor` 调用独立视觉请求提取结构化摘要并写入 LRU 缓存；主 Agent 仅持紧凑媒体索引，需核查单张原图局部细节时按 `attachment_id` 调用 `inspect_attachment` 定向回读。 |
| **分阶段深度思考策略** | 意图分类、Query Rewrite、HyDE 及 `react_reason` 工具规划轮 **显式关闭 `thinking`**（配合 `PLANNING_ONLY_SUFFIX` 与 `64`/`24` 字符早停输出 `READY`）；**仅在最终知识回答轮（`final_answer`）开启 DeepSeek `thinking` 流式深度生成**。 |
| **并发控制与容错闭环** | Go 侧基于 `go-redis/v9` 纯字符串 `SetNX` + Lua 脚本维护大会话互斥锁 `im:agent:lock:{conversationId}`；轮次被抢占时通过 `context.Canceled` 沿 HTTP/2 级联触发 Python `asyncio.CancelledError` 即时停流；流式输出强制校验显式 `finish_reason`，异常断流统一落入 `fallback_handoff` 下发转人工卡片。 |
| **评测可观测表结构** | 在 `devops/mysql/sql/final.sql` 的 `rag_eval_result` 与 `rag_eval_trace` 表中内置 `intent`、`retrieval_strategy`、`agent_trace_json` 字段及索引，经 `TraceSnapshot` Protobuf 全链路回传至管理后台白盒诊断抽屉。 |

---

## 2. 总体架构、并发闭环与 LangGraph 状态图编排

### 2.1 端到端全链路拓扑

```mermaid
flowchart TD
    U["客户发送消息 (backend-go im/chat.go)"] --> OB["同事务落库 im_message + im_outbox(ai.reply.requested)<br/>更新 im_session.current_generation_id"]
    OB --> BUS["Go eventbus/ai_handler.go 消费事件"]
    BUS --> LOCK{"Redis SETNX 大会话互斥锁<br/>im:agent:lock:{conversationId}"}
    LOCK -->|抢锁失败且轮次已失效| DROP["直接幂等结束"]
    LOCK -->|抢锁失败但轮次仍存活| RETRY["交由 Outbox 租约稍后重试"]
    LOCK -->|抢锁成功| L0{"纯文本咨询 Go L0 FAQPort<br/>(Bleve CJK BM25 + 向量补召回)"}
    L0 -->|DirectHit 高置信直中| R0["Go 单事务直出 FAQ 回复 + 记录 EvalTrace"]
    L0 -->|未直中 携带 FaqBridgeCandidate| TASK["创建 agent_task(RUNNING)<br/>gRPC StreamAgentReply 调用 ai-python (:50051)"]

    TASK --> COMP["ContextCompactor.prepare_turn_context<br/>七牛云附件视觉摘要提取(LRU) + 12,000 字符预算历史压缩"]
    COMP --> GRAPH

    subgraph GRAPH["Python 原生 LangGraph StateGraph (AgentOrchestrator)"]
        direction TB
        IR["1. intent_router<br/>Tier1 规则 -> Tier2 本地 BERT (:18080) -> Tier3 轻量 LLM"]
        IR -->|"CHITCHAT / GENERAL"| DIRECT["2. direct_reply<br/>无工具直接流式秒回"]
        IR -->|"HANDOFF_HUMAN"| CARD["3. handoff_card<br/>构造转人工确认卡片"]
        IR -->|"DOMAIN_KNOWLEDGE / WORK_ORDER"| REASON["4. react_reason<br/>稳定前缀 + 关闭 thinking + Planning 早停<br/>流式解析 tool_calls 与显式 finish_reason"]
        REASON -->|"tool_calls 非空且未超步数"| ACT["5. react_act<br/>只读工具并发 / 写工具串行回调 Go :50052<br/>收集 EvidenceHits + StepTrace + 折叠旧长轨迹"]
        ACT -->|"触发 transfer_to_human"| CARD
        ACT -->|"步数已达上限"| SYNTH["6. synthesize<br/>强制收敛标记 forced_synthesize=True"]
        ACT -->|"继续下一轮推理"| REASON
        REASON -->|"无 tool_calls 显式结束"| FINAL["7. final_answer<br/>NO_EVIDENCE 护栏校验 / 开启 thinking 流式生成最终回答"]
        SYNTH --> FINAL
        DIRECT & REASON & FINAL -->|"模型报错 / 超时 / 断流 / 检索不可用"| FB["8. fallback_handoff<br/>异常统一兜底：安抚文案 + 转人工卡片"]
    end

    DIRECT & CARD & FINAL & FB --> FIN["Go persistAgentOutcome 单事务落库<br/>im_message + Outbox + agent_task(user_visible=1) + EvalTrace"]
    FIN --> UNLOCK["Lua 原子校验 Token 释放 Redis 会话锁"]
```

### 2.2 大会话级 Redis 分布式互斥锁与跨语言级联取消

为避免客户短时间连发多条消息或多协程并发消费同一大会话事件导致**双路模型并发推理、WebSocket 增量帧交错闪烁**，Go 侧 `ai_handler.go` 实现了严格的互斥与抢占闭环：

1. **纯字符串加锁与 Lua 原子解锁（严格遵循 `AGENTS.md`）**：
   - 锁键格式：`im:agent:lock:{conversationId}`；
   - 加锁：通过 `go-redis/v9` 执行 `SET im:agent:lock:{convId} {token} NX EX 120`（租约对齐 `reply_lease_seconds = 120s`，高于单轮 `60s` 超时预算）；
   - 解锁：通过 Lua 脚本原子比对 `token` 一致后执行 `DEL`，杜绝超时后误删下一轮新锁：
     ```lua
     if redis.call("get", KEYS[1]) == ARGV[1] then
         return redis.call("del", KEYS[1])
     else
         return 0
     end
     ```
2. **新消息抢占与 HTTP/2 级联停流**：
   - 当 `gen1` 正在流式生成期间，客户又发送了新消息（`im_session.current_generation_id` 更新为 `gen2`）或点击了转人工（产生 `QUEUEING` / `HUMAN_AGENT` 会话）；
   - Go 侧在收到下一片 `StreamDelta` 时调用 `loadAliveAgentSession` 发现 `gen1` 已失效，立即向 gRPC 流回调返回 `context.Canceled`；
   - Python `grpc.aio` 收到客户端取消信号后在当前 `await` 点抛出 `asyncio.CancelledError`，`AgentOrchestrator.run_stream` 与 `LLMClient.stream_turn` 立即关闭底层 OpenAI HTTP 连接并安静退出（不发送错误兜底卡片），Go 侧将 `gen1` 的 `agent_task` 更新为 `ABANDONED` 并释放 Redis 锁，供 `gen2` 紧接着获取锁并在包含最新消息的完整上下文中作答。

### 2.3 流式 Tool-Use Loop、Planning 早停与显式 `finish_reason` 守卫

在 `ai-python/app/clients/llm.py` 与 `app/agent/graph.py` 中，ReAct 循环针对首字延迟与防断流做了三项核心工程优化：

1. **`ToolCallAccumulator` 流式聚合与显式 `finish_reason` 判定**：
   - 逐片吸收 SSE `delta.tool_calls`、`delta.content` 与 `delta.reasoning_content`，并记录流末尾的 `finish_reason`：
     - `TOOL_CALLS` / `FUNCTION_CALL`（且解析出有效工具调用）-> 进入 `react_act`；
     - `STOP` / `END_TURN`（且无工具调用）-> 明确判定正常结束；
     - `LENGTH` -> 若发生在工具参数 JSON 拼装阶段，直接判定为 `STREAM_INTERRUPTED` 拒绝执行残缺参数；若发生在纯文本回答且正文非空则允许安全截断；
     - **流提前 EOF / 缺失合法 `finish_reason`** -> **严禁将残缺半句话当作成功回复落库**，若尚未吐出任何 Token 且配了备用 Key 则自动切换备用模型重试，否则统一返回 `STREAM_INTERRUPTED` 转入 `fallback_handoff`。
2. **Planning `READY` 早停机制（消除双倍生成浪费）**：
   - 当 `LLM_THINKING_ENABLED=true` 且非工单意图时，`react_reason` 规划轮会在系统提示词末尾附加 `PLANNING_ONLY_SUFFIX`（指示模型若需查资料直接输出 `tool_calls`，若资料已充足仅输出单词 `READY`，不要在规划轮长篇大论写最终答案），同时设置 `early_stop_plain_chars`（首轮 `64` 字符，工具回喂后 `24` 字符）；
   - 一旦模型未发起 `tool_calls` 且纯文本超过早停阈值，`LLMClient.stream_turn` 立即主动关闭规划流并返回 `READY`，无缝切入 `final_answer` 节点开启 `thinking` 流式生成面向客户的深度回答，立省一整轮冗余输出耗时。
3. **读写工具并发/串行自适应调度**：
   - 在 `react_act` 节点中，若当步工具全部为只读工具（如并发执行多个 `search_knowledge` 或 `inspect_attachment`），通过 `asyncio.gather` 并发提速；
   - 一旦包含任何写副作用工具（`create_work_order`、`cancel_work_order`、`transfer_to_human`），自动切换为**严格按序串行执行**，确保 `agent_operation` WAL 步序与业务状态变更确定可预测。

---

## 3. 三级意图路由与四类检索策略

### 3.1 五大标准意图与三级漏斗设计

`IntentClassifier`（`ai-python/app/agent/intent.py`）定义了 5 类标准路由意图（`IntentType`）：`CHITCHAT`（寒暄致谢）、`GENERAL`（通用非业务问答）、`HANDOFF_HUMAN`（明确要求转人工）、`WORK_ORDER`（发票与 Bug 工单办理/查询/撤回）、`DOMAIN_KNOWLEDGE`（飞书产品知识问答）。此外，若客户仅上传了图片或视频而未附带文字，`intent_router` 会通过 `MEDIA_FAST_PATH`（`0ms`）直通 ReAct 循环结合视觉摘要排查。

```mermaid
flowchart LR
    Q["当前用户提问 + 上一轮提问 + 最近2条历史"] --> T1{"Tier 1: 确定性规则快路径<br/>match_rule_fast_path (<1µs)"}
    T1 -->|明确转人工正则| H["HANDOFF_HUMAN<br/>-> handoff_card"]
    T1 -->|明确查单/建单/撤单快路径| WO1["WORK_ORDER<br/>-> react_reason"]
    T1 -->|短寒暄/致谢词表 (<=8字)| C1["CHITCHAT<br/>-> direct_reply"]
    T1 -->|未命中 检查强工单线索词| CUE{"含发票/税号/Bug/工单等强线索?"}
    CUE -->|否| T2["Tier 2: 本地微调 BERT 二分类<br/>tools/rag-models POST /v1/classify (<30ms)"]
    T2 -->|"domain_score >= 0.70"| DK["DOMAIN_KNOWLEDGE<br/>-> react_reason"]
    T2 -->|"domain_score <= 0.30"| G["GENERAL<br/>-> direct_reply"]
    T2 -->|"0.30 < score < 0.70 灰区或服务离线"| T3["Tier 3: 轻量非思考 LLM JSON 分类<br/>(enable_thinking=False, max_tokens=80)"]
    CUE -->|是 跳过二分类防误判| T3
    T3 -->|解析成功或超时安全兜底| OUT["输出最终 IntentDecision"]
```

#### 本地微调 BERT 二分类端点（`tools/rag-models/server.py`）

复用本地算力推理进程 `tools/rag-models`（端口 `:18080`，支持 CUDA / Apple Silicon MPS / CPU 自动探测与 FP16 加速），提供微调训练脚本 `tools/rag-models/train_intent_bert.py` 与在线推理端点 `POST /v1/classify`：

```json
// Request: POST http://127.0.0.1:18080/v1/classify
{
  "text": "多维表格单表最多支持多少行数据？",
  "previous_question": ""
}

// Response
{
  "model": "intent-bert-zh",
  "label": "DOMAIN_KNOWLEDGE",
  "domain_score": 0.9642,
  "general_score": 0.0358,
  "elapsed_ms": 14
}
```

当 `previous_question` 非空时，模型按 `[CLS] 上一轮问题 [SEP] 当前问题 [SEP]` 拼接编码，确保多轮短追问（如“那怎么导出呢？”）能准确识别为 `DOMAIN_KNOWLEDGE`。未挂载微调权重或超时（`0.6s`）时自动平滑回退至 Tier 3 轻量 LLM，不影响服务启动。

### 3.2 四类检索策略与父子块混合打分公式

`KnowledgeRetriever`（`ai-python/app/rag/retriever.py`）与 `PgVectorStore`（`ai-python/app/rag/pgvector_store.py`）在 `search_knowledge` 工具底层实现了四类自适应检索策略：

| 检索策略 (`strategy`) | 适用问题特征 | 内部执行机制 | 延迟与调用开销 |
| :--- | :--- | :--- | :--- |
| **`DIRECT`（直接检索）** | 单一目标、表述清晰的标准产品功能咨询 | 按需执行多轮指代消解改写（`rewrite_queries` 产出 1~2 条独立查询），并发执行 PGVector 稠密+稀疏子块召回与 FAQ 灰区 RRF 融合，再经 BGE Reranker 精排 | 默认首选；单句清晰提问 0 次额外 LLM，约 `150~400ms` |
| **`DECOMPOSE`（子查询拆解）** | 跨产品对比（如“飞书文档和多维表格权限有什么区别”）、多子问题复合提问 | 由 Agent 在 `tool_calls` 参数中直接拆解出 2~3 条独立 `sub_queries`，通过 `asyncio.gather` 并发检索并通过 `merge_branches_rrf` 去重融合，配合 `cover_multiple_products` 保障每个提及产品至少保留 Top-1 证据 | 0 次额外 LLM，并发总耗时接近单次检索 |
| **`STEP_BACK`（上位概念回溯）** | 多轮细节追问，或具体报错过于琐碎导致首轮无命中需退回总览规则文档 | Agent 提供更高层级的抽象查询 `step_back_query`（如回溯“多维表格权限与使用限制总览”），与当前具体问题 `[clean_query, step_back_query]` 双路并发召回融合精排 | 0 次额外 LLM |
| **`HYDE`（假设性文档检索）** | 用户纯口语描述故障现象缺乏官方术语，或首轮 `DIRECT` 空命中后的自纠正升级 | 调用一次关闭思考、限长 `140` Token 的快速 LLM（`HYDE_GENERATE`）生成假设性帮助文档段落，与原问题双路召回后统一用**真实用户问题**做 BGE 精排 | `+1` 次轻量 LLM（超时 `3.5s` 自动降级 `DIRECT`） |

#### HyDE 防幻觉三条铁律

1. **只进向量召回，绝不作证据**：`hyde_doc` 仅用于 PGVector 召回候选父块，**绝不写入 `recorded_queries`，绝不注册进 `_TurnRuntime.evidence_hits`，绝不分配 `[资料N]` 喂给最终回答模型**。
2. **精排严格锚定真实用户问题**：调用 `bge_client.rerank(clean_query, ...)` 时，Query 固定为用户的真实独立查询 `clean_query`，严禁用假设文档当精排 Query。
3. **超时静默降级**：HyDE 生成超时或失败时自动回退为 `DIRECT`，不中断检索链路。

#### PGVector 父子块稠密+稀疏融合公式

子块（目标 `300` 字，上限 `400` 字，重叠 `50` 字）负责高灵敏度召回，父块（目标 `1000` 字，上限 `1400` 字，保留完整 Markdown 标题路径与表格表头）负责提供完整语义上下文：

- 子块融合得分：`child_fused = 0.65 * clamp(dense_cosine, 0, 1) + 0.35 * clamp(sparse_ip / max(max_sparse, 0.50), 0, 1)`
- 父块聚合得分：`parent_score = top1_child_score + 0.10 * top2_child_score`
- 多查询分支与 `faq:{faq_id}` 灰区候选统一通过 RRF（`1 / (1 + rank)`）合并后，截取前 `12` 个候选交由 `:18080/v1/rerank` 交叉编码重排；若重排服务离线则优雅降级保留混合融合排序（`rerank_status = "FALLBACK"`）。

---

## 4. Agent 工具契约与消息卡片协议

固定工具 Schema 定义在 `ai-python/app/agent/graph.py` 的 `FIXED_TOOL_SCHEMAS` 中，顺序在单轮循环内严格锁定以保护服务端 Prompt Prefix Cache：

1. **`search_knowledge`**：检索飞书官方文档与精选 FAQ 知识库（参数：`query`、`strategy` [`DIRECT`|`DECOMPOSE`|`STEP_BACK`|`HYDE`]、`scope` [`ALL`|`DOC_ONLY`|`FAQ_ONLY`]、`product`、`sub_queries`、`step_back_query`）。命中的文档通过 `_TurnRuntime.register_hits` 按 `doc_id + snippet[:80]` 全局去重并分配单调递增编号 `[资料1]`、`[资料2]`。
2. **`inspect_attachment`**：当上下文中的媒体摘要缺少局部细节（如具体报错码、票据号码、税号、金额）时，按 `attachment_id` 与 `focus_question` 定向回读单张原图或单段视频。**越权防护**：强制校验 `attachment_id` 必须存在于当轮会话构建的 `rt.allowed_attachments` 白名单中，跨会话 ID 一律拒绝（`FORBIDDEN`）。
3. **`create_work_order` / `cancel_work_order` / `query_work_orders`**：8 场景客服工单创建、增量更新、取消与只读进度查询（详见 [客服工单工具技术方案.md](客服工单工具技术方案.md)）。
4. **`transfer_to_human`**：当客户要求转人工、问题需企业后台人工介入或反复检索无果时调用，携带幂等 `ToolOperationContext` 回调 Go `BusinessToolService.RequestHumanHandoff` 并构造 `CardPayload(type="HANDOFF")`。

### 消息卡片协议与前端原生渲染

Protobuf `CardPayload` 支持三类标准化卡片（经 Go `imservice.NormalizeCardType` 映射落库为 `im_message.message_type = "CARD"`）：

- `human_handoff`（转接人工客服卡片）：携带 `title`、`description`、`action_text`；`frontend/api/src/components/MessageContent.tsx` 使用 `@chatui/core` 原生 `<Card>` + `<CardTitle>` + `<CardText>` + `<CardActions><Button>` 渲染，点击按钮触发转人工排队，已在排队或人工接待中时按钮自动禁用防重。
- `work_order`（工单回执与进度卡片）：展示工单单号、场景、当前状态与最新处理进度。
- `faq_list`（常见问题推荐列表卡片）。

---

## 5. Agent 上下文工程（外置、隔离、按需加载、压缩与前缀缓存）

系统遵循「**原始大对象永久可访问，但不常驻模型工作上下文**」的工程原则：

```mermaid
flowchart LR
    M["客户上传多张截图/录屏视频"] --> KODO[("① 外置: 七牛云 Kodo<br/>保存原件, 消息仅存 attachment_id")]
    KODO --> VSUB["② 隔离: ContextCompactor 独立视觉批次<br/>火山方舟提取结构化摘要 -> 写入 LRU 缓存"]
    VSUB -->|"仅注入单行结构化媒体索引"| CTX["主 Agent 工作台上下文<br/>[静态前缀: System Prompt + 固定顺序 Tools]<br/>+ [预算压缩历史] + [媒体索引] + [当轮轨迹]"]
    CTX -->|"③ 按需加载: inspect_attachment(att_id, focus)"| LOAD["白名单鉴权后定向精读单张原图<br/>仅将局部客观事实回填 Tool 观察结果"]
    LOAD --> CTX
    CTX -->|"④ 阈值压缩 & 旧步折叠"| COMP["超 12,000 字增量压缩早期历史<br/>fold_stale_observations 折叠旧步 >1200 字结果"]
```

1. **外置（Externalization）**：图片/视频二进制原件托管于七牛云 Kodo；多轮历史中绝不重复灌入前几轮召回的大段 RAG 原始文档块（完整召回快照异步归档至 `rag_eval_trace.retrieved_contexts_json`）。
2. **隔离（Isolation）**：多图识图在独立的视觉请求中批量完成，产出的海量视觉 Token 在提取完 `{productModule, errorCode, summary}` 后立即释放，零污染文本主 Agent 上下文，同时彻底打通「看图提取报错码 -> `search_knowledge` 查官方文档 -> 给出排障方案或提 Bug 工单」的跨模态闭环。
3. **按需加载（On-Demand Loading）**：摘要有损时通过 `inspect_attachment` 精准回读目标单张附件，拒绝全量重读。
4. **稳定前缀最大化 KV Cache 命中**：同一轮 ReAct 循环内 `System Prompt` 与 `FIXED_TOOL_SCHEMAS` 字节级固定在头部，工具调用与观察结果严格在尾部追加（Append-Only），仅在历史超阈值时批量压缩，最大化命中 DeepSeek / 火山方舟服务端 Prompt Prefix Cache。

---

## 6. 无依据护栏、异常兜底与脱敏规范

1. **`NO_EVIDENCE` 零幻觉护栏**：在 `final_answer` 节点中，若本轮执行过 `search_knowledge` 但 `evidence_hits` 为空，且无附件摘要与工单观察结果，系统直接短路返回标准引导文案（`NO_EVIDENCE_MESSAGE`），标记 `reply_status = "NO_EVIDENCE"`，严禁模型脱离文档凭空编造飞书产品规则。
2. **统一 `FallbackHandoff` 闭环**：当遇到 `MODEL_ERROR`、`MODEL_TIMEOUT`、`STREAM_INTERRUPTED`、`RETRIEVAL_ERROR` 或未捕获图异常（`GRAPH_ERROR`）时，统一输出安抚说明与转人工确认卡片，并在 `rag_eval_trace.answer_status` 中保留真实错误码供后台监控诊断。
3. **结构化日志脱敏（遵循 `AGENTS.md`）**：Go 侧 `zap`（`logger.L()`）与 Python 侧 `logging` 仅记录 `conversationId`、`generationId`、`intent`、`strategy`、`step`、`toolName`、`hitCount`、`elapsedMs`、`status` 与异常类名，**严禁打印客户提问原文、签名 URL、召回文档正文、模型回复正文或任何 API Key**。

---

## 7. 数据库可观测扩展与双端代码落位

### 7.1 MySQL 可观测字段（`devops/mysql/sql/final.sql`）

`rag_eval_result` 与 `rag_eval_trace` 表均内置以下 Agent 可观测列及索引：

```sql
  `intent` varchar(32) NOT NULL DEFAULT '' COMMENT '识别意图：GENERAL CHITCHAT HANDOFF_HUMAN WORK_ORDER DOMAIN_KNOWLEDGE',
  `retrieval_strategy` varchar(32) NOT NULL DEFAULT '' COMMENT '检索策略：DIRECT DECOMPOSE STEP_BACK HYDE',
  `agent_trace_json` longtext COMMENT 'LangGraph 步骤轨迹 JSON 数组（step/node/toolName/strategy/hitCount/elapsedMs/status）',
```

管理后台 `frontend/admin` 的「可观测性 -> RAG 评测」逐题诊断抽屉与线上 Trace 视图基于 `@ant-design/pro-components` 与 `antd` 原生 `Tag`、`Descriptions`、`Timeline` 白盒展示每轮对话的识别意图、检索策略与逐步工具耗时轨迹。

### 7.2 核心代码目录清单

```text
OmniDesk/
├── proto/omnidesk/ai/v1/ai_engine.proto       # StreamAgentReply / SearchKnowledge / TraceSnapshot 契约
├── backend-go/internal/
│   ├── faqengine/                             # Go L0 Bleve CJK BM25 + atomic.Pointer 无锁快照引擎
│   ├── eventbus/ai_handler.go                 # Redis 会话互斥锁、FAQ 分流、流式转发与单事务落库
│   ├── adapter/pygrpc/client.go               # AiEnginePort gRPC 客户端适配器
│   └── service/prompt/defaults.go             # 动态系统提示词默认模板与版本管理
├── ai-python/app/
│   ├── agent/
│   │   ├── intent.py                          # IntentClassifier 三级意图路由漏斗
│   │   ├── context_compactor.py               # 12,000 字符预算历史压缩、视觉摘要 LRU 与旧轨迹折叠
│   │   ├── graph.py                           # 原生 LangGraph 8 节点编排、6 工具调度与 StreamDeltaFlusher
│   │   └── prompts.py                         # PromptKey 解析与 PLANNING_ONLY_SUFFIX / MEDIA_HANDLING_SUFFIX
│   ├── rag/
│   │   ├── chunker.py                         # Markdown 结构感知父子块切分器
│   │   ├── pgvector_store.py                  # psycopg_pool 异步 PGVector 稠密+稀疏混合存储与融合计分
│   │   └── retriever.py                       # 4 类检索策略、FAQ 桥接 RRF 融合、BGE 精排与多产品覆盖保护
│   └── clients/
│       ├── llm.py                             # AsyncOpenAI DeepSeek thinking + 备用轮转 + 火山方舟视觉链
│       ├── bge_models.py                      # 本地 :18080 Embedding / Rerank / BERT Classify 异步客户端
│       └── go_tools.py                        # 回调 Go :50052 BusinessToolService 异步 gRPC 客户端
└── tools/rag-models/
    ├── server.py                              # FastAPI :18080 (BGE-M3 + BGE-Reranker-v2-m3 + /v1/classify)
    └── train_intent_bert.py                   # 意图二分类 BERT 微调训练脚本
```

---

## 8. 验证与回归命令

- **全栈自动化单测**：在仓库根目录执行 `make test`（自动运行 `backend-go` 的 `go test -race ./...` 竞态检测测试集与 `ai-python` 的 `uv run pytest` 全量测试集），覆盖会话互斥锁与抢占取消、三级意图路由、上下文预算压缩与脱敏、四类检索策略（含 HyDE 三条铁律校验）、LangGraph 多步工具回喂及显式 `finish_reason` 断流兜底。
- **双通道离线基准评测**：在管理后台一键导入 `docs/rag-retrieval-cases.jsonl` 默认评测集，发起 `DUAL_CHANNEL` 与 `RAG_ONLY` 模式评测批次，通过同裁判指纹对比验证 `faithfulness`、`context_recall`、`factual_correctness` 及端到端 P50/P95 延迟。
