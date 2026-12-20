# 代码与架构规范（Go + Python 异构微服务）

修改或扩展本仓库代码前请先阅读本规范，严格遵循既定的服务边界与目录分层。

## 1. 服务职责边界

OmniDesk 后端采用 **`Go（核心业务与实时网关） + Python（AI 编排、向量检索与评测）`** 双栈协同架构：

- **`backend-go/`（Go 1.24+，唯一业务写库事实源）**：
  - 独占客户端连接入口：HTTP REST 服务（`:8091`）与独立 WebSocket 实时网关（`:8092`）。
  - 独占 MySQL 31 张核心业务表的写事务（用户与坐席鉴权、会话与 `seq` 连续消息序号、Transactional Outbox、工单 8 场景乐观锁状态机、`agent_task`/`agent_operation` 副作用 WAL 与补偿、动态 Cron 调度）。
  - 承载进程内高频 FAQ 检索内核（纯 Go `SmartCN` HHMM 中文分词 + `Bleve` BM25 + `atomic.Pointer` 无锁快照热切换 + `singleflight` + 二级缓存）。
  - 暴露内部 `BusinessToolService` gRPC 服务（`:50052`），供 Python Agent 携带幂等 `operation_id` 回调建单、撤单、查单与转人工。
- **`ai-python/`（Python 3.11+，无状态/轻状态 AI 引擎）**：
  - 暴露 `AiEngineService` 异步 gRPC 服务（`:50051`），支持 `StreamAgentReply` 服务端流式推送思考（`reasoning`）与回答分片（`text`）及 `Context` 级联取消。
  - 基于原生 `langgraph` 实现三级意图路由、多轮上下文预算折叠、多模态视觉子 Agent 与 ReAct 工具编排。
  - 直连独立 PostgreSQL + `pgvector` 向量库完成父子切片、1024 维稠密向量 + 稀疏倒排内积混合召回与重排。
  - 集成 `RAGAS 0.4.4` 完成 5 项评测指标异步打分与白盒审计。
  - **严禁**在 `ai-python` 中直连 MySQL 修改会话或工单表，所有业务副作用必须经由 `BusinessToolService` gRPC 回调 Go 执行。
- **`tools/rag-models/`（独立算力推理进程，`:18080`）**：
  - 托管本地 PyTorch / MPS / CUDA 模型（`BAAI/bge-m3`、`BAAI/bge-reranker-v2-m3`、微调意图 BERT），与异步 I/O 进程物理隔离。
- **`proto/`（跨语言契约单一来源）**：
  - 所有 Go <-> Python 通信协议统一在 `proto/omnidesk/` 下定义，通过 `make proto` 同步生成双端代码，禁止手改生成目录下的 `*.pb.go` 或 `*_pb2*.py`。

## 2. Go 后端分层规范（`backend-go/`）

```text
backend-go/
├── cmd/server/              进程启动与优雅停机，不做业务逻辑
├── api/gen/                 protoc 生成的 gRPC/Protobuf 桩代码
├── configs/                 默认 YAML 配置（结合根目录 .env 覆盖）
└── internal/
    ├── app/                 依赖组装与全量路由挂载
    ├── config/              Viper 配置结构与默认值填充
    ├── port/                跨模块解耦接口（如 AiEnginePort、RealtimePort、FAQPort）
    ├── adapter/pygrpc/      外部能力适配器（路线 A: Python gRPC；后续路线 B 可并列新增原生 Go 适配器）
    ├── middleware/          TraceID、Panic 恢复、CORS、Admin/Customer 双端 Bearer 鉴权中间件
    ├── model/               与 devops/mysql/sql/final.sql 一一对应的 GORM 表模型
    ├── faqengine/           SmartCN HHMM 纯 Go 中文分词、Bleve 内存索引快照与 Okapi BM25 评分算法
    ├── ws/                  WebSocket 握手验票、读写双协程连接、分片注册表与 Redis 路由租约
    ├── eventbus/            Transactional Outbox 租约领取 + Kafka 生产/消费组 + 连续追问合并与即时接力
    ├── grpcserver/          内部 BusinessToolService gRPC 服务端实现
    ├── service/<domain>/    核心领域业务与事务控制（禁止接收 gin.Context 或 http.Request）
    ├── handler/<domain>/    Gin HTTP 控制器（参数校验、Cookie 读写、调用 service、输出统一 Response）
    └── pkg/                 无业务状态的基础设施工具（errcode、response、ids、logger、kodo、redislock）
```

### 关键工程约束
1. **统一响应与状态码**：
   - 所有 HTTP 接口统一通过 `response.OK(c, data)` / `response.Fail(c, err)` 返回 `{ "code": "0000", "msg": "...", "data": ... }`。
   - 未登录或短令牌失效必须返回 **HTTP 401**（业务码 `B0002`），无权限必须返回 **HTTP 403**（业务码 `B0004`），参数与业务校验问题返回 HTTP 200 + `B0001`。
2. **数据库与可空唯一键**：
   - 表结构唯一维护在 `devops/mysql/sql/final.sql` 与 `devops/postgres/init/01-rag-pgvector.sql`，修改表结构直接更新对应 `CREATE TABLE`。
   - MySQL 中带唯一索引的可空列（如 `client_msg_id`、`source_generation_id`、`source_faq_id`）在 GORM 模型中必须使用指针 `*string`，缺省写入 `NULL`，严禁写入空字符串。
3. **Redis 字符串兼容**：
   - 会话令牌、WS 票据、在线路由租约与分布式锁统一使用纯字符串存储，修改键值用 Lua 脚本保证原子性。
4. **安全日志脱敏**：
   - 使用 `logger.L()`（`zap`）输出结构化日志。**严禁**记录明文验证码、Token、WS Ticket、API Key、消息正文或完整邮箱（使用 `logger.MaskEmail` / `logger.MaskUsername`）。

## 3. 前端样式规范

- `frontend/api`（客户会话端）仅使用 `@chatui/core` 自带组件与样式（登录页独立样式仅放在 `login-panel.css`）。
- `frontend/admin`（坐席管理后台）仅使用 `@ant-design/pro-components`、`@ant-design/x` 与 `antd` 自带组件 props 和主题 token，不写全局覆盖样式。
