# 客服 IM 实时网关与会话实现说明

本文档说明 OmniDesk 仓库中**已落地的原生 Go 客服 IM 系统**（`backend-go/`）。客户、AI 智能客服与人工坐席在同一场大会话内完成实时收发消息、FAQ 点击直答、图片/视频多媒体发送、流式思考推送、转人工排队分配与断线无缝补拉。所有架构与细节均以当前 `backend-go/` 与 `ai-python/` 代码实现为准。

---

## 1. 核心设计取舍

客服场景几乎都是「一个客户对应 AI 助手或一位接待坐席」，不存在客户互聊或万人大群。因此数据与保序模型高度收敛：

- **单表大会话连续序号**：每个客户拥有唯一的大会话（`im_conversation`），所有客户可见消息写入同一张 `im_message` 表，并在大会话行锁保护下分配严格递增的连续序号 `seq`。AI 助手阶段与人工接待阶段各自使用独立的小会话（`im_session`），但**切换小会话绝不重置 `seq`**。
- **Transactional Outbox + Kafka 双模事件总线**：业务写库与 `im_outbox` 待投递事件在同一个 GORM MySQL 事务中原子提交；提交后通过内存通道即时唤醒（`OutboxPublisher.Notify`）配合 300ms 租约轮询投递至 Kafka（`omnidesk.im.realtime` / `omnidesk.ai.reply`）。在本地开发未启动 Kafka 或单元测试环境下，事件总线自动无缝降级为进程内协程直投，无需切换代码分支。
- **MySQL 为唯一历史事实源**：WebSocket 写缓冲满、网络闪断或网关重启均不影响已提交消息；客户端重连后携带本地连续水位 `last_received_seq` 发起 `conversation.sync`，按 `seq` 从 MySQL 无缝补齐。Redis 仅承载一次性握手票据、在线路由租约、送达水位与会话级互斥锁。

---

## 2. 服务端入口与整体拓扑

HTTP REST、WebSocket 长连接与内部工具回调在 `backend-go` 中分端口隔离监听：

| 入口 | 默认端口 | 协议 / 路径 | 承载模块 |
|---|---|---|---|
| 客户端与坐席 HTTP API | `:8091` | Gin REST (`/api/client/im/*`, `/api/admin/im/*`) | `internal/handler/im/handler.go` |
| WebSocket 实时网关 | `:8092` | `gorilla/websocket` (`/ws/im`) | `internal/ws/server.go` |
| 内部业务工具 gRPC | `:50052` | gRPC `BusinessToolService` | `internal/grpcserver/tool_server.go`（供 `ai-python` 回调转人工与工单） |

- 客户端 HTTP 接口前缀为 `/api/client/im/**`，由 `middleware.CustomerAuth` 校验客户 Bearer 短令牌。
- 坐席与管理端 HTTP 接口前缀为 `/api/admin/im/**`（及 `/api/admin/config/**`），由 `middleware.AdminAuth` 校验后台 Bearer 短令牌。

```mermaid
flowchart LR
    C_UI["客户会话端 (:5173)"] -->|"HTTP :8091"| H_IM["im.Handler"]
    S_UI["坐席工作台 (:8000)"] -->|"HTTP :8091"| H_IM
    C_UI -->|"WebSocket :8092 /ws/im"| WS_GW["ws.Server / Connection"]
    S_UI -->|"WebSocket :8092 /ws/im"| WS_GW

    H_IM --> CHAT["im.ChatService / HandoffService"]
    WS_GW --> CHAT
    WS_GW <--> REG["ws.Registry (32 分片连接表)"]
    REG <--> RD[("Redis 票据 / 路由租约")]

    CHAT -->|"同事务写消息 + Outbox"| MY[("MySQL 8.0")]
    CHAT -->|"Notify 即时唤醒"| BUS["eventbus.Bus"]
    MY <-->|"租约轮询 im_outbox"| BUS
    BUS <-->|"omnidesk.im.realtime / ai.reply<br/>(未开 Kafka 自动本地降级)"| MQ[["Kafka"]]
    BUS -->|"RealtimePort 扇出"| REG
    BUS <-->|"gRPC StreamAgentReply (:50051)"| PY["ai-python (LangGraph + PGVector)"]
    PY -->|"gRPC TransferToHuman (:50052)"| CHAT
```

---

## 3. Go 模块分层清单

业务逻辑严格收敛在 `internal/service/im` 与 `internal/eventbus`，`internal/ws` 网关层只管协议升级、读写协程、限流与同步缓冲，不直接拼接任何业务 SQL：

| 目录 / 文件 | 核心职责 |
|---|---|
| `internal/middleware/middleware.go` | `CustomerAuth` 与 `AdminAuth` 双端 Bearer 鉴权中间件 |
| `internal/handler/im/handler.go` | 客户端与管理端全部 27 条 IM HTTP 路由（会话、历史、FAQ 推荐/联想、换票、转人工、坐席状态、附件直传） |
| `internal/handler/sysconfig/handler.go` | `GET/PUT /api/admin/config/dialog` 与 `/welcome` 会话生命周期及欢迎语配置 |
| `internal/ws/server.go` | 监听 `:8092`，升级前校验跨域来源、原子核销一次性 Ticket 并复核登录态 |
| `internal/ws/connection.go` | 单连接读写分离双协程（`readPump` / `writePump`）+ 串行命令协程（`commandLoop`）、令牌桶限流与 `syncBuffer` 断线同步缓冲 |
| `internal/ws/registry.go` | 32 分片并发连接注册表（`numRegistryShards = 32`）、5 秒鉴权复核缓存与 Redis 在线路由租约管理（实现 `port.RealtimePort`） |
| `internal/ws/events.go` | WebSocket JSON 信封结构、事件常量与 Outbox 载荷编解码 |
| `internal/service/im/ticket.go` | 签发与通过 Redis `GETDEL` 原子销毁一次性 WebSocket 票据 |
| `internal/service/im/chat.go` | 大会话/小会话推进、消息落库、FAQ 点击直答、内部备注、分页同步、已读/送达游标与消息评价 |
| `internal/service/im/handoff.go` | 客户或 Agent 触发转人工、坐席领取（`Claim`）、转交（`Transfer`）与结束会话（`Close`） |
| `internal/service/im/assign.go` | `AssignWorker` 每秒先来先服务排队分配、技能组与饱和度选人及排队超时繁忙提醒 |
| `internal/service/im/staff.go` | 坐席接单状态（`AVAILABLE` / `AWAY`）、最大接待容量与技能组配置 |
| `internal/service/im/attachment.go` | 七牛云 Kodo 私有空间图片/视频上传凭证签发、状态校验与 7 天私有下载链接签名 |
| `internal/eventbus/bus.go` | `im_outbox` 租约抢占、内存通道即时唤醒与 Kafka 生产/消费双模投递 |
| `internal/eventbus/ai_handler.go` | 消费 `ai.reply.requested`：加会话分布式锁 -> Go 进程内 `FAQPort` 直答判定 -> gRPC 流式调用 `ai-python` 并回写最终回复 |

---

## 4. 一次性票据握手与分片连接池

浏览器 WebSocket API 无法自定义 `Authorization` 请求头，而把长期 Bearer 令牌直接拼在 URL Query 中存在泄漏风险。因此系统采用「短令牌换取一次性 Ticket -> 升级前原子销毁」机制：

```mermaid
sequenceDiagram
    participant 页面 as 客户端 / 坐席端
    participant HTTP as im.Handler (:8091)
    participant WS as ws.Server (:8092)
    participant Redis as Redis
    participant Auth as auth.Service

    页面->>HTTP: POST /api/{client|admin}/im/ws-ticket (带 Bearer 短令牌)
    HTTP->>Auth: 校验短令牌有效并读取关联身份
    HTTP->>Redis: SET im:ticket:<ticket> JSON(actor, authRef, expiresAt) EX 60
    HTTP-->>页面: 返回 {ticket, expires_at, ws_path: "/ws/im"}

    页面->>WS: GET /ws/im?ticket=<ticket>
    WS->>Redis: GETDEL im:ticket:<ticket>（原子取走，仅能消费一次）
    WS->>Auth: 用 authRef 二次复核短令牌仍有效
    alt 票据缺失、已被使用或登录态失效
        WS-->>页面: 直接返回 HTTP 401 / 403 JSON，绝不先升级再踢人
    else 核验通过
        WS-->>页面: HTTP 101 Switching Protocols
        WS->>Redis: Pipeline 写入 im:route:session:<sid> 与 im:route:actor:<type>:<id> (带 lease_token)
    end
```

关键工程保护（`internal/ws/`）：

1. **身份强绑定**：客户票据与坐席票据记录不同的 `ActorType`（`CUSTOMER` / `STAFF`），后续所有 WebSocket 命令均以连接内存绑定的身份为准，绝不信任客户端载荷自报的身份。
2. **单连接三协程与慢消费者保护**：每条连接包含 `readPump`（读帧与刷新读超时）、`commandLoop`（单连接有界队列 `cap=64` 串行执行业务命令，防止并发 `sync` 与 `send` 交错）与 `writePump`（独占底层 Socket 写操作与定时 Ping 心跳）。待写缓冲 `sendCh` 容量为 `256`，若慢客户端堆积满则主动断开，交由重连按 `seq` 从 MySQL 补齐，绝不阻塞广播协程。
3. **动态登录态复核**：每次执行客户端命令、每次 Ping 心跳续期以及 `Registry.DeliverToAudience` 主动扇出消息前，都会复核该连接关联的 `authRef` 是否仍然有效（扇出路径带默认 `5s` 的本地时间戳缓存以降低高频流式推送开销）。一旦后台退出登录或账号被禁用，旧连接立即停止收发并关闭。
4. **租约防误删**：连接断开清理 Redis 路由时，仅当 `im:route:session:<sid>` 中的 `lease_token` 与当前连接一致才执行删除，防止旧连接延迟断开误清重连后的新路由。

生产环境需将 `server.cross_origin` 从 `*` 收紧为实际前端域名列表。

---

## 5. 大会话与小会话状态机

每个客户只有一行 `im_conversation`，消息序号 `seq` 从 `1` 连续递增。首次进入会话页调用 `GET /api/client/im/conversation`：无大会话则自动创建；若新建了 `AI_AGENT` 小会话，同事务自动写入欢迎语（`WELCOME`）与 8 条精选 FAQ 引导卡片（`CARD`）。

大会话下挂载按轮次独立计时的 `im_session` 小会话，AI 助手与人工接待互不混用 `session_id`：

| `session_kind` | `mode` | 含义与生命周期 |
|---|---|---|
| `AGENT` | `AI_AGENT` | 客户与智能助手对话（默认有效期 13 小时，到期后下次进入自动新建助手小会话） |
| `HUMAN` | `QUEUEING` | 客户触发转人工后进入待接入队列，尚未分配给具体坐席（默认有效期 24 小时） |
| `HUMAN` | `HUMAN_AGENT` | 某位在线坐席已领取或由系统自动分配接入，正在人工接待 |
| `HUMAN` | `CLOSED` | 当前接待坐席结束了本轮人工服务；人工小会话标记 `ENDED/CLOSED`，同时自动补建新的助手小会话，大会话继续可用 |

```mermaid
stateDiagram-v2
    [*] --> AI_AGENT: 打开大会话，准备 AGENT 小会话
    AI_AGENT --> QUEUEING: 客户点击转人工 / Agent 工具触发转人工（新建 HUMAN 小会话）
    QUEUEING --> HUMAN_AGENT: 自动分配选中在线坐席 / 坐席手动领取 (Claim)
    HUMAN_AGENT --> QUEUEING: 当前坐席转回排队队列（复用同一条 HUMAN 小会话）
    HUMAN_AGENT --> HUMAN_AGENT: 当前坐席转交给另一位启用中的坐席
    HUMAN_AGENT --> CLOSED: 当前坐席结束本轮人工服务 (Close)
    CLOSED --> AI_AGENT: 结束同事务补建新的 AGENT 小会话，seq 跨会话连续递增
```

会话切换约束：
- 会话模式仅能由服务端状态机流转修改，前端无法直接指定模式。
- 转人工、坐席领取、转交或结束人工会话时，都会清空 `current_generation_id`，使任何在途旧 AI 推理分片或迟到回写被幂等拦截，杜绝在人工对话中穿插旧的 AI 回答。
- 每次人工会话状态变更（转人工排队、坐席接入、转交、结束）均在同事务写入一条占 `seq` 的 `SYSTEM` 提示消息，并向 Outbox 写入 `conversation.updated` 实时通知客户与相关坐席。
- 会话有效期通过 `GET` / `PUT /api/admin/config/dialog` 动态配置（上限 `8760` 小时），修改配置只影响后续新建的小会话，不篡改存量会话已写入的 `expires_at`。

---

## 6. 人工排队与每秒自动分配（`AssignWorker`）

转人工接口（`HandoffService.CustomerTransfer` 或 Python Agent 回调 `TransferToHuman`）只负责把会话切入 `QUEUEING` 并提交事务，随后调用 `AssignWorker.Enqueue` 向 `im_assign_task` 表登记一条 `PENDING` 任务（`session_id` 唯一索引防重；转回排队时重置 `queued_at` 以保证公平）。即使入队瞬时失败，`AssignWorker.PrepareRound` 每 15 秒巡检也会自动补齐漏登记的 `QUEUEING` 会话。

`AssignWorker`（`internal/service/im/assign.go`）内置 1 秒定时器调用 `DistributeOnce`：

1. **先来先服务**：按 `queued_at ASC, id ASC` 扫描待分配任务，通过数据库乐观更新抢占 15 秒分配租约（`lease_until` / `lease_owner`）。
2. **在线与容量过滤**：通过 `StaffService.OnlineAssignableStaff` 筛选后台账号启用中、接单状态为 `AVAILABLE`、WebSocket 网关在线（本机连接表或 Redis 路由有效）且当前接待数未达 `capacity`（默认 5）的坐席。
3. **技能组与饱和度排序（`OrderSkillGroups`）**：
   - 按 `skill_group` 分组（空字符串归入默认组），组优先级取该组内坐席的最高 `priority`，高优先级技能组优先尝试；
   - 组内先做随机洗牌打散固定偏序，再按坐席 `priority` 从高到低排序；`priority` 相同时按**饱和度（当前接待会话数 / `capacity`）**从低到高排序。
4. **直接接入**：选中坐席后直接调用与手动领取同源的 `HandoffService.Claim`，行锁二次校验会话仍处于未分配 `QUEUEING` 状态后完成绑定，客户侧立即看到接待客服昵称。
5. **排队超时安抚**：等待超过 `max_wait_minutes`（默认 5 分钟）且 `notified = 0` 的会话，`PrepareRound` 会向客户发送一次繁忙安抚系统提示，不将客户移出队列。

---

## 7. 消息发送与 Outbox + Kafka 投递链路

客户端通过 WebSocket 发送文本或多媒体消息的 JSON 信封如下：

```json
{
  "type": "message.send",
  "request_id": "req-001",
  "conversation_id": "c8f9e1a2...",
  "payload": {
    "client_msg_id": "cmsg-20261218-001",
    "content": "请帮我查一下多维表格权限设置",
    "attachment_ids": []
  }
}
```

- `request_id` 仅用于将本次命令与服务端 `message.accepted` / `error` 回执配对。
- 服务端主动推送帧携带独立的 `event_id` 供客户端去重；同一条消息在本地乐观占位、`message.accepted` 与 `message.created` 之间按 `message_id` 或 `client_msg_id` 归并。

### 7.1 单连接前置校验与事务写库

`ws.Connection` 收到 `message.send` 后在单连接 `commandLoop` 中依次执行：
1. 复核当前连接关联短令牌仍有效；
2. 令牌桶限流 `TryAcquireSend()`（默认 `send_permits_per_second: 12`），超限直接回 `B0001`「发送过于频繁」，保护下游 MySQL；
3. 调用 `ChatService.SendMessage` 进入单个 GORM 事务：
   - `SELECT ... FOR UPDATE` 依次锁住 `im_conversation` 行与当前活跃 `im_session` 行，收口已过期小会话；
   - 校验权限：客户可在 `AI_AGENT`、`QUEUEING`、`HUMAN_AGENT` 下发言；坐席仅能在本人正在接待的 `HUMAN_AGENT` 会话发言；
   - **幂等去重**：按 `(sender_type, sender_id, client_msg_id)` 唯一索引查询，若已存在则直接返回原消息与原 `seq`，绝不重复占号；
   - **分配连续序号**：取 `conv.NextSeq` 作为本条消息 `seq`，将 `NextSeq + 1`，插入 `im_message` 并同事务插入一条 `message.created` 到 `im_outbox`；
   - **触发 AI 轮次**：若客户在 `AI_AGENT` 小会话发言，生成新的 `generation_id` 写入 `im_session.current_generation_id`（自动作废上一轮未完成的生成），并同事务插入一条 `ai.reply.requested` 到 `im_outbox`。

数据库事务回滚时 `NextSeq + 1` 一并回滚，因此已提交的消息序号永远连续无空洞。

### 7.2 提交后即时唤醒与双模异步投递

```mermaid
sequenceDiagram
    participant 页面 as 客户端 WebSocket
    participant WS as ws.Connection
    participant Chat as im.ChatService
    participant MySQL as MySQL (im_message + im_outbox)
    participant Bus as eventbus.Bus
    participant Kafka as Kafka (或本地协程降级)
    participant Reg as ws.Registry

    页面->>WS: message.send
    WS->>Chat: SendMessage(...)
    Chat->>MySQL: 事务：锁会话 -> 分配 seq -> 写 im_message -> 写 im_outbox
    MySQL-->>Chat: Commit 成功
    Chat-->>WS: 返回已落库 MessageWire
    WS-->>页面: message.accepted {message_id, client_msg_id, seq, generation_id}
    Chat->>Bus: OutboxPublisher.Notify(eventIDs...)
    Bus->>MySQL: CAS 抢占租约 (status=PROCESSING, attempts+1, lease_until)
    Bus->>Kafka: 投递 omnidesk.im.realtime / omnidesk.ai.reply
    Kafka->>Bus: 消费组拉取并幂等核验 status
    Bus->>Reg: DeliverToAudience(frameJSON)
    Reg-->>页面: message.created
    Bus->>MySQL: WHERE event_id=? AND attempts=? 标记 status=DONE
```

- **租约版本防并发覆盖**：`Bus.claimAndRouteRow` 抢占事件时原子递增 `attempts` 并写入 `lease_until`；消费完成（`markDone`）或失败退避（`markRetryOrDead`）均校验 `attempts` 版本一致，超过 `outbox_max_attempts`（默认 10 次）标记为 `DEAD`，已落库消息不受影响。
- **按模式精准扇出**：
  - `AI_AGENT`：仅推送给该客户的所有在线标签页（`CUSTOMER`）；
  - `QUEUEING`：推送给该客户及所有在线坐席（`CUSTOMER_ALL_STAFF`），方便坐席工作台实时看到待接入队列新消息；
  - `HUMAN_AGENT`：推送给该客户与当前接待坐席（`CUSTOMER_ASSIGNED`）。

---

## 8. 断线重连无缺口补拉（`SyncBuffer`）

客户端为每个会话维护「本地已连续收到的最大序号 `lastSeq`」。重连成功后发送：

```json
{
  "type": "conversation.sync",
  "request_id": "req-002",
  "conversation_id": "c8f9e1a2...",
  "payload": { "last_received_seq": 120 }
}
```

服务端 `Connection.handleConversationSync` 通过内存同步缓冲消除「查库期间实时新消息乱序插入」的经典竞态：

1. **开启会话级同步缓冲（`BeginSync`）**：从这一刻起，`Registry` 推向该连接该会话的所有实时事件被 `Connection.Offer` 暂存进内存 `syncBuffer`（同步期间跳过临时的 `ai.message.delta` 分片，直接等待最终落库消息）。
2. **分页追平数据库水位**：读取当前已提交最大序号水位 `H = next_seq - 1`，按页（默认 50 条）把 `last_received_seq < seq <= H` 的历史消息通过 `message.created` 推给客户端。
3. **有序刷出增量缓冲（`FinishSync`）**：数据库追平至 `H` 后，将缓冲中 `seq > H` 的实时帧按 `(seq ASC, arrival_order ASC)` 排序依次发出，最后发送 `conversation.sync.complete`（携带 `watermark`、`synced_seq`、`has_more`）。
4. **溢出保护**：若同步期间突发超过 `max_pending_sync_events`（默认 200 条）导致缓冲溢出，服务端中止本轮同步并返回 `error`（「同步缓冲已满，请重新同步」），客户端收到后从最新连续序号重新发起 `sync` 即可。

向上翻阅更早历史消息则走独立 HTTP 接口：`GET /api/client/im/conversations/:id/messages?before_seq=&limit=`（管理端对应 `/api/admin/im/conversations/:id/messages`）。

---

## 9. 送达游标、已读游标与坐席内部备注

### 9.1 已接收、已送达与已读三级语义

| 状态 | 触发时机 | 持久化位置 |
|---|---|---|
| `accepted` | `SendMessage` 数据库事务提交成功 | `im_message` 表存在该记录 |
| `delivered` | 客户端收到推送后上报 `message.delivery_ack` | Redis `im:delivered:<sessionId>:<conversationId>`（随连接 TTL 过期） |
| `read` | 页面可见且聚焦时客户端上报 `conversation.read` | MySQL `im_conversation_member.last_read_seq` |

两条游标均**单调递增**，且服务端会将客户端上报的序号钳制在当前已提交最大序号 `next_seq - 1` 以内，防止伪造未来序号把尚未落库的消息提前标为已读。

### 9.2 坐席内部备注（`im_staff_note`）

当前接待坐席可通过 WebSocket 命令 `staff.note.add` 添加内部协作备注：
- 备注独立保存在 `im_staff_note` 表，**不进 `im_message`、不占大会话 `seq`、绝不推送给客户，也不进入客户可见的 AI 上下文**。
- 发起命令的当前连接立即收到带 `request_id` 的 `staff.note.created` 回执；Outbox 载荷记录 `SkipSessionID`，将该备注扇出给同一坐席打开的其他浏览器标签页而不重复推给原连接。
- 坐席重连或接手排队会话时，通过 `GET /api/admin/im/conversations/:id/notes` 拉取历史备注。

---

## 10. 跨语言 AI 流式回复与级联取消

当 `eventbus.Bus` 消费到 `ai.reply.requested` 事件时（`internal/eventbus/ai_handler.go`，最大并发度 `32`）：

1. **会话级互斥锁**：通过 Redis `SET NX` 获取 `im:agent:lock:<conversationId>`（释放使用 Lua 比对 token 删除），保证同一会话不会有两个 AI 回复协程并发乱序。
2. **轮次存活校验**：检查当前小会话仍处于 `OPEN` & `AI_AGENT`、无活跃人工会话接管，且 `current_generation_id == event.generation_id`。
3. **Go 进程内 FAQ 优先直答**：纯文本消息优先调用 `port.FAQPort.MatchQuestion`（Bleve CJK BM25 + L1/L2 缓存）。若高置信直中（`DirectHit`），直接在单事务内落库 FAQ 回复（`message.created` + `ai.message.finish`）并清空 `current_generation_id`，全程零跨进程调用。
4. **gRPC Server-Streaming 流式推理**：FAQ 未直中时，创建 `RUNNING` 状态的 `agent_task`，组装最近 20 条会话历史、七牛 Kodo 附件临时签名下载 URL、FAQ 灰区桥接候选（`FaqBridgeCandidate`）与当前生效的系统提示词，通过 `port.AiEnginePort.StreamAgentReply`（`internal/adapter/pygrpc/client.go`）调用 `ai-python`（`:50051`）：
   - 每收到 `StreamDelta`（累计思考 `reasoning` 与去除了内部 `[资料N]` 标记的正文 `text`），实时校验轮次仍存活后调用 `RealtimePort.PushToCustomer` 推送 `ai.message.delta`（流式分片不占 `seq`、不写库）；
   - **级联取消**：若推理途中客户发起新提问或点击转人工，`current_generation_id` 变更使回调立即返回 `context.Canceled`，沿 gRPC HTTP/2 流级联取消 Python 侧的 LangGraph 与大模型流式生成任务，并将 `agent_task` 标记为 `ABANDONED`；
   - **最终幂等落库**：收到 `FinalReplyResult` 或降级 `FallbackHandoff` 后，在单事务内锁会话二次核验 `current_generation_id`，依托 `im_message.uk_im_message_generation` 唯一键幂等写入最终 AI 消息并投递 `message.created` 与 `ai.message.finish`。

---

## 11. MySQL 核心表与 Redis 键汇总

### 11.1 MySQL 表（`devops/mysql/sql/final.sql`）

| 表名 | 核心用途 |
|---|---|
| `im_conversation` | 客户唯一大会话，维护下一连续序号 `next_seq` |
| `im_session` | AI 助手或人工接待小会话，记录 `mode`、`assigned_staff_id`、`current_generation_id` 与 `expires_at` |
| `im_conversation_member` | 大会话参与成员及各自已读水位 `last_read_seq` |
| `im_message` | 客户可见消息表，含 `(conversation_id, seq)`、`(sender_type, sender_id, client_msg_id)` 与 `(source_generation_id)` 三个唯一约束 |
| `im_attachment` | 客户上传的图片/视频附件元数据与对象存储 Key |
| `im_staff_note` | 坐席内部备注，按时间排序，不占消息 `seq` |
| `im_staff_profile` | 坐席接单状态（`AVAILABLE`/`AWAY`）、最大接待数 `capacity`、技能优先级 `priority` 与 `skill_group` |
| `im_assign_task` | 人工排队自动分配队列 |
| `im_dialog_config` / `im_welcome_config` | 小会话生命周期时长配置与欢迎语配置 |
| `im_outbox` | 事务发件箱表（`PENDING` / `PROCESSING` / `DONE` / `DEAD`） |

> 约束：`im_message` 中带唯一索引的可空列 `client_msg_id` 与 `source_generation_id` 在 Go GORM 模型（`internal/model/models.go`）中全部定义为 `*string` 指针，缺省写入 `NULL`，严禁写入空字符串 `""`。

### 11.2 Redis 键空间

| Redis 键 | 默认 TTL | 用途 |
|---|---|---|
| `im:ticket:<ticket>` | `60s`（一次性 `GETDEL`） | WebSocket 握手一次性票据 |
| `im:route:session:<sessionId>` | `90s`（Ping/Pong 续期） | 单条 WebSocket 连接路由记录（含 `gateway_id` 与 `lease_token`） |
| `im:route:actor:<actorType>:<actorId>` | `90s` | 同一客户或坐席当前在线的多连接 `sessionId` 集合 |
| `im:delivered:<sessionId>:<conversationId>` | `90s` | 当前连接已确认送达的最大 `seq` |
| `im:agent:lock:<conversationId>` | `120s` | 同一大会话 AI 回复串行互斥锁 |

---

## 12. 自动化测试与边界验证

仓库已配备完整的 Go 竞态检测（`-race`）单元测试、端到端基准测试与前端回归测试：

- **WebSocket 网关与同步缓冲（`backend-go/internal/ws/ws_test.go`）**：覆盖一次性 Ticket 握手拦截、令牌桶限流、`SyncBuffer` 同步期间增量消息保序刷出与溢出保护、登录失效主动断连及 32 分片注册表路由续期。
- **IM 会话、幂等与自动分配（`backend-go/internal/service/im/im_test.go`）**：覆盖 `client_msg_id` 幂等不跳号、转人工/领取/转交/关闭状态机、多坐席并发抢单互斥、技能组与饱和度排序、内部备注隔离及游标防越界。
- **Outbox + Kafka / 本地双模与 AI 流式回写（`backend-go/internal/eventbus/eventbus_test.go`、`backend-go/internal/app/e2e_bench_test.go`）**：覆盖即时唤醒、租约重试、FAQ 直答、跨语言 gRPC 流式推送以及转人工后迟到 AI 生成结果的幂等丢弃。
- **前端协议合并与流式占位（`frontend/api/src/im/__tests__/imRegression.test.tsx`）**：覆盖 `ai.message.finish` 先于 `message.created` 到达时的缺口自动补拉、思考过程与耗时合并展示以及断线游标恢复。

一键运行全栈验证：

```bash
cd backend-go && go test -race ./internal/ws/... ./internal/service/im/... ./internal/eventbus/...
```
