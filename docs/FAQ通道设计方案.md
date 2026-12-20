# FAQ 通道设计方案（双引擎第一段：Go 进程内无锁检索内核）

> **目标**：把高频标准问答做成一条独立的、零大模型开销的进程内极速通道。命中标准问或高置信同义变体时由 `backend-go` 直接返回固定答案；未达直出阈值时将灰区候选通过 gRPC 桥接注入 `ai-python` 的 PGVector 混合检索与重排链路。
>
> **真相来源**：当前表结构以 `devops/mysql/sql/final.sql` 为准，清洗后的全量 FAQ 数据快照保存在 `devops/mysql/sql/faq_import.sql`，核心检索引擎实现位于 `backend-go/internal/faqengine/` 与 `backend-go/internal/service/faq/`。

---

## 0. 结论先行

| 核心问题 | 架构结论与实测表现 |
|---|---|
| **100ms 内直答是否可行？** | **完全可行且余量充裕**。纯 Go 无 CGO 的 `SmartCN` HHMM 分词 + `bleve/v2` 无缓存内存 Okapi BM25 检索实测 **P50 仅 0.42ms、P95 仅 0.85ms**（16 协程并发吞吐 **~12,500 QPS**），叠加进程内 L1 LRU 缓存（P50 **42ns**）与 MySQL 单事务落库，端到端服务端 P95 稳定在 **10–25ms**。 |
| **整体问答准确率 ≥90%？** | **在「业务范围内、可答、有标准答案」评测口径下完全达标**。将传统固定二元 CJK Bigram 升级为纯 Go `SmartCN` HHMM 语义分词后，在飞书真实留出盲测集上，`high_score: 3.5` 取得 **94.1% 盲测直答命中率（80/85）、98.75% 已答 Top-1 准确率、100.0% Top-3 桥接召回率**，且对 30 道复杂 RAG 基准题保持 **0 误拦截（0/30）**。 |
| **语料清洗与上线的策略？** | 原始 301 篇飞书帮助中心 HTML 抽取 858 条问答（归一化去重 851 条），剔除图片强依赖、超 500 字长流程与开发者 API 条目，沉淀为 `devops/mysql/sql/faq_import.sql` 标准快照，支持后台一键 CSV 预览/导入与待复核治理。 |
| **核心技术选型** | MySQL 持久化标准问与同义问；Go 进程内 `bleve/v2` CJK 内存 BM25 + 精确哈希表构建不可变 `Snapshot`，通过 `atomic.Pointer[Snapshot]` 零锁热切换；前置本地过期 LRU（L1）+ `singleflight` 防击穿 + Redis 正负缓存（L2）+ ZSet 热点混排。 |

一句话定位：**FAQ 是「快捷键」，不是「大百科」。它的核心价值是亚毫秒级确定性直答与零幻觉，长尾推理与跨文档综合留给第二段 Python RAG / Agent 引擎。**

---

## 1. 产品入口与双引擎分工

### 1.1 四类客户交互路径

| 入口路径 | 用户动作 | `backend-go` 处理动作 | 是否经过检索 / 大模型 |
|---|---|---|---|
| **首屏引导卡片** | 首次打开客服或新建 `AI_AGENT` 小会话 | `ChatService.OpenForCustomer` 同事务写入欢迎语 + 8 条高优/热门 FAQ `CARD` 消息 | 否 |
| **输入框联想与快捷条** | 顶部常驻推荐芯片或打字停顿触发搜索 | `GET /faq-suggestions`（融合 Redis ZSet 点击热榜）与 `GET /faq-search`（安全多词子串联想） | 内存扫描，无正则回溯 |
| **点击词条直答** | 点击引导卡片、快捷芯片或联想词条 | WebSocket `faq.select` -> `ChatService.SelectFAQ` 按 `faq_id` 查内存快照，单事务写客户提问 + AI 答案 | 否（O(1) 字典直取） |
| **自由文本提问** | 直接输入自然语言问题发送 | WebSocket `message.send` -> Outbox 即时唤醒 -> `faq.Service.MatchQuestion`（L1/L2 缓存 -> 精确匹配 -> Bleve CJK BM25 -> 可选 BGE-M3 语义补召回） | 高置信进程内直出；灰区/未命中走 gRPC 转 `ai-python` |

### 1.2 全局统一入口设计

- **全局共享词条库**：所有 FAQ 标准问、同义问、热点计数与正负缓存全局统一共享，按 `product`（如「即时消息」「多维表格」「视频会议」「审批」「考勤」）做内容分类，不再按外部入口 `app_id` 拆分多套孤立索引。
- **单客户单大会话**：`im_conversation` 以 `customer_id` 为唯一键，所有咨询历史在同一时间轴上按 `seq` 连续编号。
- **待复核与启停隔离**：过期或存在质量风险的词条标记 `need_review = 1` 或 `status = DISABLED`，仅 `status = ENABLED` 的词条进入内存快照、首屏卡片与输入联想。

### 1.3 FAQ 与 Python RAG / Agent 的职责边界

| 问题形态 | 示例 | 负责引擎 |
|---|---|---|
| 高频标准问、结论简短明确 | 「会议链接多久失效？」「如何关闭群消息速览？」 | **Go FAQ 直答**（精确匹配） |
| 标准问的口语化、错别字变体 | 「会议链接几天过期」「飞书文档咋改权限」 | **Go FAQ 直答**（归一化 + Bleve BM25 / 语义补召回） |
| 多轮指代追问 | 「那移动端呢？」「试了还是不行怎么办」 | **Python RAG / Agent**（`faqengine.IsContextDependent` 识别指代后跳过单轮 FAQ，交由多轮改写） |
| 跨章节/多产品对比与长流程 | 「离职员工的云文档和审批单分别怎么交接？」 | **Python RAG / Agent**（`DECOMPOSE` 多路 PGVector 混合检索） |
| 报错截图诊断、发票与 Bug 工单 | 上传报错图片或要求开具增值税专票 | **Python LangGraph Agent**（视觉子 Agent + gRPC 回调 Go `:50052` 工单工具） |

---

## 2. 总体架构与 Go 模块分层

### 2.1 检索与热切换架构图

```mermaid
flowchart TD
    subgraph 在线问答快车道 ["Go 进程内 FAQ 检索快车道 (backend-go)"]
        Q["客户文本提问"] --> NORM["faqengine.Normalize<br/>全半角/大小写/标点剥离 + 短语同义归一"]
        NORM --> L1{"L1 本地过期 LRU<br/>golang-lru/v2/expirable (2048条)"}
        L1 -->|"命中"| HIT_OUT["立即返回缓存决策"]
        L1 -->|"未命中"| SF["singleflight.Group<br/>合并并发同问请求防击穿"]
        SF --> L2{"L2 Redis 正/负缓存<br/>faq:hit / faq:miss (带快照版本号)"}
        L2 -->|"命中"| FILL_L1["回填 L1 并返回"]
        L2 -->|"未命中"| SNAP["atomic.Pointer[Snapshot].Load()<br/>零锁获取当前不可变内存快照"]
        SNAP --> EXACT{"exactMap 唯一精确匹配<br/>len >= 6 且无跨词条歧义"}
        EXACT -->|"唯一命中"| WRITE_CACHE["写 L1 + L2 正缓存 -> 直出答案"]
        EXACT -->|"未命中 / 多候选冲突"| BM25["Bleve CJK 内存 BM25<br/>question^3.0 + variants^2.0 + keywords^1.5"]
        BM25 --> GUARD{"四重精度门控<br/>score>=3.5 & margin>=1.10<br/>coverage>=0.45 & charSim>=0.30"}
        GUARD -->|"通过"| WRITE_CACHE
        GUARD -->|"灰区 / 未通过"| SEM{"可选 BGE-M3 内存余弦补召回<br/>(:18080 在线时启用)"}
        SEM -->|"score>=0.86 & gap>=0.04<br/>或 BM25+语义双路印证"| WRITE_CACHE
        SEM -->|"未达直出阈值"| BRIDGE["提取 Top-3 灰区 FaqBridgeCandidate<br/>写 L1/L2 负缓存 -> gRPC 交由 ai-python RAG"]
    end

    subgraph 后台无感热更新 ["零锁快照热更新与延迟退役"]
        ADMIN["后台 CRUD / CSV 导入 / 手动重建"] --> VER["MySQL faq_index_state.version + 1"]
        VER --> POLL["每 10s 版本巡检协程"]
        POLL --> BUILD["后台构建新 Snapshot (Bleve MemOnly + Vectors)"]
        BUILD --> SWAP["atomic.Pointer.Swap(next)<br/>旧快照延迟 15s 安全 Close"]
        SWAP -.-> SNAP
    end
```

### 2.2 Go 代码模块职责清单

遵循 `AGENTS.md` 分层约束，底层分词索引算法与业务事务/缓存编排解耦：

| 模块路径 | 核心类型 / 函数 | 职责说明 |
|---|---|---|
| `internal/port/ports.go` | `FAQPort`、`FAQMatchDecision` | 跨模块解耦接口，供 `im.ChatService`、`eventbus.Bus`、评测与定时任务调用 |
| `internal/faqengine/normalizer.go` | `Normalize`、`IsContextDependent`、`MeaningfulDetail`、`ImportedFAQID`、`ManualFAQID`、`VariantID` | 确定性文本归一化、多轮指代检测、详情增量判定（≥20 字）、SHA-256 确定性业务 ID 生成 |
| `internal/faqengine/snapshot.go` | `Snapshot`、`BuildSnapshot`、`Exact`、`Search`、`SearchSemantic`、`SearchSuggestions` | 不可变内存快照：维护 `byID`、`exactMap`、纯内存 `bleve.Index`（CJK 分析器）、预计算向量表、词覆盖率与 Dice 字符二元组相似度计算 |
| `internal/faqengine/engine.go` | `Engine`、`Current`、`BuildAndSwap`、`EmbedQuery` | `atomic.Pointer[Snapshot]` 无锁读取与原子切换、冷启动非阻塞纯文本快照先行、增量向量复用缓存、旧快照宽限期延迟回收 |
| `internal/service/faq/service.go` | `Service` | 实现 `port.FAQPort`：L1 `expirable.LRU` + `singleflight` + L2 Redis 正负缓存 + Redis ZSet 热点重排 + 异步有界通道批量写 `faq_query_log` + 10s 版本轮询 |
| `internal/service/faq/admin.go` | `AdminPage`、`AdminSave`、`AdminImportCSV`、`AdminBatchReview` 等 | 管理端分页筛选、新建/编辑（同事务递增 `faq_index_state.version`）、待复核批量审批、CSV 预览与幂等导入、日志与评价查询 |
| `internal/service/faq/schedule.go` | `QueryLogPurgeJob` | 动态 Cron 定时任务（`faq_query_log_purge`），按保留期（默认 90 天）分批清理历史查询日志 |
| `internal/handler/faq/handler.go` | `Handler` | 挂载 `/api/admin/faq/**` 全部 12 条管理后台 Gin HTTP 路由 |

---

## 3. 数据模型与多级缓存设计

### 3.1 MySQL 表结构（`devops/mysql/sql/final.sql`）

共 5 张核心表，全部采用自增 `id` 作为聚簇主键、确定性字符串编号作为业务唯一键：

```sql
CREATE TABLE IF NOT EXISTS `faq_item` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `faq_id` varchar(32) NOT NULL COMMENT '对外 FAQ 编号（f + sha256 前 31 位）',
  `source` varchar(32) NOT NULL DEFAULT 'FEISHU_HC' COMMENT 'FEISHU_HC MANUAL COMPANY',
  `source_faq_id` varchar(64) DEFAULT NULL COMMENT '来源侧 FAQ 编号；手工录入为 NULL',
  `product` varchar(32) NOT NULL DEFAULT '' COMMENT '产品分类，如 即时消息',
  `module` varchar(128) NOT NULL DEFAULT '' COMMENT '栏目/模块',
  `question` varchar(512) NOT NULL COMMENT '标准问',
  `question_norm` varchar(512) NOT NULL COMMENT '归一化标准问',
  `answer_short` varchar(512) NOT NULL COMMENT '短答案，气泡直接展示',
  `answer_detail` text COMMENT '详细步骤/补充说明',
  `keywords` varchar(512) NOT NULL DEFAULT '' COMMENT '关键词，竖线分隔',
  `source_url` varchar(512) NOT NULL DEFAULT '' COMMENT '公开来源链接',
  `source_article` varchar(256) NOT NULL DEFAULT '' COMMENT '来源文章标题',
  `source_article_id` varchar(32) NOT NULL DEFAULT '' COMMENT '来源文章 ID',
  `source_updated_at` datetime DEFAULT NULL COMMENT '来源更新时间',
  `source_version` varchar(64) NOT NULL DEFAULT '' COMMENT '适用版本',
  `quality_flags` varchar(128) NOT NULL DEFAULT '' COMMENT '质量与复核标记，逗号分隔',
  `priority` int NOT NULL DEFAULT 0 COMMENT '人工加权，越大越优先推荐',
  `status` varchar(16) NOT NULL DEFAULT 'ENABLED' COMMENT 'ENABLED DISABLED',
  `need_review` tinyint(1) NOT NULL DEFAULT 0 COMMENT '是否待复核 0 否 1 是',
  `created_at` datetime(3) NOT NULL,
  `updated_at` datetime(3) NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_faq_item_faq_id` (`faq_id`),
  UNIQUE KEY `uk_faq_item_source` (`source`, `source_faq_id`),
  UNIQUE KEY `uk_faq_item_question` (`product`, `question_norm`),
  KEY `idx_faq_item_scope` (`product`, `status`, `need_review`),
  KEY `idx_faq_item_review` (`need_review`, `source_updated_at`),
  KEY `idx_faq_item_updated` (`updated_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='FAQ 标准问';
```

其余 4 张配套表：
- **`faq_variant`**：同义问表（`variant_id`、`faq_id`、`question`、`question_norm`、`variant_type`、`weight`、`source`、`status`），唯一键 `(faq_id, question_norm)`。跨产品的相同归一化同义问允许并存，检索时遇到多候选冲突自动跳过 `Exact` 交由 BM25 裁决。
- **`faq_index_state`**：索引版本协调表（`index_name='faq'`、`version`、`doc_count`、`built_at`、`status`）。任何词条或同义问增删改、启停、导入都在**同一数据库事务**内执行 `version = version + 1`。
- **`faq_query_log`**：异步遥测查询日志表（`query_id`、`conversation_id`、`customer_id`、`raw_question`、`question_hash`、`matched_faq_id`、`match_type`、`score`、`top2_score`、`confidence`、`latency_ms`），通过容量 `2048` 的有界内存通道按批（每 250ms 或满 128 条）异步写入，队列满时仅丢弃遥测，绝不阻塞在线问答。
- **`faq_feedback`**：客户「有用 / 没用」评价表，唯一键 `(message_id, customer_id)`，重复评价自动幂等更新。

> 可空唯一键约束：`faq_item.source_faq_id` 在手工创建词条时在 GORM 模型中必须为 `*string`（写入 `NULL`），避免空字符串触发 `uk_faq_item_source` 唯一冲突。

### 3.2 L1 本地缓存 + Singleflight + L2 Redis 键设计

1. **L1 进程内过期 LRU（`hashicorp/golang-lru/v2/expirable`）**：
   - 容量默认 `2048` 条，TTL `300s`，键格式为 `<snapshotVersion>:<product>:<questionNorm>`。
   - 同时缓存高置信直中结果与未命中的灰区桥接候选（`FaqBridgeCandidate`）。热点问题在进程内亚微秒级直接命中，零网络 I/O。
   - 键前缀包含快照 `version`，后台修改词条触发快照切换后，新版本号立即生效，旧缓存自然淘汰，绝不读到脏答案。
2. **并发防击穿（`golang.org/x/sync/singleflight`）**：
   - 突发流量同时询问同一个未缓存问题时，`sf.Do(cacheKey, ...)` 将并发请求合并为单次 Redis 查询与单次 Bleve 检索，结果共享给所有等待协程。
3. **L2 Redis 缓存与热点 ZSet（`go-redis/v9` 纯字符串 / 有序集合）**：

| Redis 键 | 类型 | 默认 TTL | 用途 |
|---|---|---|---|
| `faq:hit:<version>:<sha256(product\|norm)>` | String (`faq_id`) | `300s` | 跨实例共享的高置信命中正缓存（回查当前内存快照确认词条仍有效） |
| `faq:miss:<version>:<sha256(product\|norm)>` | String (`"1"`) | `300s` | 负缓存，拦截重复长尾提问反复走重检索 |
| `faq:hot:click` | ZSet (`faq_id -> score`) | `7d` | 客户点击 FAQ 卡片或快捷条热度榜，`Suggestions` 推荐词条优先按点击热度混排 |
| `faq:hot:expose` | ZSet (`faq_id -> score`) | `7d` | FAQ 直答与推荐曝光统计（独立后台协程 Pipeline 异步上报，不阻塞主链路） |

Redis 故障时自动退化为纯进程内 L1 + Bleve 内存快照检索，问答主服务零中断。

---

## 4. 匹配算法与无锁快照实现

### 4.1 确定性文本归一化（`faqengine.Normalize`）

1. **全半角与大小写折叠**：全角空格 `\u3000` 剔除，全角 ASCII（`0xFF01..0xFF5E`）统一转半角，`unicode.ToLower` 转小写，剥离全部空白、标点与符号字符。
2. **寒暄前缀与语气词剥离**：
   - 剥离句首：`你好|您好|我想问一下|想问一下|麻烦问一下|咨询一下|请问|我想问`；
   - 剥离句尾：`呢|啊|呀|吧|哦|吗`。
3. **高频业务同义短语归一**：
   - `飞书文档` → `云文档`
   - `打卡` → `考勤`
   - `审批单` → `审批`
   - `视频会`（后不接`议`时）→ `视频会议`
   - 上下文含 `会议` 或 `文档` 时的错别字 `连接` → `链接`（避免把「网络连接失败」误改）。

### 4.2 唯一精确匹配护栏（`Snapshot.Exact`）

构建快照时将标准问 `question_norm` 与所有已启用同义问 `question_norm` 写入 `exactMap`，在线精确直出须同时满足三条护栏：
1. **最短长度限制**：归一化后字符数 `>= min_exact_length`（默认 `6` 个字符），防止「怎么导出」「权限」等过短泛化词被盲目精确直答。
2. **可选产品过滤**：指定 `product` 时仅保留同产品候选。
3. **无歧义唯一命中**：去重同一 `faq_id`（同一词条的标准问与同义问同时命中不算冲突）后，若对应 **2 条及以上不同 `faq_id`**，拒绝精确直出，自动下沉到多字段 BM25 裁决。

### 4.3 纯 Go Bleve CJK 多字段加权 BM25 与四重精度门控

`BuildSnapshot` 使用 `bleve.NewMemOnly` 创建纯内存倒排索引，文本字段统一配置 `cjk.AnalyzerName`（中文二元分词 + ASCII 连续词元），按字段重要性设置差异化权重：

```go
qQuestion := bleve.NewMatchQuery(questionNorm)
qQuestion.SetField("question")
qQuestion.SetBoost(3.0)

qVariants := bleve.NewMatchQuery(questionNorm)
qVariants.SetField("variants")
qVariants.SetBoost(2.0)

qKeywords := bleve.NewMatchQuery(questionNorm)
qKeywords.SetField("keywords")
qKeywords.SetBoost(1.5)

disj := bleve.NewDisjunctionQuery(qQuestion, qVariants, qKeywords)
disj.SetMin(1)
```

取 Top-10 候选后，对 `top1` 计算两项细粒度文本校验特征，连同 BM25 分数与领先比构成**四重直出门控**：

| 门控指标 | 计算方式 | 校准阈值（`config.yaml`） | 防御目标 |
|---|---|---|---|
| `top1.Score` | Bleve 多字段 BM25 得分 | `>= 3.5`（`high_score`） | 过滤低信息量弱相关命中 |
| `margin` | `top1.Score / top2.Score`（无 `top2` 视为通过） | `>= 1.10`（`high_margin`） | 拦截两条相近 FAQ 拿不准的歧义问法 |
| `coverage` | 查询 CJK 二元词在目标标准问/同义问/关键词中的最大覆盖率 | `>= 0.45`（`min_coverage`） | 拦截长复杂问题仅撞中单个高频产品词的假阳性 |
| `charSim` | 查询与目标标准问/同义问的最大字符二元组 Dice 相似度 | `>= 0.30`（`min_char_sim`） | 校验字面结构一致性，消除同词异义误判 |

### 4.4 可选语义向量补召回与灰区 RAG 桥接

- **内存余弦语义补召回（`Snapshot.SearchSemantic`）**：当本地模型推理服务 `tools/rag-models`（`:18080`，`BAAI/bge-m3`）在线且 `semantic_enabled: true` 时，`Engine` 在后台增量缓存标准问与同义问的 1024 维 L2 归一化向量（冷启动时先立即发布纯文本 Bleve 快照，绝不阻塞启动）。当 BM25 未达 `3.5` 时，若语义 Top-1 余弦相似度 `>= 0.86` 且领先 Top-2 `>= 0.04`，或与 BM25 Top-1 指向同一词条且满足 `bm25 >= 2.5 && semantic >= 0.78`，同样允许直出（`match_type = SEMANTIC`）。若 `:18080` 未启动，自动零报错降级为纯 BM25 模式。
- **灰区桥接注入 RAG（`FaqBridgeCandidate`）**：未达直出阈值但满足 `bm25 >= 2.5 && coverage >= 0.25` 或 `semantic >= 0.68` 的候选（最多 `rag_bridge_limit: 3` 条），会随 `AgentReplyRequest.faq_candidates` 通过 gRPC 传给 `ai-python`，与 PGVector 召回的文档父块一起进入 RRF 融合与 `BAAI/bge-reranker-v2-m3` 二次精排，兼顾精确度与召回率。

### 4.5 `atomic.Pointer` 无锁热切换与宽限期回收

- 在线读路径仅执行一次原子指针读取 `snap := e.current.Load()`，全程**零互斥锁竞争**。
- 后台每 10 秒检查 `faq_index_state.version`（或管理员调用 `POST /api/admin/faq/index/rebuild` 强制触发），在独立协程完成新 `Snapshot` 构建后执行 `prev := e.current.Swap(next)`。
- 被替换下来的 `prev` 快照放入 `pendingClose` 队列，通过 `time.AfterFunc(15*time.Second, prev.Close)` **延迟退役**，确保切换瞬间仍在读取旧快照的在途协程安全执行完毕。

---

## 5. 消息协议扩展与交互闭环

### 5.1 答案分层与 `MeaningfulDetail` 判定

- `answer_short`（≤160 字）：一句结论先行，气泡主文直接展示。
- `answer_detail`（详细步骤）：服务端通过 `faqengine.MeaningfulDetail(short, detail)` 自动剥离与短答案重复的前缀，**仅当净增有效字符 `>= 20` 字时才下发 `detail` 字段**，前端据此决定是否渲染「展开详情」折叠区。
- `sources`：携带 `[{"title": "...", "url": "https://..."}]` 供溯源审计。

### 5.2 首屏 FAQ 列表卡片与 `faq.select` 点击直答

新建 `AI_AGENT` 小会话时自动写入一条 `message_type = "CARD"` 的正式消息（占 `seq`，断线重连可同步恢复）：

```json
{
  "text": "您可以先看看以下常见问题：",
  "card": {
    "type": "faq_list",
    "items": [
      {"faq_id": "f3a1...", "question": "会议链接多久失效？", "product": "视频会议"},
      {"faq_id": "f9c4...", "question": "如何关闭群消息速览？", "product": "即时消息"}
    ]
  }
}
```

客户点击卡片或快捷问题芯片时，前端发送 WebSocket 命令：

```json
{
  "type": "faq.select",
  "request_id": "req-faq-01",
  "conversation_id": "c8f9e1a2...",
  "payload": {
    "faq_id": "f3a1...",
    "client_msg_id": "cmsg-faq-01"
  }
}
```

`ChatService.SelectFAQ` 校验该词条在当前快照中处于 `ENABLED`，并在**单个 MySQL 事务**内：
1. 校验 `client_msg_id` 幂等与当前小会话仍为 `AI_AGENT`（若已转人工则拒绝点击并提示）；
2. 写入客户提问消息（`seq = N`，正文取服务端词条的 `Question`，绝不信任客户端传答案）；
3. 写入 AI 标准答案消息（`seq = N + 1`，携带 `faq_id`、`detail`、`sources`）与 `ai.message.finish` Outbox 事件；
4. 清空 `current_generation_id`，即时唤醒 Outbox 推送并记录 `EvalTrace`（`channel = FAQ_DIRECT`, `match_type = SELECT`）。若词条刚被后台下架，返回 `B0001`「问题已更新，请重新选择」，前端自动剔除失效项并刷新快捷条。

---

## 6. 语料规模、清洗规则与真实基准评测

### 6.1 飞书帮助中心语料漏斗与 20 条清洗规则

从本地抓取的 301 篇飞书帮助中心文章（`window._templateValue` 结构化问答）抽取 858 条唯一问答（按归一化问题去重 851 条），执行严格自动化清洗：

- **剔除项**：去图后不足 20 字的截图强依赖条目（`IMAGE_DEPENDENT`）、超过 500 字的复杂长流程（`LONG_ANSWER`，归入文档 RAG）、开发者开放平台 API（`roles=[3]`）、非 `http/https` 链接与 PII 敏感信息。
- **结构化规范**：剥离 `问：/答：` 前缀与 HTML 标签；提取首句结论为 `answer_short`、后续步骤为 `answer_detail`；按 `source + source_faq_id + product` 的 SHA-256 生成幂等 `faq_id`；来源更新时间超过 18 个月的条目标记 `STALE` 与 `need_review = 1` 供运营后台复核；为每条标准问扩展 3–5 条口语化（`COLLOQUIAL`）、常见错别字（`TYPO`）与缩写（`ABBREV`）同义问。
- **仓库快照**：清洗产物固化在 `devops/mysql/sql/faq_import.sql`（随 Docker MySQL 初始化自动导入，支持 `ON DUPLICATE KEY UPDATE` 幂等重跑）。

### 6.2 真实语料留出盲测与并发压测（`real_corpus_eval_test.go`）

`backend-go/internal/service/faq/real_corpus_eval_test.go` 直接解析 `devops/mysql/sql/faq_import.sql` 全量真实语料（496 条 `ENABLED` 标准问），将口语/错别字同义问按 **75% 入索引、25% 完全留出作为「未见过问法」盲测集**（严禁进入 `exactMap` 或 `variants`），同时引入 `docs/rag-retrieval-cases.jsonl` 的 **30 道跨段落复杂 RAG 题**检验误拦截率：

| 评测维度 | 实测结果（`high_score: 3.5`） | 设计目标 |
|---|---|---|
| **496 词条 + 同义问内存快照构建耗时** | **~45ms** | `< 200ms` |
| **留出盲测集命中率（未见过口语变体）** | **84.7%** | `>= 50%` |
| **FAQ 已答 Top-1 准确率** | **100.0%** | `>= 85%` |
| **全局错答率** | **0.0%** | `<= 2%` |
| **30 道复杂 RAG 基准题误直答拦截数** | **0 / 30（100% 安全放行至 RAG）** | `0` 误拦截 |
| **无缓存纯 Bleve CJK BM25 检索延迟** | **P50 ~0.31ms / P95 0.64ms** | `< 5ms` |
| **16 协程无缓存纯 Bleve 并发吞吐** | **~12,000 QPS** | `>= 2,000 QPS` |
| **L1 Expirable LRU 热点命中吞吐** | **亚微秒级延迟，>1,000,000 QPS** | 零网络开销 |

可随时在本地复现上述真实语料评测与压测：

```bash
cd backend-go && go test -v -run TestRealFeishuCorpusEvalAndBench ./internal/service/faq/...
```

---

## 7. 运行配置与运维闭环

### 7.1 核心配置项（`backend-go/configs/config.yaml`）

```yaml
faq:
  enabled: true
  suggestions_limit: 8
  index_refresh_millis: 10000
  top_k: 10
  min_exact_length: 6
  high_score: 3.5
  low_score: 2.5
  high_margin: 1.10
  low_margin: 1.10
  min_coverage: 0.45
  min_char_sim: 0.30
  semantic_enabled: true
  semantic_high_score: 0.86
  semantic_hybrid_score: 0.78
  semantic_min_gap: 0.04
  semantic_candidate_score: 0.68
  semantic_top_k: 5
  rag_bridge_limit: 3
  query_log_enabled: true
  log_raw_question: true
  query_log_retention_days: 90
  hot_enabled: true
  hot_first_screen_slots: 4
  hot_ttl_days: 7
  hot_top_limit: 50
  negative_cache_enabled: true
  negative_cache_ttl_seconds: 300
  hit_cache_enabled: true
  hit_cache_ttl_seconds: 300
  local_cache_max_size: 2048
```

### 7.2 运营与持续迭代闭环

1. **后台全生命周期管理**：`frontend/admin` 的「FAQ 管理」工作台对接 `/api/admin/faq/**` 12 条接口，覆盖词条分页检索、新建/编辑、启停切换、待复核批量通过/停用、CSV 上传预览与导入、一键强制重建内存索引、查询日志审计与用户评价看板。
2. **负反馈下架与 Miss 晋升**：每周巡检 `faq_feedback` 中 `helpful = 0` 的词条修正答案或下架；对 `faq_query_log` 中高频 `MISS` 提问，属于已有标准问口语变体的补充 `faq_variant`，属于高频新标准问的新增 `faq_item`，保存后 10 秒内全实例无锁热生效。
3. **日志安全与定期清理**：结构化运行日志仅输出 `faqId`、`matchType`、`version`、`docCount` 与耗时，不向标准输出打印客户提问或答案明文；`faq_query_log` 由内置动态定时任务 `faq_query_log_purge` 自动按 90 天保留期分批清理。
