# 客服 FAQ 与 RAG 问答技术说明

## 1. 从用户操作到回答的完整链路

OmniDesk 智能问答由 **`backend-go`（实时网关、事务落库与进程内无锁 FAQ 引擎）** 与 **`ai-python`（原生 LangGraph 编排、PGVector 混合检索与流式推理）** 协同完成，面向用户提供两条交互入口：

1. **点击 FAQ 卡片、快捷问题或输入联想词条**：客户端通过 WebSocket 发送 `faq.select` 提交 `faq_id`，`backend-go` 直接从内存快照读取标准问与固定答案，在单事务内保存提问与回复消息，不经过检索与大模型。
2. **自由输入问题（或附带图片/视频）**：客户端通过 WebSocket 发送 `message.send`，`backend-go` 落库用户消息与 `im_outbox`（`ai.reply.requested`）并即时唤醒消费协程：
   - 纯文本问题**优先查 Go 进程内 FAQ 引擎**（L1 过期 LRU -> `singleflight` -> L2 Redis 正负缓存 -> 精确匹配 -> Bleve CJK BM25 -> 可选 BGE-M3 语义补召回）。高置信命中时直接在 Go 单事务内写回标准答案；
   - 未达直出阈值（或包含图片/视频附件、多轮指代、工单诉求）时，`backend-go` 携带近期会话历史、七牛 Kodo 附件签名链接、生效系统提示词及最多 3 条 **FAQ 灰区桥接候选（`FaqBridgeCandidate`）**，通过 gRPC 服务端流式 RPC `StreamAgentReply`（`:50051`）调用 `ai-python`。

```mermaid
flowchart TD
    A["点击 FAQ 卡片 / 快捷条 / 联想词条"] --> B["WebSocket faq.select：提交 faq_id"]
    B --> C{"Go 内存快照中词条仍为 ENABLED?"}
    C -->|"否"| E["返回 B0001：问题已更新，请重新选择"]
    C -->|"是"| D["读取标准问与固定答案"]

    F["自由输入提问 (message.send)"] --> G["im.ChatService.SendMessage<br/>同事务落库用户消息 + ai.reply.requested"]
    G --> H["eventbus.Bus 即时唤醒 -> faq.Service.MatchQuestion<br/>(L1 LRU -> singleflight -> Redis L2 -> 精确 -> Bleve CJK BM25)"]
    H --> I{"FAQ 是否高置信命中?"}
    I -->|"是"| J["Go 单事务保存 FAQ 回复 + Outbox"]
    D --> J1["Go 单事务保存客户问题 + FAQ 回复 + Outbox"]

    I -->|"否 (提取 Top-3 灰区候选)"| K["创建 agent_task -> gRPC StreamAgentReply 调用 ai-python"]
    K --> L["LangGraph 三级意图路由 (规则 -> BERT -> LLM)<br/>+ 上下文预算折叠 & 多模态视觉摘要"]
    L --> M["ReAct 工具 / KnowledgeRetriever 多策略改写<br/>(DIRECT / DECOMPOSE / STEP_BACK / HYDE)"]
    M --> N["PGVector 并发召回子块<br/>1024维 Dense IVFFlat + Sparse 倒排精确内积"]
    N --> O["父块加权聚合 (0.65*Dense + 0.35*Sparse + 0.10*Top2)<br/>+ RRF 融合多分支与 FAQ 灰区候选 (Top-12)"]
    O --> P[":18080 BAAI/bge-reranker-v2-m3 二次精排 + 多产品保底 -> Top-5"]
    P --> Q{"是否召回有效证据 / 工具结果?"}
    Q -->|"无命中"| R["返回补充操作目标或当前页面信息引导"]
    Q -->|"模型超时或异常"| S["降级返回转接人工客服卡片 (FallbackHandoff)"]
    Q -->|"有"| T["DeepSeek 流式生成 (实时回推 reasoning + text 分片)"]
    T --> U["提取最多 2 篇实际引用文档，Go 事务幂等保存最终 AI 消息"]

    J & J1 & R & S & U --> V["WebSocket 推送 message.created + ai.message.finish"]
```

无论是 FAQ 点击直答、FAQ 检索直答还是 Python LangGraph 流式生成，用户消息、AI 最终答案、大会话连续 `seq` 与 `im_outbox` 投递事件均走同一套 MySQL 会话表（`im_conversation` / `im_session` / `im_message`），历史翻页与断线重连 `conversation.sync` 行为完全一致。

---

## 2. Go 进程内 FAQ 如何极速直答

FAQ 标准问、短答案、展开详情、产品分类、质量标记与启停状态持久化在 MySQL 的 `faq_item` 表，同义问持久化在 `faq_variant` 表。`backend-go/internal/faqengine` 在启动时读取全部 `status = 'ENABLED'` 词条，在内存中构建不可变快照 `Snapshot`（包含 `byID` 字典、`exactMap` 归一化精确映射、纯 Go `bleve/v2` CJK 二元分词内存 BM25 索引，以及可选的预计算 BGE-M3 语义向量），并通过 `atomic.Pointer[Snapshot]` 提供零锁并发读取。

1. **点击直答（`ChatService.SelectFAQ`）**：
   - 客户端仅提交 `faq_id` 与幂等号 `client_msg_id`，绝不由客户端提交答案文本。
   - 服务端校验当前会话处于 `AI_AGENT` 模式且词条有效；若词条已被停用或不存在，返回业务码 `B0001`（「问题已更新，请重新选择」），前端自动刷新推荐条。
2. **自由提问多级匹配（`faq.Service.MatchQuestion`）**：
   - **文本归一化**：`faqengine.Normalize` 统一全半角与大小写，剔除空白与标点，剥离「请问 / 你好 / 呢 / 吗」等寒暄语气词，并执行「飞书文档→云文档」「打卡→考勤」等确定性短语同义替换。
   - **二级缓存与防击穿**：优先查询进程内 `hashicorp/golang-lru/v2/expirable` L1 缓存（容量 2048，TTL 300s）；未命中时经 `singleflight.Group` 合并并发同问请求，查询 Redis L2 正缓存（`faq:hit:<ver>:<sha256>`）与负缓存（`faq:miss:<ver>:<sha256>`）。缓存键均携带快照版本号，索引更新后旧缓存自动隔离。
   - **唯一精确匹配**：归一化长度 `>= 6` 且在 `exactMap` 中唯一对应单条 FAQ 时，直接以 `confidence = 1.0` 命中。
   - **Bleve CJK BM25 四重门控**：对 `question^3.0`、`variants^2.0`、`keywords^1.5` 执行多字段检索取 Top-10，要求 Top-1 同时满足：`Score >= 3.5`、`Top1/Top2 >= 1.10`、CJK 词元覆盖率 `Coverage >= 0.45`、字符二元组 Dice 相似度 `CharSim >= 0.30` 四项条件才直出。
   - **可选语义补召回**：当本地 `:18080` `BAAI/bge-m3` 服务在线时，若语义余弦相似度 `>= 0.86`（且领先第二名 `>= 0.04`）或与 BM25 Top-1 双路印证（`BM25 >= 2.5` 且 `Semantic >= 0.78`），亦可直出。
3. **热更新、热点推荐与遥测**：
   - 后台新建、编辑、启停、审批或导入 CSV 时，在同一事务内将 `faq_index_state.version + 1`。各 Go 实例每 10 秒轮询版本并在后台构建新快照后原子替换，旧快照延迟 15 秒安全关闭；后台也支持 `POST /api/admin/faq/index/rebuild` 立即重建。
   - 点击与直答曝光通过独立协程异步更新 Redis ZSet（`faq:hot:click` / `faq:hot:expose`），用于首屏推荐词条混排。
   - 查询明细通过有界异步通道批量写入 `faq_query_log`；详细答案经 `faqengine.MeaningfulDetail` 去重后净增不少于 20 字时才随消息下发 `detail` 字段。

---

## 3. Markdown 文档如何构建为 PGVector 混合索引

### 3.1 本地缓存与七牛 Kodo 增量同步（`kodo_sync.py`）

`ai-python/app/rag/kodo_sync.py` 中的 `KodoSyncManager` 负责管理 `data/knowledge-cache`（默认对象前缀 `knowledge/feishu/v1/`，筛选 `*/zh-CN/*.md` 中文知识文档）。当启用七牛云 Kodo 配置时，`sync_from_kodo` 会先对比远端对象的字节大小与七牛 ETag，仅增量下载新增或发生变更的 Markdown 文件，通过临时文件原子替换落盘。

`parse_markdown_document`（`chunker.py`）解析并校验文件头部的 YAML Frontmatter：仅允许 `language == "zh-CN"` 且 `ingest_status == "ready"` 的文档入库（自动跳过 `needs_review` 文档），并计算正文 UTF-8 的 `content_sha256` 摘要用于增量跳过与防篡改校验。

### 3.2 结构感知型两级父子切片（`chunker.py`）

`split_parent_child`（切片协议版本 `markdown-parent-child-v4`）按 Markdown 语法树结构切分两级片段：

- **父块（`{doc_id}#p{i}`）**：目标 `1,000` 字符、上限 `1,400` 字符，头部携带 `# 文档标题 / 章节路径`。代码块尽量完整保留，超长跨片自动补齐代码围栏；表格跨片自动重复表头（含双层子表头），超宽单行按列名结构化展开；同章节相邻短段落自动紧凑合并。父块作为二次精排与大模型生成的完整语义单元。
- **子块（`{doc_id}#p{i}#c{j}`）**：在父块内部按目标 `300` 字符、上限 `400` 字符、重叠 `50` 字符滑动细分（`<= 400` 字的短父块直接生成单个子块不强拆），优先在句末标点断句并保留章节标题前缀。子块作为稠密+稀疏双路向量召回的高精度索引单元。

### 3.3 BGE-M3 双模态编码与 PGVector 入库（`pgvector_store.py`）

`ai-python` 通过 `BgeModelsClient` 调用独立推理进程 `tools/rag-models`（`:18080/v1/embeddings`，托管 `BAAI/bge-m3`），按文本长度排序分桶批量编码所有子块，一次获取 **L2 归一化的 1024 维 Dense 向量** 与 **过滤剪枝后的 Sparse 词权（`weight >= 0.05`，Top-256）**。

`PgVectorStore` 通过 `psycopg_pool.AsyncConnectionPool` 写入独立的 PostgreSQL 16 + `pgvector` 数据库（与业务 MySQL 物理隔离）：
- `rag_parent_chunk`：保存父块完整正文、标题路径、产品名、`source_url` 与 `content_sha256`。
- `rag_child_chunk`：外键级联关联父块，保存子块文本与 `dense_vec vector(1024)`；全量或增量变更完成后按 `lists = clamp(floor(sqrt(child_count)), 10, 256)` 动态构建 `idx_rag_child_dense_ivfflat USING ivfflat (dense_vec vector_cosine_ops)` 并执行 `ANALYZE`。
- `rag_child_sparse_posting`：外键级联关联子块，保存 `(token_id, child_id, product, language, weight)`，依托覆盖索引 `idx_rag_sparse_inverted` 执行精确稀疏内积。
- `rag_index_meta`：记录当前活跃索引签名（包含模型、维度、稀疏剪枝与父子切片参数）与文档/切片统计。

### 3.4 后台在线编辑与增量/单篇同步

管理员在后台「RAG 知识库管理」页读取与编辑文档时，请求经 `backend-go`（`internal/handler/knowledge/handler.go`）通过 `AiEnginePort` gRPC 转发至 `ai-python`：
- 保存文档（`PUT /api/admin/rag/document`）自动更新 YAML 头部的 `content_sha256` 并原子替换本地文件（配置了 Kodo 时同步上传云端）。
- 单篇同步（`POST /api/admin/rag/document/refresh`）仅对该文档重切片、重算向量，并在单个 PostgreSQL 事务内按 `doc_id` 级联替换旧父子块与稀疏倒排项，秒级生效。
- 全量同步（`POST /api/admin/rag/refresh`）在索引签名一致时自动对比 `content_sha256` 跳过未修改文档，仅重算变更部分。

---

## 4. LangGraph 编排、混合召回与二次精排

### 4.1 上下文预算折叠与三级意图路由

`ai-python/app/agent/graph.py` 基于原生 `langgraph` `StateGraph` 编排每一轮智能回复：

1. **上下文预算压缩与多模态预处理（`context_compactor.py`）**：仅保留当前助手小会话内的客户与 AI 对话，在 `12,000` 字符预算内按完整轮次裁剪历史；若包含图片或视频附件，调用多模态视觉模型提取结构化画面摘要（如报错弹窗文案、发票字段），并在工具集中开放 `inspect_attachment` 供主 Agent 按需定向复核原图局部细节。
2. **三级低延迟意图路由（`intent.py`）**：依次经过「确定性正则规则快路径 -> 本地 `:18080/v1/classify` 微调意图 BERT（0.6s 超时）-> 轻量非思考模式 LLM 兜底」，将请求精准分流至闲聊寒暄直答（`DIRECT_REPLY`）、明确转人工卡片（`HANDOFF`）或领域知识与业务工单 ReAct 循环（`REACT_AGENT`）。
3. **查询改写与四类检索策略（`retriever.py`）**：针对多轮指代追问（如上文聊完 CLI 后追问一句「那本地怎么配」），`QUERY_REWRITE` 将其补全为独立无代词查询（输出 `query` 及可选 `alternative`）；ReAct 规划节点还可按问题形态指定 `DIRECT`、`DECOMPOSE`（多子问题拆解）、`STEP_BACK`（上位概念回溯）或 `HYDE`（假设性文档召回）。

### 4.2 双路混合召回与父块聚合

每条检索查询在 `KnowledgeRetriever._recall_single_query` 中并发执行双路 PGVector 检索（产品过滤条件严格从用户当前提问原文推断，多产品或未指明产品时检索全库中文资料）：

- **Dense 余弦召回**：`SET LOCAL ivfflat.probes = 10`，按 `1.0 - (dense_vec <=> query::vector)` 取 Top-30，过滤相似度 `< 0.38` 的候选。
- **Sparse 倒排内积召回**：取查询权重最高的前 64 个词项，在 `rag_child_sparse_posting` 上累加精确内积 `SUM(p.weight * q.q_weight)` 取 Top-30（异常时自动无感降级为纯 Dense）。
- **父子分数融合**：子块按 `0.65 * normDense + 0.35 * normSparse`（稀疏分母带 `0.50` 下限保护）融合后，按 `parent_id` 聚合计算 `top1_child + 0.10 * top2_child`，批量回查 `rag_parent_chunk` 完整父块正文并去重保留最多 20 条。

### 4.3 跨分支 RRF 融合、FAQ 桥接与 BGE 精排

多个查询分支返回的父块列表与 `backend-go` 传入的 FAQ 灰区候选统一通过 **倒数排名融合 RRF（$\sum \frac{1}{1 + \text{rank}}$）** 合并去重，截取前 `12` 条候选送往 `:18080/v1/rerank`（`BAAI/bge-reranker-v2-m3`），**严格以用户原始提问作为精排 Query**。

- 若用户同时询问多个产品，`cover_multiple_products` 会先为每个有候选依据的目标产品保底保留最高分证据，再按精排得分补足剩余名额，最终选出最多 **5 条**高质量片段供生成使用。
- 若 `:18080` 重排服务超时（默认 `5s`）或离线，自动保留混合融合排序（`rerank_status = "FALLBACK"`），不中断问答。

---

## 5. 流式生成、副作用治理与来源归因

1. **流式思考与正文推送（`StreamDeltaFlusher`）**：
   - 生成节点按序拼装当前生效的 `RAG_REPLY` 系统提示词、编号参考资料（`[资料1]..[资料K]`）与对话历史，调用 DeepSeek 流式接口。
   - 首片到达立即推送，后续按 **每 200 毫秒或累计新增 40 字符** 的节流条件合并回传 gRPC `StreamDelta`（同时携带深度思考 `cumulative_reasoning` 与剥离了内部引用标签的 `cumulative_text`），由 `backend-go` 实时向客户 WebSocket 推送 `ai.message.delta`。
2. **证据约束、工单副作用 WAL 与无命中引导**：
   - 正常检索无任何可用片段时，不强行编造步骤，直接返回「请补充具体的操作目标、产品模块或当前页面信息。」（`ai_reply_status = "NO_EVIDENCE"`）。
   - 涉及建单（`create_work_order`，覆盖 `bug.general` 与 7 类发票场景）、撤单（`cancel_work_order`）、查单（`query_work_orders`）或转人工（`transfer_to_human`）时，Python Agent 携带确定性幂等 `operation_id` 回调 Go 内部 `:50052` `BusinessToolService`，所有写操作均记入 MySQL `agent_operation` WAL；若本轮大模型随后超时或被客户取消导致结果未对用户可见（`agent_task.user_visible = 0`），Go 后台治理定时任务会自动补偿回滚孤儿工单。
   - 模型调用超时或异常时，自动降级返回带「转接人工客服」交互卡片的 `FallbackHandoff` 消息。
3. **轮次抢占与级联取消**：
   - 每次推送分片与最终落库前，`backend-go` 均校验 `im_session.current_generation_id`。客户发送新消息或点击转人工后，旧轮次的 gRPC `Context` 立即取消，沿 HTTP/2 流级联终止 Python 侧推理协程，且数据库 `uk_im_message_generation` 唯一键杜绝重复落库。
4. **精确来源归因与白盒审计**：
   - 模型在正文中用 `[资料N]` 标注实际采纳的证据编号，`extract_used_sources`（`graph.py`）在剥离内部标签前解析编号并按引用频次选出**最多 2 篇主要来源文档**（同文档多父块自动合并），写入最终消息的 `sources`（`[{title, url}]`）与 `used_source_ids`。客户端和坐席台正文保持干净的原生 Markdown 渲染，不渲染冗余的参考文档堆叠块。
   - 每一轮问答（含 `FAQ_DIRECT`、`RAG_DOC`、`RAG_FAQ_BRIDGE`、`AGENT_DIRECT`）结束后，`backend-go` 自动将改写查询、召回快照 JSON、精排耗时、提示词版本号与最终回答异步记录到 `eval_trace` 表，供后台 RAGAS 0.4.4 评测大盘抽样打分与白盒审计。

---

## 6. 接口与消息协议契约

### 6.1 HTTP 通用约定与客户端问答接口

所有 HTTP 接口统一返回 `{ "code": "0000", "msg": "成功", "data": ... }`。未登录或短令牌失效返回 **HTTP 401 + `B0002`**，无会话权限返回 **HTTP 403 + `B0004`**，参数或业务状态校验不通过返回 **HTTP 200 + `B0001`**，未归类系统错误返回 `B0003`。客户端接口均要求 `Authorization: Bearer <customerAccessToken>`：

| 方法与路径 | 请求参数 | 响应 `data` 字段说明 |
| --- | --- | --- |
| `GET /api/client/im/conversation` | 无 | 当前客户大会话视图对象；新建 `AI_AGENT` 小会话时自动写入欢迎语与 FAQ 引导卡片 |
| `GET /api/client/im/conversations/{id}/messages` | 路径 `id`；查询 `before_seq` 可选，`limit` 默认 `30`（上限 `100`） | 消息对象数组，页内按 `seq` 从小到大排序 |
| `GET /api/client/im/conversations/{id}/faq-suggestions` | 路径 `id`；查询 `limit=8`、`offset=0`，`product`、`keyword` 可选 | 推荐词条数组：`[{faqId, question, product}]`（融合 Redis 点击热榜） |
| `GET /api/client/im/conversations/{id}/faq-search` | 路径 `id`；查询 `q` 必填，`limit=6` | 输入联想词条数组（多词大小写不敏感安全子串匹配标准问、同义问、关键词与产品） |
| `POST /api/client/im/ws-ticket` | 无请求体 | `{ticket, expires_at, ws_path}`，其中 `ws_path` 固定为 `"/ws/im"` |
| `POST /api/client/im/messages/{id}/faq-feedback` | 路径 `id` 为 FAQ 回复消息 ID；JSON：`{"helpful": true/false}` | `null`；同一客户对同一条 FAQ 回复重复提交自动幂等更新 |
| `POST /api/client/im/conversations/{id}/messages/{messageId}/feedback` | 路径 `id`、`messageId`；JSON：`{"value": "UP" \| "DOWN"}` | 实际保存的 `"UP"` 或 `"DOWN"`，并同步关联至 `eval_trace` 线上监控 |
| `POST /api/client/im/conversations/{id}/transfer` | 路径 `id`；无请求体 | 更新后的会话对象（切入 `QUEUEING` 人工排队状态） |

消息历史接口与 WebSocket `message.created` 事件共用一致的消息载荷字段：

| 字段 | 含义 |
| --- | --- |
| `message_id`、`conversation_id`、`session_id`、`seq` | 消息业务 ID、所属大会话/小会话 ID 及大会话内连续递增序号 |
| `sender_type`、`sender_id`、`message_type` | 发送方（`CUSTOMER`/`STAFF`/`AI`/`SYSTEM`）与消息类型（`TEXT`/`CARD`/`WELCOME`/`IMAGE`/`VIDEO`/`SYSTEM`） |
| `client_msg_id`、`source_generation_id` | 客户端发送幂等号、AI 最终回复对应的生成轮次 ID |
| `content`、`detail`、`faq_id` | 消息主文本、FAQ 可展开补充说明（净增 ≥20 字时返回）及命中的 FAQ 编号 |
| `sources` | `[{title, url}]` 数组；RAG 回复仅包含实际引用的最多 2 篇主要文档 |
| `card` | 结构化交互卡片（`faq_list` 常见问题列表、`human_handoff` 转人工卡片、`work_order` 工单进度卡片） |
| `feedback`、`server_time` | 用户已提交的点赞/点踩状态（`"UP"`/`"DOWN"`）与服务端毫秒时间戳 |
| `url`、`attachments` | 单媒体 7 天私有签名链接与附件元数据列表 `[{id, name, mime, size}]` |

### 6.2 WebSocket 提问与流式事件协议

客户端换取一次性票据后连接 `:8092` 的 `GET /ws/im?ticket=<ticket>`。常用上行命令如下：

| 命令 `type` | `payload` 字段 | 服务端行为 |
| --- | --- | --- |
| `message.send` | `client_msg_id`、`content`、可选 `attachment_ids` | 事务落库后回执 `message.accepted`；随后触发 Go FAQ 直答或 Python RAG 流式回复 |
| `faq.select` | `client_msg_id`、`faq_id` | 按 `faq_id` 取标准问与固定答案同事务落库，推送两条 `message.created` 与 `ai.message.finish` |
| `conversation.sync` | `last_received_seq` | 开启 `SyncBuffer`，分页补推缺失的 `message.created`，最后返回 `conversation.sync.complete` |

自由输入提问命令示例：

```json
{
  "type": "message.send",
  "request_id": "request-1",
  "conversation_id": "<conversation_id>",
  "payload": {
    "client_msg_id": "client-message-1",
    "content": "飞书多维表格如何创建数据表"
  }
}
```

服务端下行 AI 流式与完成事件：

| 事件 `type` | `payload` 核心字段 | 客户端处理方式 |
| --- | --- | --- |
| `ai.message.delta` | `generation_id`、`chunk_seq`、`text`、可选 `reasoning` | 按 `generation_id` 渲染流式临时气泡；`text` 与 `reasoning` 均为当前轮次累计全文，直接覆盖临时显示 |
| `message.created` | 6.1 节完整消息字段 | 落盘正式消息，按 `message_id` / `source_generation_id` 合并替换流式占位，按连续 `seq` 推进游标 |
| `ai.message.finish` | `generation_id`、`message_id`、`seq` | 标记该生成轮次收尾；若 `seq > 本地 lastSeq` 则触发一次增量 `sync` 补齐正式消息后再清理占位 |
| `error` | `code`、`msg` | 展示对应 `request_id` 的命令错误提示 |

流式增量事件示例：

```json
{
  "type": "ai.message.delta",
  "event_id": "<event_id>",
  "conversation_id": "<conversation_id>",
  "payload": {
    "generation_id": "<generation_id>",
    "chunk_seq": 2,
    "reasoning": "用户询问多维表格新建数据表入口，需区分桌面端与移动端步骤……",
    "text": "桌面端进入多维表格后，点击左侧导航栏或顶部标签栏的「新建数据表」。"
  }
}
```

### 6.3 RAG 知识库管理接口（`internal/handler/knowledge/handler.go`）

以下接口挂载在 `backend-go`（`:8091`），要求管理端登录且 `access == "admin"`：

| 方法与路径 | 请求参数 | 响应 `data` 字段 |
| --- | --- | --- |
| `GET /api/admin/rag/documents` | 查询 `marker`、`keyword` 可选，`limit=100` | `{items: [{key, size, etag}], nextMarker}` |
| `GET /api/admin/rag/document` | 查询 `key` 必填 | `{key, etag, size, title, product, docId, sourceUrl, ingestStatus, metadata, content, editable, readOnlyReason}` |
| `PUT /api/admin/rag/document` | JSON：`key`、`content` 必填，`etag`、`title`、`product` 可选（≤ 2 MiB） | 保存后的文档详情对象及最新 `etag` |
| `GET /api/admin/rag/refresh` | 无 | 当前/最近一次同步任务状态 `{available, phase, message, startedAt, finishedAt, documents, chunks, documentKey}` |
| `POST /api/admin/rag/refresh` | 无请求体 | 触发异步全量/增量知识库同步并返回任务状态 |
| `POST /api/admin/rag/document/refresh` | JSON：`{"key": "..."}` 必填 | 触发异步单篇文档重切分与 PGVector 增量更新并返回任务状态 |

### 6.4 FAQ 管理后台接口（`internal/handler/faq/handler.go`）

共 12 条管理端接口，均挂载 `middleware.AdminAuth`：

| 方法与路径 | 请求参数 | 响应 `data` 字段 |
| --- | --- | --- |
| `GET /api/admin/faq/items` | 查询 `product`、`status`、`needReview`、`qualityFlag`、`keyword`、`sourceUpdatedStart/End`、`page=1`、`size=20` | `{total, page, size, items}` |
| `GET /api/admin/faq/products` | 无 | 已收录产品分类名称数组 |
| `GET /api/admin/faq/items/{faqId}` | 路径 `faqId` | 单条 FAQ 完整详情（含 `variants` 同义问列表） |
| `POST /api/admin/faq/items` | JSON：FAQ 保存请求体（`question`、`answerShort` 必填） | 新建后的 FAQ 条目对象（自动递增索引版本） |
| `PUT /api/admin/faq/items/{faqId}` | 路径 `faqId` + JSON 保存请求体 | 更新后的 FAQ 条目对象（整组替换 `variants` 并递增索引版本） |
| `POST /api/admin/faq/items/{faqId}/status` | 路径 `faqId`；JSON：`{"status": "ENABLED" \| "DISABLED"}` | 更新状态后的 FAQ 条目对象 |
| `POST /api/admin/faq/items/batch-review` | JSON：`{"faqIds": [...], "status": "ENABLED" \| "DISABLED"}` | 批量完成复核并变更状态的条目数 |
| `POST /api/admin/faq/import/preview` | `multipart/form-data` 文件字段 `file`（CSV，上限 16 MiB） | `{total, valid, invalid, imported, errors, samples}`（仅校验不落库） |
| `POST /api/admin/faq/import` | `multipart/form-data` 文件字段 `file` | 执行幂等导入并递增索引版本，返回导入统计 |
| `POST /api/admin/faq/index/rebuild` | 无请求体 | 立即强制重建内存 Bleve 快照，返回 `{version, docCount}` |
| `GET /api/admin/faq/query-logs` | 查询 `customerId`、`matchType`、`rawQuestion`、`faqKeyword`、`startTime/endTime`、`page`、`size` | 分页查询遥测记录 |
| `GET /api/admin/faq/feedback` | 查询 `product`、`helpful`、`customerId`、`faqKeyword`、`startTime/endTime`、`page`、`size` | 分页客户评价记录 |

### 6.5 系统提示词多版本管理接口（`internal/handler/prompt/handler.go`）

要求管理端登录且 `access == "admin"`。支持对 `QUERY_REWRITE`、`HYDE_GENERATE`、`RAG_REPLY`、`AGENT_PLANNER` 等模型入口提示词进行不可变版本管理、一键切换与恢复出厂默认，激活后下一轮 gRPC 请求即时携带最新提示词与 `prompt_revisions` 版本号：

| 方法与路径 | 请求参数 | 响应 `data` 字段 |
| --- | --- | --- |
| `GET /api/admin/system/prompts` | 查询 `type` 可选 | 提示词版本列表 `[{id, type, label, name, content, enabled, revision, createdBy, createdAt}]` |
| `GET /api/admin/system/prompts/defaults` | 无 | 各入口默认提示词与当前生效内容对比列表 |
| `POST /api/admin/system/prompts` | JSON：`type`、`name`（≤128 字）、`content`（≤16000 字） | 新建的未启用提示词版本（`enabled=false`） |
| `POST /api/admin/system/prompts/{id}/activate` | 路径 `id` | 单事务停用同类型旧版本并启用该版本（`enabled=true`） |
| `POST /api/admin/system/prompts/{id}/disable` | 路径 `id` | 停用指定版本，回退使用系统内置默认提示词 |
| `POST /api/admin/system/prompts/{type}/reset-default` | 路径 `type` | 将指定入口重置为系统内置默认提示词 |
| `DELETE /api/admin/system/prompts/{id}` | 路径 `id` | 删除未启用的历史提示词版本 |

---

## 7. 配置与代码实现索引

系统运行配置由根目录 `.env`、`backend-go/configs/config.yaml`（Go 服务配置）与 `ai-python/app/config.py`（Python AI 引擎配置）共同管理：

- **跨语言通信契约**：[ai_engine.proto](../proto/omnidesk/ai/v1/ai_engine.proto)、[business_tool.proto](../proto/omnidesk/tool/v1/business_tool.proto)
- **Go 会话发送、点击直答与事件总线分流**：[chat.go](../backend-go/internal/service/im/chat.go)、[bus.go](../backend-go/internal/eventbus/bus.go)、[ai_handler.go](../backend-go/internal/eventbus/ai_handler.go)、[events.go](../backend-go/internal/ws/events.go)
- **Go 进程内无锁 FAQ 检索引擎**：[engine.go](../backend-go/internal/faqengine/engine.go)、[snapshot.go](../backend-go/internal/faqengine/snapshot.go)、[normalizer.go](../backend-go/internal/faqengine/normalizer.go)、[service.go](../backend-go/internal/service/faq/service.go)
- **Go -> Python gRPC 适配器与知识管理代理**：[ports.go](../backend-go/internal/port/ports.go)、[client.go](../backend-go/internal/adapter/pygrpc/client.go)、[service.go](../backend-go/internal/service/knowledge/service.go)
- **Python 知识同步、父子切片与 PGVector 混合检索**：[kodo_sync.py](../ai-python/app/rag/kodo_sync.py)、[chunker.py](../ai-python/app/rag/chunker.py)、[pgvector_store.py](../ai-python/app/rag/pgvector_store.py)、[retriever.py](../ai-python/app/rag/retriever.py)、[bge_models.py](../ai-python/app/clients/bge_models.py)
- **Python LangGraph 状态图与流式 gRPC 服务端**：[graph.py](../ai-python/app/agent/graph.py)、[intent.py](../ai-python/app/agent/intent.py)、[context_compactor.py](../ai-python/app/agent/context_compactor.py)、[grpc_servicer.py](../ai-python/app/grpc_servicer.py)
- **本地 PyTorch / MPS / CUDA 模型推理服务**：[server.py](../tools/rag-models/server.py)
