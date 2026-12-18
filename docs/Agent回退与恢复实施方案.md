# 客服 Agent 回退、未决对账与孤儿副作用恢复方案

> **文档状态**：P0–P3 已全部落地实施  
> **适用范围**：Go Agent 副作用治理与内部工具 gRPC 服务（`backend-go/internal/service/agentgov/`、`internal/grpcserver/tool_server.go`、`internal/eventbus/ai_handler.go`、`internal/handler/agent/`）、Python LangGraph 工具客户端（`ai-python/app/clients/go_tools.py`、`app/agent/graph.py`）及 MySQL 核心表（`agent_task`、`agent_operation`）  
> **关联文档**：[智能客服Agent设计.md](智能客服Agent设计.md)、[客服工单工具技术方案.md](客服工单工具技术方案.md)、[AGENTS.md](../AGENTS.md)

---

## 1. 背景、核心哲学与设计边界

### 1.1 区分「认知层回退」与「现实层业务补偿」

在支持 ReAct 多步工具调用的智能客服系统中，“Agent 推理出错或中途断流如何回退”必须拆解为两个截然不同的层面：

- **推理回退（认知层）**：Agent 在多步规划中发现首轮检索策略无命中或参数校验未通过，在 LangGraph 状态图内部携带工具反馈回到 `react_reason` 节点重新规划（例如从 `DIRECT` 升级为 `STEP_BACK` / `HYDE`，或向用户追问缺失字段）。本质是**进程内内存状态演进**。
- **副作用补偿（现实层）**：当 Agent 在第 1 步已经通过工具在数据库中创建了工单，随后在第 2 步模型流式断流、超时失败，或客户补发新消息/转人工抢占取消了本轮生成，导致**该轮 AI 回复最终未能对客户可见（`user_visible = 0`）**。此时外部业务表已产生的写库副作用不会随 Python 协程销毁而自动消失，必须执行**业务级对账与补偿**。

**核心工程准则**：不空谈“所有工具自动回滚”，而是通过跨语言 WAL 预写日志、确定性对账与受控补偿保证四大确定性目标：

1. **可恢复**：单步失败或重试时无需盲目重跑已成功的写动作；
2. **可判定**：遇到网络超时或数据库未决异常（`UNKNOWN`），能向真实业务表查清到底有没有落库，**绝不盲目重放写操作**；
3. **可补偿**：对尚未向用户展示的失败/中断轮次，可逆的新建副作用自动逆序撤销，不可逆副作用转入 `MANUAL` 人工核查；
4. **不重复**：同一个工具操作绝不会因网络重传或重试生效两次。

### 1.2 四阶段能力全景（P0–P3）

| 阶段 | 核心能力 | 业务价值 |
| :--- | :--- | :--- |
| **P0：跨语言 WAL 预写记账** | 一轮回复登记 `agent_task`，每个写工具回调 Go `:50052` 执行前预写 `PENDING` `agent_operation` WAL，结束后回写终态与可重放信封。 | 全链路写副作用留痕、同 `operation_id` 幂等重放。 |
| **P1：未决操作自动对账** | 动态定时任务 `agent_operation_reconcile` 巡检 `UNKNOWN` 与超时滞留的 `PENDING` 记录，只读反查 `work_order` / `im_session` 核定真实状态。 | 超时场景绝不重复建单，超限未决操作升级 `MANUAL`。 |
| **P2：孤儿副作用自动补偿** | 动态定时任务 `agent_operation_compensate` 扫描 `FAILED`/`ABANDONED` 且 `user_visible = 0` 且已过宽限期的任务，逆序撤销孤儿新建 Bug 工单。 | 消除“客户没收到回复、后台却多出一张幽灵工单”的不一致。 |
| **P3：管理后台只读审计** | 暴露 `/api/admin/agent/tasks` 与 `/api/admin/agent/tasks/:taskId` 脱敏只读查询接口。 | 支撑运营与研发白盒审计每轮任务及工具补偿流水。 |

### 1.3 明确不做的边界

- **不做跨进程 LangGraph 持久化 Checkpoint**：单轮回复最多 `3~4` 步（`<= 60s`），进程级故障由 Go Transactional Outbox 租约接管配合 WAL 幂等与对账兜底，无需序列化 Python 运行时对象图。
- **不自动回滚发票工单与已对客户展示的工单**：发票工单（`invoice.*`）及 Bug 更新/取消均归类为 `IRREVERSIBLE`；且一旦 AI 回复已落库对客户可见（`user_visible = 1`），绝不背着客户自动撤单。
- **不复用面向客户的 `cancel_work_order` 工具做自动回滚**：客户主动取消记录 `cancel_reason = "user_cancelled"`，系统自动补偿必须走 Go `ticket.Service.CancelForAgentRollback` 专用内部方法，审计记录标记为 `SYSTEM` / `agent_rollback`。

---

## 2. Go + Python 架构下的关键工程事实

| 编号 | 代码事实 | 所在位置 | 架构设计约束 |
| :---: | :--- | :--- | :--- |
| 2.1 | Go 是 MySQL 31 张业务表的唯一写库事实源，Python 无直连 MySQL 权限 | `AGENTS.md` / `backend-go/internal/grpcserver/tool_server.go` | WAL 记账（`BeginOperation` / `MarkOperation*`）与工单事务同处 Go 进程内，消除跨语言双写分布式事务复杂度。 |
| 2.2 | `agent_task.task_id` 在消费 `ai.reply.requested` 启动时独立生成（32 位十六进制） | `backend-go/internal/eventbus/ai_handler.go` | `task_id` 独立于会话 `generation_id`，随 `AgentReplyRequest.agent_task_id` 传入 Python。 |
| 2.3 | Python `react_act` 只要包含写工具即退化为严格按序串行调用 | `ai-python/app/agent/graph.py` (`_react_act_node`) | 不存在同一步并发写工具乱序竞争，逆序补偿只需按 `created_at DESC, id DESC` 执行。 |
| 2.4 | 每次写工具调用构造确定性 `operation_id = "{agent_task_id}:{step_no}:{tool_call_id}"` | `ai-python/app/clients/go_tools.py` (`build_tool_operation_context`) | 超长单号经 `agentgov.NormalizeOperationID` 压缩为「前缀 + SHA-256 12 位短指纹」，严防截断碰撞。 |
| 2.5 | Python 调用 Go `:50052` 遇到网络或超时异常时，捕获并返回结构化 `UNKNOWN_RESULT` Observation | `ai-python/app/clients/go_tools.py` | 严禁模型在 RPC 未决时向客户谎称操作已完成，同时 Go 侧未确认操作交由对账器闭环。 |
| 2.6 | AI 回复落库与 `agent_task` 更新在 `persistAgentOutcome` 单事务内原子完成 | `backend-go/internal/eventbus/ai_handler.go` | 只有正式 AI 消息写入 `im_message` 的同一事务才将 `user_visible` 置为 `1`；中途抢占取消仅置 `status = "ABANDONED"`、`user_visible = 0`。 |
| 2.7 | 内置定时任务统一由 Go `schedule` 模块按 Cron 动态调度与记录执行日志 | `backend-go/internal/service/agentgov/schedule.go` | 对账、补偿与过期日志清理作为 `port.ScheduleHandler` 注册，无需外部调度中间件。 |

---

## 3. 两层治理模型与双状态机

### 3.1 核心标识定义

| 标识 | 格式与来源 | 作用说明 |
| :--- | :--- | :--- |
| `task_id` | `ids.NewID()`（32 位 hex） | 唯一标识单次 `StreamAgentReply` 执行生命周期。 |
| `operation_id` | `{taskId}:{stepNo}:{toolCallId}`（最长 128 字符） | `agent_operation` 唯一索引键，用于同一工具调用的 WAL 跟踪与幂等重放。 |
| `business_key` | 新建工单：`{generationId}:{sceneCode}`（或 `{customerId}:{sourceMessageId}:{sceneCode}`）；更新/取消：`wo:{workOrderId}`；转人工：`handoff:{conversationId}` | 跨 `toolCallId` 关联业务实体的对账反查键。 |
| `arguments_digest` | `SHA-256(sceneCode + "|" + payloadJSON)` | 64 位十六进制参数指纹，不落敏感原文即可比对参数一致性。 |
| `user_visible` | `0`（未展示） / `1`（已落库展示） | 决定失败/中断任务的写副作用能否自动回滚的核心安全闸门。 |

### 3.2 操作执行状态机与补偿状态机

**1. 操作执行状态（`agent_operation.status`）**：

```mermaid
stateDiagram-v2
    [*] --> PENDING: BeginOperation 预写 WAL
    PENDING --> SUCCESS: 工具业务事务明确成功 (含缓存信封与 external_ref)
    PENDING --> FAILED: 参数校验未通过 / 短窗防重拦截等明确无副作用失败
    PENDING --> UNKNOWN: 数据库执行报错 / RPC 超时 / 进程崩溃滞留超 60s

    UNKNOWN --> SUCCESS: ReconcileDueOperations 反查业务表确认已落地
    UNKNOWN --> FAILED: ReconcileDueOperations 反查确认未落地且所属任务已终结
    UNKNOWN --> MANUAL: 尝试对账达 MaxAttempts(5次) 仍无法判定
```

**2. 孤儿副作用补偿状态（`agent_operation.compensation_status`，独立演进）**：

```mermaid
stateDiagram-v2
    [*] --> NONE: 默认初始态
    NONE --> PENDING: 任务 FAILED/ABANDONED 且 user_visible=0 且过宽限期 (仅限可逆新建 Bug 工单)
    NONE --> MANUAL: 任务失败未展示但属不可逆操作 (发票工单 / Bug更新 / 取消 / 转人工)

    PENDING --> COMPENSATING: 补偿协程获取 lease_until 租约
    PENDING --> MANUAL: MarkUserVisible 发现回复最终对用户可见，立即熔断自动回滚
    COMPENSATING --> COMPENSATED: CancelForAgentRollback 成功撤销孤儿工单
    COMPENSATING --> FAILED: 数据库临时错误，退避等待下次重试
    FAILED --> COMPENSATING: 到达 next_retry_at 重新领取
    FAILED --> MANUAL: 尝试达 MaxAttempts(5次) 或工单已被坐席结案关闭
```

---

## 4. MySQL 数据模型（`devops/mysql/sql/final.sql`）

表结构统一维护在 `devops/mysql/sql/final.sql`，与 Go GORM 模型 `model.AgentTask`、`model.AgentOperation`（`backend-go/internal/model/models.go`）一一对应：

### 4.1 `agent_task`（Agent 任务头表）

```sql
CREATE TABLE IF NOT EXISTS `agent_task` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `task_id` varchar(32) NOT NULL COMMENT '任务业务 ID',
  `conversation_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 大会话 ID',
  `session_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 小会话 ID',
  `customer_id` varchar(32) NOT NULL DEFAULT '' COMMENT '客户 ID',
  `generation_id` varchar(64) NOT NULL DEFAULT '' COMMENT '关联生成轮次 ID',
  `source_message_id` varchar(32) NOT NULL DEFAULT '' COMMENT '触发本任务的客户消息 ID',
  `status` varchar(16) NOT NULL DEFAULT 'RUNNING' COMMENT 'RUNNING / SUCCEEDED / FAILED / ABANDONED',
  `user_visible` tinyint NOT NULL DEFAULT 0 COMMENT '回复是否已落库对客户可见：0否 1是',
  `compensation_scanned` tinyint NOT NULL DEFAULT 0 COMMENT '是否已完成补偿入队扫描：0否 1是',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  `finished_at` datetime(3) DEFAULT NULL COMMENT '终结时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_agent_task_id` (`task_id`),
  KEY `idx_agent_task_session` (`session_id`, `created_at`, `id`),
  KEY `idx_agent_task_generation` (`generation_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='Agent 任务头';
```

### 4.2 `agent_operation`（写副作用工具 WAL 表）

```sql
CREATE TABLE IF NOT EXISTS `agent_operation` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `operation_id` varchar(128) NOT NULL COMMENT '幂等操作单号 taskId:stepNo:toolCallId',
  `task_id` varchar(32) NOT NULL COMMENT '所属 Agent 任务 ID',
  `conversation_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 大会话 ID',
  `session_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 小会话 ID',
  `customer_id` varchar(32) NOT NULL DEFAULT '' COMMENT '客户 ID',
  `generation_id` varchar(64) NOT NULL DEFAULT '' COMMENT '执行时的生成轮次 ID',
  `source_message_id` varchar(32) NOT NULL DEFAULT '' COMMENT '触发本任务的客户消息 ID',
  `step_no` int NOT NULL DEFAULT 0 COMMENT 'ReAct 步号',
  `tool_name` varchar(64) NOT NULL COMMENT '工具名',
  `operation_kind` varchar(32) NOT NULL DEFAULT '' COMMENT 'WORK_ORDER_CREATE / WORK_ORDER_UPDATE / WORK_ORDER_CANCEL / HUMAN_HANDOFF',
  `side_effect_level` varchar(16) NOT NULL COMMENT 'REVERSIBLE / IRREVERSIBLE',
  `arguments_digest` char(64) NOT NULL DEFAULT '' COMMENT '参数 SHA-256 指纹',
  `arguments_summary` varchar(2000) NOT NULL DEFAULT '' COMMENT '脱敏参数摘要（严禁写入邮箱/税号/手机号/正文）',
  `business_key` varchar(128) NOT NULL DEFAULT '' COMMENT '业务对账键',
  `status` varchar(16) NOT NULL DEFAULT 'PENDING' COMMENT 'PENDING / SUCCESS / FAILED / UNKNOWN / MANUAL / ABANDONED',
  `result_observation` longtext COMMENT '缓存的工具响应信封 JSON（供幂等重放）',
  `result_status` varchar(32) NOT NULL DEFAULT '' COMMENT '业务执行状态（CREATED / UPDATED / CANCELLED 等）',
  `external_ref` varchar(64) NOT NULL DEFAULT '' COMMENT '落地业务主键（如 work_order_id 或 session_id）',
  `error_code` varchar(64) NOT NULL DEFAULT '' COMMENT '结构化错误码',
  `compensation_status` varchar(16) NOT NULL DEFAULT 'NONE' COMMENT 'NONE / PENDING / COMPENSATING / COMPENSATED / FAILED / MANUAL',
  `attempts` int NOT NULL DEFAULT 0 COMMENT '对账或补偿已尝试次数',
  `next_retry_at` datetime(3) NOT NULL COMMENT '下次允许巡检时间',
  `lease_until` datetime(3) DEFAULT NULL COMMENT '分布式巡检领取租约到期时间',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_agent_operation_id` (`operation_id`),
  KEY `idx_agent_operation_task` (`task_id`, `created_at`, `id`),
  KEY `idx_agent_operation_business` (`customer_id`, `source_message_id`, `tool_name`),
  KEY `idx_agent_operation_reconcile` (`status`, `next_retry_at`, `lease_until`),
  KEY `idx_agent_operation_compensate` (`compensation_status`, `next_retry_at`, `lease_until`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='Agent 副作用操作 WAL';
```

---

## 5. 治理策略参数（`agentgov.Options`）

`backend-go/internal/service/agentgov/service.go` 提供函数式 `Option` 配置与生产级默认值：

| 参数字段 | 默认值 | 说明 |
| :--- | :---: | :--- |
| `Enabled` | `true` | 副作用治理总开关；关闭时所有记账、对账与补偿逻辑直接短路。 |
| `ShadowOnly` | `false` | 影子观察开关；为 `true` 时只记账不执行后台对账与补偿。 |
| `CompensationEnabled` | `true` | 是否开启未可见失败任务的孤儿副作用自动回滚。 |
| `CompensationGrace` | `10s` | 任务终结后的补偿宽限期，防止终态更新与消息落库瞬间产生时间窗竞态。 |
| `LeaseDuration` | `30s` | 对账或补偿协程领取单条记录的 `lease_until` 互斥租约时长。 |
| `PendingStaleDuration` | `60s` | `PENDING` 记录超过该时长仍未收口（如进程崩溃）则被纳入对账扫描。 |
| `ReconcileBackoff` | `5s` | 对账未确认或补偿临时失败时的下次重试退避间隔。 |
| `MaxAttempts` | `5` | 单条记录对账或补偿最大尝试次数，耗尽后自动置为 `MANUAL` 交人工核查。 |
| `BatchSize` | `50` | 单次巡检批量扫描上限。 |
| `TaskRetentionDays` / `OperationRetentionDays` | `30` / `30` | 已终结任务头与操作日志的默认保留天数。 |

---

## 6. P0：跨语言 WAL 预写日志与幂等准入

### 6.1 工具副作用分级矩阵

只读工具（`search_knowledge`、`inspect_attachment`、`query_work_orders`）零额外 DB 写入，不进 `agent_operation`；所有写工具在 `backend-go/internal/grpcserver/tool_server.go` 入口执行严格分级：

| Python 工具名 / Go RPC | `operation_kind` | `side_effect_level` | `arguments_summary` 脱敏格式 | `external_ref` 回填值 |
| :--- | :--- | :--- | :--- | :--- |
| `create_work_order` (`bug.general` 无 `work_order_id`) | `WORK_ORDER_CREATE` | **`REVERSIBLE`** | `scene=bug.general update=false` | 新建 `work_order_id` |
| `create_work_order` (`bug.general` 含 `work_order_id`) | `WORK_ORDER_UPDATE` | `IRREVERSIBLE` | `scene=bug.general update=true` | 目标 `work_order_id` |
| `create_work_order` (`invoice.*` 7 场景) | `WORK_ORDER_CREATE` | `IRREVERSIBLE` | `scene=invoice.xxx update=false` | 新建 `work_order_id` |
| `cancel_work_order` | `WORK_ORDER_CANCEL` | `IRREVERSIBLE` | `workOrderId=123 ticketNo=WO...` | 目标 `work_order_id` |
| `transfer_to_human` (`RequestHumanHandoff`) | `HUMAN_HANDOFF` | `IRREVERSIBLE` | `handoff conversation=conv_xxx` | `conversation_id` |

> **安全铁律**：WAL 写入不能包裹在业务长事务内部！`ToolServer` 遵循「先独立单行 `INSERT PENDING` -> 执行 `ticketSvc` / `handoffPort` 自身业务事务 -> 独立单行 `UPDATE SUCCESS / FAILED / UNKNOWN`」三段式边界。

### 6.2 `BeginOperation` 状态机准入判定

当 `BeginOperation` 插入 `operation_id` 命中唯一索引冲突时，自动读取存量 WAL 行并按状态返回 `OperationAdmission`：

| 存量 WAL `status` | 准入决策 (`Decision`) | `ToolServer` 行为 |
| :--- | :--- | :--- |
| 无存量记录 | `EXECUTE` | 已插入 `PENDING` 行，放行执行底层业务服务。 |
| `SUCCESS` | `REPLAY` | **拦截执行**，直接反序列化 `result_observation` 幂等重放上次成功的 `WorkOrderToolResponse` / `HumanHandoffToolResponse`。 |
| `FAILED` (`Retryable=false`) | `REPLAY` | 业务校验失败（如缺必填字段、短窗重复），直接重放缓存的失败响应。 |
| `FAILED` (`Retryable=true`) | `EXECUTE` | CAS 更新 `status = PENDING, attempts = attempts + 1` 成功后放行重试。 |
| `PENDING` / `UNKNOWN` / `MANUAL` / `ABANDONED` | `PENDING_RECONCILE` | **严禁并发重入**，返回 `OPERATION_PENDING_RECONCILE` 提示同一操作正在执行或待对账核实。 |

---

## 7. P1：未决操作自动对账与三重防重

### 7.1 `ReconcileDueOperations` 对账规则

内置定时处理器 `agent_operation_reconcile`（默认 Cron `*/1 * * * *`）扫描到期的 `UNKNOWN` 记录以及创建时间超过 `PendingStaleDuration (60s)` 的滞留 `PENDING` 记录，通过 CAS 写入 `lease_until` 抢占租约后执行只读反查（`reconcileSingle`）：

1. **`WORK_ORDER_CREATE`（建单对账）**：
   - 优先按 `external_ref`（若已存在）或按 `(business_key, customer_id, source_message_id, scene_code)` 调用 `ticketSvc.FindForReconcileByKey` 查询 `work_order` 表；
   - **查到真实工单**：回填 `status = "SUCCESS"`、`result_status = "CREATED"`、`external_ref = workOrderId`，并立即调用 `decideCompensationAfterReconcile`（若所属 `agent_task` 早已失败未展示且过宽限期，无缝补标 `compensation_status = "PENDING"` 或 `"MANUAL"`，避免漏补偿）；
   - **未查到且所属 `agent_task` 已终结**：确认当时事务已回滚未落库，标记 `status = "FAILED"`（`WORK_ORDER_NOT_LANDED`）；
   - **未查到且任务仍在运行**：保持 `UNKNOWN` 退避等待下次核实。
2. **`WORK_ORDER_CANCEL`（取消对账）**：
   - 按 `work_order_id` 查询工单当前状态：若已为 `CANCELLED` 则回填 `SUCCESS`；若不为 `CANCELLED` 且任务已终结则标记 `FAILED`（`CANCEL_NOT_APPLIED`）。
3. **`HUMAN_HANDOFF`（转人工对账）**：
   - 查询 `im_session` 表该大会话下最新 `OPEN` 小会话：若 `mode` 已处于 `QUEUEING` 或 `HUMAN_AGENT` 则回填 `SUCCESS`；若任务已终结仍未切换则标记 `FAILED`。
4. **耗尽兜底**：任何未决操作尝试满 `MaxAttempts (5)` 次仍无法确认，自动置为 `status = "MANUAL"`（`RECONCILE_EXHAUSTED`）。

### 7.2 为什么需要三重幂等防线协同

由于大模型在下一轮 ReAct 规划重新发起工具调用时会生成全新的 `tool_call_id`（从而产生新的 `operation_id`），仅靠 WAL 重放不足以拦截跨步重复建单。OmniDesk 通过三重防线形成严密闭环：

1. **`agent_operation.operation_id`**：拦截同一步网络层的重复 RPC 调用；
2. **`work_order.idempotency_key`（`generationId:sceneCode`）**：拦截同一轮生成中模型跨步重复调用同一场景建单；
3. **`work_order.biz_dedup_hash`（10 分钟窗口）**：拦截跨多轮对话客户重复提交相同内容的活跃工单。

---

## 8. P2：孤儿副作用自动补偿与 `user_visible` 竞态防护

### 8.1 专用系统级回滚方法 `CancelForAgentRollback`

在 `backend-go/internal/service/ticket/service.go` 中独立实现系统级回滚取消，与客户主动取消严格隔离：

- 仅允许撤销 `scene_code == "bug.general"` 且归属对应 `customer_id` 的工单；
- 若工单已处于 `CANCELLED` 状态，幂等返回成功；若已被坐席处理至 `COMPLETED` / `CLOSED` 终态，返回 `CLOSED`（补偿器随即转标 `MANUAL`，绝不强行篡改已结案工单）；
- 状态更新为 `CANCELLED`，`cancel_reason` 写入 `"agent_rollback"`，同时在 `work_order_event` 中写入 `event_type = "CANCELLED"`、`actor_type = "SYSTEM"`、`actor_id = "agent_rollback"` 及包含 `taskId` 的审计备注。

### 8.2 零误伤竞态防护（`CompensationGrace` + `MarkUserVisible`）

为彻底杜绝“客户刚刚看到建单成功卡片，后台补偿任务却把工单取消了”的竞态事故，系统设置双重安全栅栏：

1. **落库同事务置可见**：`eventbus/ai_handler.go` 的 `persistAgentOutcome` 在写入 AI `im_message` 的同一数据库事务中将 `agent_task.user_visible` 更新为 `1`；`agentgov.Service.MarkUserVisible` 还会同事务将该任务下任何处于 `PENDING` 的待补偿项强制扭转为 `MANUAL`（`error_code = "USER_VISIBLE"`）。
2. **宽限期后置扫描 + 执行前二次复核**：定时任务 `agent_operation_compensate`（默认 Cron `*/1 * * * *`）仅扫描 `status IN ('FAILED', 'ABANDONED')` 且 `user_visible = 0` 且 `finished_at <= now - CompensationGrace (10s)` 的任务；在真正调用 `CancelForAgentRollback` 前还会再次查询 `agent_task.user_visible`，一旦发现变为 `1` 立即中止回滚并转标 `MANUAL`。

### 8.3 补偿入队分类矩阵

| `operation_kind` | `side_effect_level` | WAL `status` | 补偿目标状态 (`compensation_status`) | 处置说明 |
| :--- | :--- | :--- | :--- | :--- |
| `WORK_ORDER_CREATE` (`bug.general`) | `REVERSIBLE` | `SUCCESS` | **`PENDING` -> `COMPENSATED`** | 按 `created_at DESC, id DESC` 逆序自动调用 `CancelForAgentRollback` 撤销孤儿工单。 |
| `WORK_ORDER_CREATE` (`invoice.*`) | `IRREVERSIBLE` | `SUCCESS` | `MANUAL` | 发票申请不自动撤销，保留给坐席人工核实。 |
| `WORK_ORDER_UPDATE` (`bug.general`) | `IRREVERSIBLE` | `SUCCESS` | `MANUAL` | 增量修改过存量工单，不能粗暴整单取消，标人工核查。 |
| `WORK_ORDER_CANCEL` / `HUMAN_HANDOFF` | `IRREVERSIBLE` | `SUCCESS` | `MANUAL` | 取消与转人工动作不可逆，留存审计记录。 |
| 任意类型 | 任意 | `FAILED` | `NONE` | 未产生实际业务副作用，无需补偿。 |

### 8.4 过期日志分批清理（`agent_data_retention`）

内置定时处理器 `agent_data_retention`（默认 Cron `30 3 * * *`）每日凌晨调用 `CleanupExpired`，按每批 `500` 条（单次最多 10 批，避免大事务锁表）清理超过保留期（默认 30 天）且已不处于 `RUNNING` / `PENDING` / `UNKNOWN` / `COMPENSATING` 活跃态的 `agent_task` 与 `agent_operation` 历史记录。

---

## 9. P3：管理后台只读审计接口

`backend-go/internal/handler/agent/handler.go` 在 `/api/admin/agent` 路由组下暴露经 `middleware.AdminAuth` 保护的只读审计接口：

| 方法与路径 | 查询参数 | 响应结构与脱敏约束 |
| :--- | :--- | :--- |
| `GET /api/admin/agent/tasks` | `sessionId`、`pageNum`(默认1)、`pageSize`(默认20) | 按创建时间倒序返回指定小会话下的 `[]AdminTaskDetailResponse` 列表。 |
| `GET /api/admin/agent/tasks/:taskId` | 路径参数 `:taskId` | 返回单个 `AdminTaskDetailResponse` 及按 `step_no ASC, id ASC` 排序的 `operations` 列表（仅透出 `operationId`、`toolName`、`operationKind`、`sideEffectLevel`、`status`、`resultStatus`、`externalRef`、`errorCode`、`compensationStatus`、`attempts`、`createdAt`，**不向前端暴露原始参数与内部缓存全文**）。 |

---

## 10. 自动化验证命令

在仓库根目录或 `backend-go` / `ai-python` 目录下可执行完整回归验证：

```bash
# 1. 运行 Go Agent 治理模块（WAL 准入、未决对账、孤儿补偿、竞态防护、保留期清理）与 Tool gRPC 服务单测（开启 -race 竞态检测）
cd backend-go && go test -v -race ./internal/service/agentgov/... ./internal/grpcserver/... ./internal/handler/agent/...

# 2. 运行 Python 工具客户端超时安全降级（UNKNOWN_RESULT）与串行写工具编排单测
cd ai-python && uv run pytest

# 3. 一键全栈回归
make test
```
