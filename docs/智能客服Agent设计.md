# 智能客服 Agent 设计

本文档描述 OmniDesk 仓库中**已完整落地**的客户侧智能客服 Agent 主链路。客户在智能助手会话中发送文本、图片或视频后，系统依托 **`Go（核心网关与业务状态机） + Python（原生 LangGraph 编排与混合检索）`** 双栈协同架构完成流式深度思考（`reasoning`）、知识检索、多模态识图、工单工具调用与增量正文（`text`）推送。会话模型、连续消息序号 `seq` 与 Transactional Outbox 的基础机制详见 [客服IM实现说明](客服IM实现说明.md)。

---

## 1. 核心职责与双栈分工

客户侧仅维护一场大会话（`im_conversation`），内部按接待周期切分小会话（`im_session`）。当活跃小会话种类为 `AGENT`、模式为 `AI_AGENT`，且客户发送文本（`TEXT`）、图片（`IMAGE`）或视频（`VIDEO`）消息时，发送事务会生成新的 `current_generation_id` 并同事务写入 `im_outbox`（事件类型 `ai.reply.requested`）。

整条智能回复链路由 Go 与 Python 通过内部 gRPC 契约（`proto/omnidesk/`）协同完成：

1. **Go 核心网关与事件总线（`backend-go/`）**：
   - 负责客户端 HTTP/WebSocket 接入、消息持久化与连续 `seq` 分配、`im_outbox` 投递与 Kafka（`omnidesk.ai.reply`，支持本地协程无缝降级）消费。
   - 在消费 `ai.reply.requested` 时通过 `pkg/redislock` 获取带 Watchdog 自动续期与 `Lost()` 通道监听的大会话级互斥锁 `im:agent:lock:{conversationId}`，自动合并客户在同会话末尾连续发出的多条补充文本与媒体附件，优先咨询进程内无锁 `SmartCN + Bleve` FAQ 引擎（高置信命中时 0 次大模型调用直接落库回复）；若流式生成期间客户继续连发新消息触发 `GenerationID` 抢占，立即取消旧流并在持锁状态下零延迟原地接力（Relay）最新轮次。
   - 未直中 FAQ 时创建 `RUNNING` 状态的 `agent_task`，组装最近历史消息、七牛云 Kodo 私有附件临时签名 URL、FAQ 灰区桥接候选与当前生效提示词，通过 `port.AiEnginePort.StreamAgentReply` 发起服务端流式 gRPC 调用。
   - 边接收 `StreamDelta` 边向客户在线 WebSocket 连接实时推送 `ai.message.delta`（不进 Outbox，不占 `seq`）；收到终态 `FinalReplyResult` 或 `FallbackHandoff` 后，在单个 GORM 数据库事务内完成会话存活校验、`im_message` 落库、`message.created` 与 `ai.message.finish` Outbox 写入、`agent_task` 终态及 `user_visible = 1` 更新。
2. **Python AI 编排引擎（`ai-python/`）**：
   - 暴露异步 `AiEngineService` gRPC 服务（`:50051`），无状态承载 `AgentOrchestrator`（基于原生 `langgraph.graph.StateGraph`）。
   - 执行会话历史预算压缩、火山方舟（Volcengine Ark）多模态附件视觉摘要提取、三级意图路由（规则 -> 本地 BERT -> 轻量 LLM）及多轮工单草稿期纯媒体粘性路由（`WO_MEDIA_STICKY`）、PGVector 父子块稠密+稀疏混合检索及 ReAct 工具循环。
   - 涉及建单、撤单、查单与转人工等业务操作时，严禁直连 MySQL，统一携带确定性幂等单号 `operation_id` 回调 Go 内部 `BusinessToolService` gRPC 服务（`:50052`）。

> **说明**：思考过程（`reasoning`）仅通过 WebSocket `ai.message.delta` 实时推送给在线页面展示，**不写入 `im_message` 表**；断线重连按 `seq` 补拉时仅同步最终确认的 AI 回复消息。排队中（`QUEUEING`）、人工接待中（`HUMAN_AGENT`）或坐席发出的消息不会触发 AI 模型。

---

## 2. 一轮对话端到端时序

```mermaid
sequenceDiagram
    participant UI as 客户会话端 (:5173)
    participant WS as Go WS/HTTP (:8091/:8092)
    participant IM as im.Service (chat.go)
    participant OB as MySQL im_outbox / Kafka
    participant BUS as eventbus.Bus (ai_handler.go)
    participant FAQ as faqengine (Bleve 快照)
    participant PY as ai-python (:50051 LangGraph)
    participant LLM as DeepSeek / 火山方舟 Ark

    UI->>WS: 发送客户消息 (TEXT / IMAGE / VIDEO)
    WS->>IM: SendCustomerMessage (GORM 事务)
    IM->>IM: 落库客户 im_message(seq)，切换 current_generation_id
    IM->>OB: 同事务写入 message.created + ai.reply.requested
    IM-->>UI: message.accepted (携带 generation_id)
    UI->>UI: 插入状态为 updating 的临时助手气泡 (delta_{generationId})

    OB->>BUS: 投递 ai.reply.requested (租约 120s)
    BUS->>BUS: Redis SETNX 抢锁 im:agent:lock:{convId} + 校验轮次存活
    BUS->>FAQ: 纯文本优先执行 FAQPort.MatchQuestion
    alt FAQ 高置信直中 (DirectHit)
        FAQ-->>BUS: 返回标准答案与来源链接
        BUS->>OB: 单事务落库 AI im_message + message.created + ai.message.finish
    else 未直中 FAQ (或含图片/视频/多轮追问)
        BUS->>BUS: 创建 agent_task(RUNNING)，组装历史、Kodo 签名 URL 与 FAQ 桥接候选
        BUS->>PY: gRPC StreamAgentReply(AgentReplyRequest)
        PY->>LLM: 视觉摘要(按需) + 意图路由 + ReAct 工具规划 + 流式生成(开启 thinking)
        loop 每 200ms 或新增 40 字符节流刷新
            LLM-->>PY: reasoning_content 与 content 增量分片
            PY-->>BUS: AgentReplyEvent(StreamDelta)
            BUS-->>UI: RealtimePort 推送 ai.message.delta (累计思考 + 累计正文)
        end
        PY-->>BUS: AgentReplyEvent(FinalReplyResult / FallbackHandoff)
        BUS->>OB: 单事务落库 AI im_message + message.created + ai.message.finish + 更新 agent_task
    end
    OB-->>UI: 推送正式 message.created 与 ai.message.finish，替换临时气泡
```

---

## 3. 代码模块与目录落位

| 模块 / 文件路径 | 职责说明 |
| :--- | :--- |
| `proto/omnidesk/ai/v1/ai_engine.proto` | 定义 `AiEngineService.StreamAgentReply` 服务端流式协议（`AgentReplyRequest` -> `StreamDelta` / `FinalReplyResult` / `FallbackHandoff`）。 |
| `proto/omnidesk/tool/v1/business_tool.proto` | 定义 `BusinessToolService` 内部工具回调协议（`CreateWorkOrder`、`CancelWorkOrder`、`QueryWorkOrders`、`RequestHumanHandoff`）。 |
| `backend-go/internal/service/im/chat.go` | 判断是否触发 AI 回复轮次，分配 `seq` 与 `current_generation_id`，同事务写入 `im_message` 与 `im_outbox`。 |
| `backend-go/internal/eventbus/ai_handler.go` | 消费 `ai.reply.requested`、管理会话级 Redis 锁、执行 L0 FAQ 分流、驱动 `StreamAgentReply` 流式转发与最终事务落库。 |
| `backend-go/internal/adapter/pygrpc/client.go` | 实现 `internal/port.AiEnginePort` 接口，封装对 Python `:50051` 的 gRPC 长连接、流接收循环与 `context.Context` 传播。 |
| `backend-go/internal/grpcserver/tool_server.go` | 实现 `:50052` `BusinessToolService`，结合 `agentgov.Service` WAL 幂等执行工单状态机与会话转人工。 |
| `backend-go/internal/ws/events.go` | 封装 `ai.reply.requested`、`ai.message.delta`、`ai.message.finish`、`message.created` 等 WebSocket 帧结构。 |
| `ai-python/app/grpc_servicer.py` | Python `grpc.aio` 异步服务端入口，将 gRPC 流生命周期与 `AgentOrchestrator.run_stream` 绑定。 |
| `ai-python/app/clients/llm.py` | 基于 `AsyncOpenAI` 封装 DeepSeek 主模型（支持 `thinking` 思考流）+ 备用 Key 失败冷却轮转 + 火山方舟视觉模型降级链。 |
| `ai-python/app/agent/graph.py` | 原生 `langgraph.graph.StateGraph` 状态图（8 节点编排、6 个 ReAct 工具、`StreamDeltaFlusher` 节流器与异常安全兜底）。 |
| `frontend/api/src/hooks/useHybridChat.ts` | 维护 `delta_{generationId}` 临时气泡生命周期，用流式帧覆盖展示并在正式消息到达时无缝替换。 |
| `frontend/api/src/components/MessageContent.tsx` | 使用 `@chatui/core` 原生 `Think` 组件渲染深度思考、使用 `TypingBubble` 渲染流式正文、使用 `Card` 渲染转人工与工单卡片。 |

---

## 4. 触发条件与请求幂等

Go 侧 `im.Service` 在处理消息发送时，仅当同时满足以下条件才开启一轮 AI 回复：

1. 发送方为客户（`SenderType == "CUSTOMER"`）。
2. 当前活跃小会话为智能助手会话（`SessionKind == "AGENT"` 且 `Mode == "AI_AGENT"` 且未过期）。
3. 消息类型为 `TEXT`、`IMAGE` 或 `VIDEO`（全图片记为 `IMAGE`，全视频记为 `VIDEO`；同一条消息禁止混传图片与视频，客户页会自动拆分为独立消息发送）。

满足条件时，服务端通过 `ids.NewID()` 生成 32 位十六进制 `generation_id` 写入 `im_session.current_generation_id`，并在同一数据库事务中插入 `im_outbox`（`event_type = "ai.reply.requested"`，载荷包含 `conversation_id`、`user_message_id` 与 `generation_id`）。

- **客户端重发幂等**：`im_message.client_msg_id` 在 Go GORM 模型中定义为可空指针 `*string`（缺省写入 `NULL`）。若客户端携带相同 `client_msg_id` 重复提交，服务端直接幂等返回既有消息，**不会更换 `current_generation_id`，也不会重复插入 `ai.reply.requested`**。
- **消费侧重投幂等**：`ai_handler.go` 在抢锁前后均会检查 `im_message.source_generation_id`（唯一索引，GORM `*string`），若该 `generation_id` 已有落库回复则直接幂等结束。

---

## 5. 模型接入与关键配置

配置分层维护在 Go 侧 `backend-go/configs/config.yaml` 与根目录 `.env`（由 Python `ai-python/app/config.py` 加载）。所有 API Key 仅通过环境变量注入，绝不硬编码入库或写入日志。

### 5.1 Go 网关侧配置（`backend-go/configs/config.yaml`）

| 配置项 | 默认值 | 作用说明 |
| :--- | :--- | :--- |
| `ai_engine.grpc_addr` | `127.0.0.1:50051` | Python `AiEngineService` gRPC 目标地址 |
| `ai_engine.rag_models_url` | `http://127.0.0.1:18080` | 本地 `rag-models` 向量推理服务地址（供 Go FAQ 语义补召回使用） |
| `server.grpc_tool_port` | `50052` | Go 内部 `BusinessToolService` gRPC 监听端口 |
| `im.local_reply_enabled` | `true` | 是否由内置事件总线消费 `ai.reply.requested` 驱动 AI 回复 |
| `im.outbox_lease_seconds` | `30` | 普通实时 Outbox 事件领取租约（秒） |
| `im.reply_lease_seconds` | `120` | `ai.reply.requested` 专属长租约（秒），防止多步推理尚未结束被重复领取 |
| `im.reply_timeout_seconds` | `60` | 单轮 `StreamAgentReply` 总超时预算（秒） |
| `im.history_limit` | `20` | 单次从 MySQL 拉取最近会话消息的最大条数 |
| `im.message_max_length` | `4000` | AI 回复正文最大字符长度上限 |

### 5.2 Python AI 引擎侧配置（`.env` / `ai-python/app/config.py`）

| 环境变量 | 默认值 | 作用说明 |
| :--- | :--- | :--- |
| `LLM_BASE_URL` | `https://api.deepseek.com` | 主对话模型 OpenAI 兼容端点 |
| `LLM_MODEL` | `deepseek-chat` | 主对话模型名称 |
| `LLM_API_KEY` | 环境变量注入 | 主对话模型密钥 |
| `LLM_THINKING_ENABLED` | `true` | 在最终知识回答轮（`final_answer`）开启 `thinking: {"type": "enabled"}` |
| `LLM_PLANNING_DISABLE_THINKING` | `true` | 在意图路由与 ReAct 工具规划轮显式关闭思考以降低延迟、稳定产出 `tool_calls` |
| `LLM_FALLBACK_ENABLED` | `false` | 是否启用火山方舟等多 Key 备用对话模型池 |
| `LLM_FALLBACK_API_KEYS` | 逗号分隔密钥列表 | 主模型超时或报错（首字产出前）自动轮转备用候选并记录 `120s` 冷却期 |
| `VISION_LLM_BASE_URL` | `https://ark.cn-beijing.volces.com/api/v3` | 火山方舟多模态视觉模型端点 |
| `VISION_LLM_MODELS` | `doubao-seed-2-1-lite-260915,doubao-seed-2-1-turbo-260628,doubao-seed-2-1-pro-260915` | 识图与识视频模型降级链：前序模型 403/404/429/5xx 或超时自动降级至下一个 |
| `AGENT_MAX_STEPS` | `3` | ReAct 工具循环最大步数（工单意图自动放宽至 `4` 步） |
| `AGENT_HISTORY_CHAR_BUDGET` | `12000` | 历史对话字符预算，超限时自动触发增量摘要压缩 |

---

## 6. 上下文构建与多模态附件桥接

Go 侧 `Bus.buildHistoryAndAttachments` 从 MySQL 按 `seq` 升序拉取当前小会话截至触发消息为止的最近 `history_limit` 条记录（过滤 `WELCOME` 与 `CARD` 消息），并对消息关联的所有 `im_attachment` 批量通过 `kodo.Signer.PrivateDownloadURL(objectKey, 2*time.Hour)` 生成短期只读签名链接，随 `AgentReplyRequest` 通过内网 gRPC 传入 Python。

Python 侧 `ContextCompactor.prepare_turn_context` 对历史记录执行标准化映射与压缩：

| 消息 `sender_type` | 映射大模型角色 | 处理规则 |
| :--- | :--- | :--- |
| `CUSTOMER` | `user` | 提取文本正文；纯图片/视频无文字消息自动转为 `[图片] (attachment_id=...)` 或 `[视频] (attachment_id=...)` 占位说明。 |
| `AI` | `assistant` | 仅使用已落库的最终回复正文（不含历史思考内容与前序临时检索原文）。 |
| `STAFF` | `assistant` | 保留坐席历史解答上下文。 |
| `SYSTEM` | 过滤跳过 | 系统状态提示与内部备注不进入大模型对话历史。 |

若当前会话包含图片或视频附件，`ContextCompactor` 会先通过火山方舟多模态视觉模型链提取紧凑的结构化媒体摘要索引（`[media_N] attachment_id=... | 类型=... | 模块=... | 错误码=... | 摘要：...`）并缓存在进程内 LRU 中，使文本主模型无需直接接收二进制大文件即可结合知识库与工单工具开展联合推理；需核查局部细节时再按需调用 `inspect_attachment` 工具。

---

## 7. 流式思考推送、引用剥离与最终落库

### 7.1 流式节流与内部引用实时剥离

Python 侧 `LLMClient.stream_turn` 通过 `AsyncOpenAI` 逐片解析 SSE 事件流，同时聚合增量正文（`delta.content`）与深度思考（`delta.reasoning_content`）。为避免每个 Token 都触发跨进程 gRPC 帧与 WebSocket 广播，`StreamDeltaFlusher` 实施双维度节流：

- **首片立即推送**（`chunk_seq == 1`），保障极低的首字感知延迟（TTFT）；
- **后续分片**：距离上次推送满 **200 毫秒** 或累计字符（思考 + 可见正文）新增满 **40 个字符** 时推送一次；
- **流正常结束时**：调用 `flush_tail` 补推最后一次完整文本。

在检索问答场景下，提示词允许模型在正文中标注 `[资料1]`、`[资料2]` 以追踪参考来源。`strip_citations(..., streaming=True)` 与 Go 侧 `imservice.WithoutCitations(..., true)` 会在流式阶段实时剥离完整的 `[资料N]` 标签以及末尾尚未拼完的半截标签（如 `[资`、`[资料1,`），防止前端打字机出现标签闪烁。流结束后，`extract_used_sources` 会从原始文本中解析出引用频次最高的最多 2 篇去重主文档，装入 `FinalReplyResult.sources` 供前端渲染参考文档链接。

### 7.2 单事务原子落库

收到 `FinalReplyResult` 或 `FallbackHandoff` 后，Go 侧 `Bus.persistAgentOutcome` 开启单个 GORM 事务执行以下步骤：

1. 对 `im_conversation` 与 `im_session` 执行 `SELECT ... FOR UPDATE` 行级悲观锁；
2. 二次校验 `isAgentSessionTurnValid`（小会话仍为 `OPEN`、`AGENT`、`AI_AGENT`、未过期且 `current_generation_id == generationID`）以及 `source_generation_id` 未重复落库；
3. 从 `conv.NextSeq` 分配连续递增序号 `seq` 并推进 `next_seq = seq + 1`，清空 `im_session.current_generation_id = NULL`；
4. 写入 `im_message`（`SenderType = "AI"`，若有 `CardPayload` 则 `MessageType = "CARD"`，否则为 `"TEXT"`）；
5. 同事务插入两条 `im_outbox` 事件：`message.created`（携带完整正式消息与引用/卡片）与 `ai.message.finish`（携带 `generation_id`、`message_id`、`seq`）；
6. 同事务将 `agent_task` 更新为终态（`SUCCEEDED` 或 `FAILED`）并置 `user_visible = 1`。

事务提交后立即唤醒 Outbox 分发通道，并调用 `EvalTraceRecorder.RecordTrace` 记录线上可观测快照。

---

## 8. 轮次失效与跨语言 HTTP/2 级联取消

旧轮次绝不能侵占新序号或干扰后续接待。以下任一情形发生时，旧 `generation_id` 立即失效：

- **客户连续补发新消息**：发送事务将 `im_session.current_generation_id` 替换为新一轮 ID；
- **客户或系统发起转人工**：大会话下产生处于 `QUEUEING` 或 `HUMAN_AGENT` 状态的 `HUMAN` 小会话；
- **智能助手小会话到期关闭**。

**跨语言级联中止机制**：
Go 侧在每次收到 `StreamDelta` 准备推送前都会调用 `loadAliveAgentSession` 校验会话与 `generation_id` 是否仍然存活。一旦发现轮次已失效，回调立即返回 `context.Canceled`，取消 `replyCtx`。gRPC 基于 HTTP/2 发送 `RST_STREAM` 取消信号，Python `grpc.aio` 协程随即抛出 `asyncio.CancelledError`，`LLMClient.stream_turn` 捕获后立即关闭底层 OpenAI 异步 HTTP 流并退出状态图（不产生兜底消息），Go 侧将对应 `agent_task` 标记为 `ABANDONED` 并释放会话锁。整个过程不写多余的 `im_message`，会话 `seq` 保持严格连续无空洞。

---

## 9. 异常兜底与前端展示协议

### 9.1 统一异常兜底（`FallbackHandoff`）

当主备对话模型均超时（`MODEL_TIMEOUT`）、接口报错（`MODEL_ERROR`）、SSE 流中途异常断开未收到合法 `finish_reason`（`STREAM_INTERRUPTED`）或知识库整体不可达（`RETRIEVAL_ERROR`）时，系统不会让 Outbox 反复空转重试导致客户干等，而是统一收敛至 `fallback_handoff` 节点，向客户落库并推送一条带有转人工确认卡片（`card.type = "human_handoff"`）的安抚消息，客户点击卡片按钮即可一键进入人工坐席排队。

### 9.2 客户页渲染体验（`frontend/api`）

客户会话端严格使用 `@chatui/core` 原生组件：

1. 收到 `message.accepted`（含 `generation_id`）且处于 `AI_AGENT` 模式时，立即插入临时气泡 `delta_{generationId}`（状态 `updating`），展示未完成态 `Think` 组件（「正在思考」）；
2. 收到匹配当前 `generation_id` 的 `ai.message.delta` 时，用最新累计 `reasoning` 与累计 `text` 覆盖渲染；一旦正文非空，`Think` 切换为完成态，下方通过 `TypingBubble` 流式展示回答；
3. 收到正式 `message.created` 与 `ai.message.finish` 后，移除 `delta_{generationId}` 临时气泡，渲染正式 AI 文本或卡片消息。

---

## 10. 自动化测试覆盖

- **Go 侧测试**：
  - `backend-go/internal/eventbus/eventbus_test.go`：验证 `ai.reply.requested` 消费、Redis 会话锁互斥、FAQ 直答短路、流式 `ai.message.delta` 推送、轮次抢占级联取消（`ABANDONED`）及 `persistAgentOutcome` 事务原子性。
  - `backend-go/internal/adapter/pygrpc/client_test.go`：验证 Go <-> Python `StreamAgentReply` gRPC 流式通信与 `ctx.Done()` 超时/取消传播。
- **Python 侧测试**：
  - `ai-python/tests/`：通过 `pytest` 覆盖 `StreamDeltaFlusher` 节流与引用剥离、`LLMClient` 显式 `finish_reason` 守卫与多 Key 失败轮转、LangGraph 8 节点状态流转及异常 `FallbackHandoff` 闭环。
