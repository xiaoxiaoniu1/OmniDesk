# OmniDesk

基于 **Go + Python 异构微服务架构** 的全栈智能客服与知识问答系统，覆盖实时 IM 长连接网关、Transactional Outbox + Kafka 事件总线、进程内无锁 FAQ 倒排检索、LangGraph 多步 Agent 编排、PGVector 稠密+稀疏混合检索、工单状态机与 RAGAS 可观测评测全链路。

## 系统架构

```mermaid
flowchart LR
    subgraph Clients["双端前端 (React 19 + TypeScript)"]
        C_API["客户会话端 (:5173)\nChatUI"]
        C_ADM["坐席与运营后台 (:8000)\nAnt Design Pro / X"]
    end

    subgraph GoBackend["Go 核心业务与实时网关 (backend-go)"]
        G_HTTP["Gin HTTP API (:8091)\n双端鉴权 / 会话 / 工单 / 运营管理"]
        G_WS["WebSocket 网关 (:8092)\n读写双协程 / seq 保序 / 断线补拉"]
        G_FAQ["FAQ 检索内核\nSmartCN HHMM + Bleve BM25 + singleflight"]
        G_BUS["Outbox Relay & Kafka 消费组\n实时帧投递 / 坐席分配 / 副作用对账 / Cron"]
        G_TOOL["BusinessTool gRPC (:50052)\n幂等工单读写 & 会话转人工"]
    end

    subgraph PyEngine["Python AI 与知识评测服务"]
        P_AI["ai-python (:50051 gRPC)\n原生 LangGraph 编排 + PGVector 混合检索 + RAGAS"]
        P_MOD["tools/rag-models (:18080)\nBGE-M3 (Dense+Sparse) / Reranker / BERT"]
    end

    subgraph Infra["数据与消息基础设施"]
        MQ[["Kafka 4.2 (KRaft)\nomnidesk.im.realtime / omnidesk.ai.reply"]]
        MY[("MySQL 8.0 (:13306)\n31 张核心业务表")]
        RD[("Redis 6.2 (:16379)\n令牌 / 路由租约 / Lua 锁 / ZSet 热词")]
        PG[("PostgreSQL 16 + pgvector (:15432)\n父子切片 + 1024维向量 + 稀疏倒排表")]
    end

    C_API & C_ADM <-->|"REST + HttpOnly Cookie"| G_HTTP
    C_API & C_ADM <-->|"WebSocket JSON 信封"| G_WS
    G_HTTP --> G_FAQ
    G_HTTP & G_WS & G_BUS & G_TOOL <--> MY
    G_HTTP & G_WS & G_FAQ & G_BUS <--> RD
    G_BUS <--> MQ
    G_BUS <-->|"gRPC Server-Streaming\n(流式思考+正文 & Context 级联取消)"| P_AI
    G_HTTP -->|"gRPC Unary (知识同步 / 评测跑批)"| P_AI
    P_AI -->|"gRPC Unary (携带 operation_id)"| G_TOOL
    P_AI <--> PG
    P_AI & G_FAQ -->|"HTTP Embedding / Rerank"| P_MOD
```

## 核心工程特性

- **高并发 IM 实时网关（Go）**：独立监听 `:8092`，握手前一次性 Ticket 原子核销；单连接读写分离双 Goroutine + 有界发送缓冲防慢连接阻塞；32 分片连接注册表配合 Redis 在线路由租约，支持多端重连按 `seq` 无缝补拉。
- **Transactional Outbox + Kafka 最终一致性与零延迟追问接力（Go）**：消息落库与 `im_outbox` 同事务提交，经内存通道即时唤醒 + 租约轮询投递至 Kafka（`omnidesk.im.realtime` / `omnidesk.ai.reply`，未开 Kafka 时自动无缝降级为进程内协程分发）；AI 回复消费侧采用带 Watchdog 自动续期与 `Lost()` 通道感知的 Redis 分布式锁，支持用户连发追问消息/附件自动合并与流式抢占后的持锁零延迟原地接力（Relay）。
- **零锁热切换 FAQ 双缓存引擎（Go）**：内置纯 Go 无 CGO 的 `SmartCN` 隐马尔可夫（HHMM）中文智能分词器与 `Bleve` 多字段加权 Okapi BM25 构建不可变内存快照，通过 `atomic.Pointer` 实现零锁并发读与后台无感热更新；前置本地过期 LRU + Redis 正负缓存 + `singleflight` 防缓存击穿 + ZSet 热点混排（飞书盲测集直答命中率 `94.1%`、Top-3 桥接召回率 `100%`）。
- **跨语言流式推理、知识库 ETag 乐观锁备份与级联取消（Go <-> Python gRPC）**：通过 Protobuf 定义 `StreamAgentReply` 服务端流式 RPC，实时转发大模型深度思考（`reasoning`）与增量正文（`ai.message.delta`），客户端断线或抢占通过 `ctx.Done()` 沿 HTTP/2 流级联中止 Python 推理协程；知识库文档编辑通过 Watchdog 写锁 + 七牛标准 `ETag` 乐观并发校验（CAS）+ `.history/` 自动备份防止多人编辑踩踏。
- **原生 LangGraph 状态图、多模态工单粘性路由与副作用 WAL 治理**：Python 侧执行「规则 -> BERT -> 轻量 LLM」三级意图路由、多轮工单草稿期纯图片/视频粘性路由（`WO_MEDIA_STICKY`）、上下文预算压缩、多模态视觉摘要与 ReAct 工具循环；所有写操作回调 Go 内部 gRPC 并写入 `agent_operation` WAL，若模型断流或超时未对用户可见，Go 后台补偿协程自动回滚孤儿工单。
- **可拔插 AI 引擎端口（`AiEnginePort`）**：Go 业务层通过 `internal/port.AiEnginePort` 接口隔离 AI 实现，既支持当前跨语言 Python `LangGraph` 微服务，也支持后续零侵入替换为纯 Go 原生编排实现。

## 目录结构

```text
OmniDesk/
├── proto/omnidesk/            # Go <-> Python 跨语言 Protobuf / gRPC 协议契约
├── backend-go/                # Go 核心后端服务（Gin + GORM + go-redis + WebSocket + Bleve + Kafka + gRPC）
│   ├── cmd/server/            # 服务端启动入口与优雅停机
│   ├── api/gen/               # 生成的 Go gRPC 代码
│   ├── configs/               # 默认运行配置 config.yaml
│   └── internal/              # 核心领域模块（app, port, adapter, ws, eventbus, faqengine, service, handler）
├── ai-python/                 # Python AI 引擎服务（gRPC :50051，LangGraph + PGVector 混合检索 + RAGAS 0.4.4）
│   ├── app/                   # agent 状态图、rag 混合检索、eval 评测执行器与 gRPC Servicer
│   └── tests/                 # pytest 自动化测试集
├── frontend/
│   ├── api/                   # 客户会话端（React 19 + TypeScript + Vite + ChatUI）
│   └── admin/                 # 坐席工作台与运营后台（Ant Design Pro + Ant Design X）
├── tools/
│   ├── rag-models/            # 本地模型推理服务（FastAPI :18080，BGE-M3 + BGE-Reranker + Intent BERT）
│   ├── im/                    # IM 调试脚本
│   └── feishu-export/         # 知识库文档抓取与清洗工具
├── devops/                    # Docker Compose 与 MySQL / Redis / PostgreSQL(pgvector) / Kafka 配置
├── docs/                      # 模块设计文档与默认评测基准集
└── Makefile                   # 常用构建、协议生成、启动与测试快捷命令
```

## 技术栈与默认端口

| 服务 / 组件 | 技术选型 | 默认端口 | 说明 |
| --- | --- | --- | --- |
| Go HTTP API | Go 1.24, Gin, GORM, Viper, Zap | `8091` | 客户端与管理后台 REST 接口 |
| Go WebSocket 网关 | `gorilla/websocket`, `go-redis/v9` | `8092` | `/ws/im` 实时聊天与流式增量推送 |
| Go 内部工具 RPC | `google.golang.org/grpc` | `50052` | 供 Python Agent 幂等回调工单与转人工 |
| Python AI 引擎 | Python 3.11+, `grpc.aio`, `langgraph`, `psycopg3`, `ragas` | `50051` | Agent 编排、PGVector 混合检索与评测算分 |
| 本地模型推理 | FastAPI, PyTorch, FlagEmbedding | `18080` | 可选本地 `BAAI/bge-m3` 与 `bge-reranker-v2-m3` |
| 客户端前端 | React 19, TypeScript, ChatUI | `5173` | 客户在线咨询页面 |
| 坐席管理后台 | React 19, Ant Design Pro, Ant Design X | `8000` | 坐席接待、工单、FAQ、知识库与评测大盘 |
| MySQL / Redis / PGVector / Kafka | Docker Compose | `13306` / `16379` / `15432` / `9092` | 业务主库、缓存路由、向量库与事件总线 |

## 快速开始

### 1. 环境要求
- Go 1.24+
- Python 3.11+ 与 [`uv`](https://docs.astral.sh/uv/)
- Node.js 22+
- Docker & Docker Compose

### 2. 启动基础中间件

```bash
make run-infra
# 等价于：cd devops && docker compose up -d mysql redis pgvector kafka
```

> 如需启动本地 BGE 向量与重排推理服务，可在 `devops/` 下运行 `docker compose --profile rag-models up -d`，或在宿主机进入 `tools/rag-models` 使用 `uv` 启动以利用 Apple Silicon MPS 加速。

### 3. 配置模型密钥

```bash
cp .env.example .env
```

编辑 `.env` 填写主对话模型 `LLM_BASE_URL` / `LLM_MODEL` / `LLM_API_KEY`（必填），以及按需配置多模态视觉模型 `VISION_LLM_*`、RAGAS 裁判模型 `RAGAS_JUDGE_*` 和七牛云对象存储 `QINIU_KODO_*`。

### 4. 启动 Python AI 引擎与 Go 核心后端

分别打开两个终端在项目根目录执行：

```bash
# 终端 1：启动 Python AI 引擎 (:50051)
cd ai-python && uv sync && uv run python -m app.main

# 终端 2：启动 Go 核心后端 (:8091 HTTP / :8092 WS / :50052 Tool gRPC)
cd backend-go && go run ./cmd/server
```

### 5. 启动双端前端

```bash
# 终端 3：客户会话端 (http://localhost:5173)
cd frontend/api && npm install && npm run dev

# 终端 4：坐席与管理后台 (http://localhost:8000，联调真实后端请用 start:no-mock)
cd frontend/admin && npm install && npm run start:no-mock
```

## 运行自动化测试

```bash
# 一键运行 Go (-race 竞态检测) + Python 全量单元测试
make test
```
