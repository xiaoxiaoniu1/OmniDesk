-- 后台登录用户。
-- 在 customer_service 库执行。验证码、短令牌、长会话都在 Redis，不建表。
-- 由 docker-compose 挂到 /docker-entrypoint-initdb.d，只在 MySQL 数据目录为空时执行。
USE `customer_service`;

CREATE TABLE IF NOT EXISTS `admin_user` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `user_id` varchar(32) NOT NULL COMMENT '对外用户编号，32位，不把自增 id 暴露给前端',
  `email` varchar(128) NOT NULL COMMENT '登录邮箱，写入前已转成小写',
  `nickname` varchar(64) NOT NULL DEFAULT '' COMMENT '昵称，首次登录默认取邮箱本地部分',
  `avatar` varchar(512) NOT NULL DEFAULT '' COMMENT '头像地址',
  `access` varchar(32) NOT NULL DEFAULT 'admin' COMMENT '前端权限。后台用户默认 admin，对应前端 canAdmin',
  `status` tinyint NOT NULL DEFAULT 1 COMMENT '1正常 0禁用',
  `last_login_time` datetime DEFAULT NULL COMMENT '最近一次验证码登录成功的时间',
  `create_time` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '创建时间',
  `update_time` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_admin_user_user_id` (`user_id`),
  UNIQUE KEY `uk_admin_user_email` (`email`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='后台用户';

-- IM 大会话、小会话、消息、内部备注和 Outbox。
-- 主键一律用自增 id，业务 ID 另建唯一索引，避免随机字符串当聚簇主键造成页分裂。
-- 一个客户只有一个大会话。用户与助手、用户与人工客服各有独立的小会话，到期后新建，大会话不变。
-- 已有数据目录的 MySQL 不会再次执行本文件。新库只靠本文件。
-- client_msg_id、source_generation_id 不适用时必须是 NULL，不能写成空字符串，否则会占住唯一键。

CREATE TABLE IF NOT EXISTS `im_conversation` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `conversation_id` varchar(32) NOT NULL COMMENT '大会话业务 ID。一个客户永远同一个',
  `customer_id` varchar(32) NOT NULL COMMENT '客户 ID，一人一行',
  `next_seq` bigint NOT NULL DEFAULT 1 COMMENT '大会话内下一消息序号。已提交最大序号是 next_seq-1，跨小会话连续',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_conv_conversation_id` (`conversation_id`),
  UNIQUE KEY `uk_im_conv_customer` (`customer_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='IM 大会话。一个客户一行';

CREATE TABLE IF NOT EXISTS `im_session` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `session_id` varchar(32) NOT NULL COMMENT '小会话业务 ID',
  `conversation_id` varchar(32) NOT NULL COMMENT '所属大会话业务 ID',
  `customer_id` varchar(32) NOT NULL COMMENT '客户 ID',
  `session_kind` varchar(16) NOT NULL COMMENT 'AGENT 用户与智能助手，HUMAN 用户与人工客服',
  `mode` varchar(32) NOT NULL COMMENT 'AI_AGENT QUEUEING HUMAN_AGENT CLOSED',
  `assigned_staff_id` varchar(32) DEFAULT NULL COMMENT '当前接待坐席。助手会话和未分配时为空',
  `current_generation_id` varchar(32) DEFAULT NULL COMMENT '助手会话当前有效的 AI 生成 ID。换轮次或转人工后清空',
  `status` varchar(16) NOT NULL COMMENT 'OPEN 进行中，ENDED 已结束',
  `started_at` datetime(3) NOT NULL COMMENT '小会话开始时间。生命周期从这里算',
  `expires_at` datetime(3) NOT NULL COMMENT '生命周期截止。到点后结束，下次进入另建小会话',
  `ended_at` datetime(3) DEFAULT NULL COMMENT '实际结束时间。坐席提前结束或到期时写入',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_session_session_id` (`session_id`),
  KEY `idx_im_session_conv` (`conversation_id`, `id`),
  KEY `idx_im_session_customer_kind` (`customer_id`, `session_kind`, `status`, `expires_at`),
  KEY `idx_im_session_staff` (`assigned_staff_id`, `mode`, `updated_at`),
  KEY `idx_im_session_generation` (`current_generation_id`),
  KEY `idx_im_session_expire` (`status`, `expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='IM 小会话。助手和人工各自独立，到期即结束';

CREATE TABLE IF NOT EXISTS `im_conversation_member` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `member_id` varchar(32) NOT NULL COMMENT '成员业务 ID',
  `conversation_id` varchar(32) NOT NULL COMMENT '大会话业务 ID。已读游标跟大会话，不跟小会话',
  `actor_type` varchar(16) NOT NULL COMMENT 'CUSTOMER 或 STAFF',
  `actor_id` varchar(32) NOT NULL COMMENT '客户或坐席 ID',
  `last_read_seq` bigint NOT NULL DEFAULT 0 COMMENT '该成员已读到的大会话连续序号',
  `joined_at` datetime(3) NOT NULL COMMENT '加入时间',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_member_member_id` (`member_id`),
  UNIQUE KEY `uk_im_member_actor` (`conversation_id`, `actor_type`, `actor_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='IM 大会话成员和已读游标';

CREATE TABLE IF NOT EXISTS `im_message` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `message_id` varchar(32) NOT NULL COMMENT '消息业务 ID',
  `conversation_id` varchar(32) NOT NULL COMMENT '大会话业务 ID。历史按它连续翻',
  `session_id` varchar(32) NOT NULL COMMENT '写入时所属的小会话业务 ID',
  `seq` bigint NOT NULL COMMENT '大会话内连续序号，从 1 开始，跨小会话不重置',
  `sender_type` varchar(16) NOT NULL COMMENT 'CUSTOMER STAFF AI SYSTEM',
  `sender_id` varchar(32) NOT NULL COMMENT '发送者。AI 固定 ai，系统消息固定 system',
  `client_msg_id` varchar(64) DEFAULT NULL COMMENT '客户端幂等 ID。系统消息和 AI 消息留空',
  `source_generation_id` varchar(32) DEFAULT NULL COMMENT 'AI 最终回复的生成 ID，用来幂等',
  `message_type` varchar(16) NOT NULL COMMENT 'TEXT、IMAGE、VIDEO、MEDIA 或 SYSTEM',
  `url` text DEFAULT NULL COMMENT '单图片或单视频的私有签名链接，有效期 7 天，过期不删除文件',
  `content_json` longtext NOT NULL COMMENT 'JSON 文本，包含 text 及可选 attachments',
  `reply_to_message_id` varchar(32) DEFAULT NULL COMMENT '引用的消息业务 ID，文本阶段留空',
  `created_at` datetime(3) NOT NULL COMMENT '服务器接收时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_message_message_id` (`message_id`),
  UNIQUE KEY `uk_im_message_conv_seq` (`conversation_id`, `seq`),
  UNIQUE KEY `uk_im_message_client` (`sender_type`, `sender_id`, `client_msg_id`),
  UNIQUE KEY `uk_im_message_generation` (`source_generation_id`),
  KEY `idx_im_message_session` (`session_id`, `seq`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='IM 消息。序号属于大会话，小会话只标记归属';

CREATE TABLE IF NOT EXISTS `im_staff_note` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `note_id` varchar(32) NOT NULL COMMENT '备注业务 ID',
  `conversation_id` varchar(32) NOT NULL COMMENT '大会话业务 ID',
  `session_id` varchar(32) NOT NULL COMMENT '写入时所属的人工小会话业务 ID',
  `staff_id` varchar(32) NOT NULL COMMENT '作者坐席',
  `content` varchar(4000) NOT NULL COMMENT '备注正文，不进客户消息序号',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_note_note_id` (`note_id`),
  KEY `idx_im_note_conv_time` (`conversation_id`, `created_at`, `id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='坐席内部备注';

CREATE TABLE IF NOT EXISTS `im_dialog_config` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `config_key` varchar(32) NOT NULL COMMENT '固定 dialog，保证只有一行',
  `agent_session_ttl_hours` int DEFAULT NULL COMMENT '智能助手小会话生命周期，单位小时。空表示默认 13',
  `human_session_ttl_hours` int DEFAULT NULL COMMENT '人工小会话生命周期，单位小时。空表示默认 24',
  `updated_by` varchar(32) DEFAULT NULL COMMENT '最后修改的后台用户 ID',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_dialog_config_key` (`config_key`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='对话配置。智能助手和人工小会话各自的生命周期';

CREATE TABLE IF NOT EXISTS `im_outbox` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `event_id` varchar(32) NOT NULL COMMENT '事件 ID，投递幂等键',
  `aggregate_id` varchar(32) NOT NULL COMMENT '所属大会话业务 ID',
  `event_type` varchar(64) NOT NULL COMMENT '事件类型',
  `payload_json` longtext NOT NULL COMMENT '投递载荷 JSON',
  `status` varchar(16) NOT NULL COMMENT 'PENDING PROCESSING DONE DEAD',
  `attempts` int NOT NULL DEFAULT 0 COMMENT '已领取次数',
  `next_retry_at` datetime(3) NOT NULL COMMENT '下次可领取时间',
  `lease_until` datetime(3) DEFAULT NULL COMMENT '本次领取的租约到期时间',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_outbox_event` (`event_id`),
  KEY `idx_im_outbox_due` (`status`, `next_retry_at`, `lease_until`),
  KEY `idx_im_outbox_done` (`status`, `updated_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='IM 待投递事件';

-- 人工会话自动分配任务。
-- 表是队列：转人工只登记，每秒最多接入一条。没有在线客服就留在队里。
-- 同一个会话不会重复排队，所以 session_id 唯一。
CREATE TABLE IF NOT EXISTS `im_assign_task` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `task_id` varchar(32) NOT NULL COMMENT '任务编号，对外用',
  `conversation_id` varchar(32) NOT NULL COMMENT '大会话业务 ID',
  `session_id` varchar(32) NOT NULL COMMENT '排队中的人工小会话',
  `status` varchar(16) NOT NULL DEFAULT 'PENDING' COMMENT 'PENDING 待分配 ASSIGNED 已接入 CANCELLED 已失效',
  `attempts` int NOT NULL DEFAULT 0 COMMENT '已尝试次数，每次没分出去 +1',
  `next_run_at` datetime(3) NOT NULL COMMENT '下次可以再试的时间。当前每秒都会试，这一列不再用来退避',
  `queued_at` datetime(3) NOT NULL COMMENT '本轮开始排队的时间。转回排队会重写，先来先服务按它排',
  `lease_until` datetime(3) DEFAULT NULL COMMENT '本秒尝试的租约到期时间',
  `lease_owner` varchar(64) DEFAULT NULL COMMENT '本秒尝试的实例',
  `staff_id` varchar(32) DEFAULT NULL COMMENT '接入给了谁',
  `notified` tinyint NOT NULL DEFAULT 0 COMMENT '是否已经发过繁忙提示',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_assign_task` (`task_id`),
  UNIQUE KEY `uk_im_assign_session` (`session_id`),
  KEY `idx_im_assign_pending` (`status`, `queued_at`, `lease_until`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='人工会话分配任务';

-- 坐席自己的工作状态。没有行就是愿意接，优先级 1，压力值 5。
-- 愿意接还不等于会被分配：自动分配还要求网关在线。
CREATE TABLE IF NOT EXISTS `im_staff_profile` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `staff_id` varchar(32) NOT NULL COMMENT '后台用户 user_id',
  `status` varchar(16) NOT NULL DEFAULT 'AVAILABLE' COMMENT 'AVAILABLE 愿意接新会话 AWAY 离开。历史值 BUSY、OFFLINE 视同离开。自动分配还要网关在线',
  `capacity` int NOT NULL DEFAULT 5 COMMENT '压力值：同时能接待的用户数，默认 5',
  `priority` int NOT NULL DEFAULT 1 COMMENT '技能值，数值越大越先分配。技能组的优先级取组内最高技能值',
  `skill_group` varchar(32) NOT NULL DEFAULT '' COMMENT '技能组。空表示默认组',
  `last_assigned_at` datetime(3) DEFAULT NULL COMMENT '最近一次分到人工会话的时间',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_staff_profile` (`staff_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='坐席工作状态和分配配置';

-- 客户登录账号。验证码不用这张表，短令牌和长会话放 Redis。
-- user_id 同时是 IM 大会话的 customer_id。没有这个人就在登录时注册。
CREATE TABLE IF NOT EXISTS `customer_user` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `user_id` varchar(32) NOT NULL COMMENT '对外客户编号，32位，也是 IM 的 customer_id',
  `username` varchar(64) NOT NULL COMMENT '登录用户名，写入前已转成小写',
  `password_hash` varchar(255) NOT NULL COMMENT '密码摘要，不存明文',
  `nickname` varchar(64) NOT NULL DEFAULT '' COMMENT '昵称，注册时默认等于用户名',
  `status` tinyint NOT NULL DEFAULT 1 COMMENT '1正常 0禁用',
  `last_login_time` datetime DEFAULT NULL COMMENT '最近一次登录成功的时间',
  `create_time` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '创建时间',
  `update_time` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_customer_user_user_id` (`user_id`),
  UNIQUE KEY `uk_customer_user_username` (`username`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='客户用户';


CREATE TABLE IF NOT EXISTS `im_attachment` (
  `attachment_id` varchar(32) NOT NULL COMMENT '附件业务 ID',
  `conversation_id` varchar(32) NOT NULL COMMENT '所属大会话',
  `customer_id` varchar(32) NOT NULL COMMENT '上传客户',
  `message_id` varchar(32) DEFAULT NULL COMMENT '发送成功后关联的消息',
  `bucket` varchar(63) NOT NULL COMMENT '七牛云空间',
  `object_key` varchar(255) NOT NULL COMMENT '稳定对象地址，不保存临时签名 URL',
  `name` varchar(255) NOT NULL COMMENT '原始文件名',
  `mime` varchar(64) NOT NULL COMMENT '核实的媒体类型',
  `size` bigint NOT NULL COMMENT '文件字节数',
  `state` varchar(16) NOT NULL COMMENT 'UPLOADING READY DELETING',
  `created_at` datetime(3) NOT NULL COMMENT '申请上传时间',
  PRIMARY KEY (`attachment_id`),
  UNIQUE KEY `uk_im_attachment_object` (`bucket`, `object_key`),
  KEY `idx_im_attachment_message` (`message_id`),
  KEY `idx_im_attachment_cleanup` (`message_id`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='IM 图片和视频附件';
-- FAQ 通道。客户和后台共用；所有词条全局共享，不按入口隔离。
-- 标准问和同义问进 MySQL，Go 进程内 Bleve CJK 建精确映射和 BM25 内存快照索引。
CREATE TABLE IF NOT EXISTS `faq_item` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `faq_id` varchar(32) NOT NULL COMMENT '对外 FAQ 编号',
  `source` varchar(32) NOT NULL DEFAULT 'FEISHU_HC' COMMENT 'FEISHU_HC MANUAL COMPANY',
  `source_faq_id` varchar(64) DEFAULT NULL COMMENT '来源侧 FAQ 编号；手工录入为 NULL',
  `product` varchar(32) NOT NULL DEFAULT '' COMMENT '产品分类',
  `module` varchar(128) NOT NULL DEFAULT '' COMMENT '栏目/模块',
  `question` varchar(512) NOT NULL COMMENT '标准问',
  `question_norm` varchar(512) NOT NULL COMMENT '归一化标准问',
  `answer_short` varchar(512) NOT NULL COMMENT '短答案',
  `answer_detail` text COMMENT '详细步骤/补充说明',
  `keywords` varchar(512) NOT NULL DEFAULT '' COMMENT '关键词，竖线分隔',
  `source_url` varchar(512) NOT NULL DEFAULT '' COMMENT '来源链接',
  `source_article` varchar(256) NOT NULL DEFAULT '' COMMENT '来源文章标题',
  `source_article_id` varchar(32) NOT NULL DEFAULT '' COMMENT '来源文章 ID',
  `source_updated_at` datetime DEFAULT NULL COMMENT '来源更新时间',
  `source_version` varchar(64) NOT NULL DEFAULT '' COMMENT '适用版本',
  `quality_flags` varchar(128) NOT NULL DEFAULT '' COMMENT '复核原因/质量标记，逗号分隔',
  `priority` int NOT NULL DEFAULT 0 COMMENT '人工加权',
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

CREATE TABLE IF NOT EXISTS `faq_variant` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `variant_id` varchar(32) NOT NULL COMMENT '同义问编号',
  `faq_id` varchar(32) NOT NULL COMMENT '所属标准问',
  `question` varchar(512) NOT NULL COMMENT '同义问原文',
  `question_norm` varchar(512) NOT NULL COMMENT '归一化同义问',
  `variant_type` varchar(16) NOT NULL DEFAULT 'MANUAL' COMMENT 'ORIGINAL COLLOQUIAL TYPO ABBREV MINED LLM',
  `weight` int NOT NULL DEFAULT 50 COMMENT '加权',
  `source` varchar(16) NOT NULL DEFAULT 'IMPORT' COMMENT 'IMPORT MANUAL MINED LLM RULE',
  `status` varchar(16) NOT NULL DEFAULT 'ENABLED' COMMENT 'ENABLED DISABLED',
  `created_at` datetime(3) NOT NULL,
  `updated_at` datetime(3) NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_faq_variant_id` (`variant_id`),
  UNIQUE KEY `uk_faq_variant_question` (`faq_id`, `question_norm`),
  KEY `idx_faq_variant_norm` (`question_norm`),
  KEY `idx_faq_variant_faq` (`faq_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='FAQ 同义问';

CREATE TABLE IF NOT EXISTS `faq_index_state` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `index_name` varchar(32) NOT NULL DEFAULT 'faq' COMMENT '索引名',
  `version` bigint NOT NULL DEFAULT 1 COMMENT '版本号，任何 FAQ 变更都 +1',
  `doc_count` int NOT NULL DEFAULT 0 COMMENT '文档数',
  `built_at` datetime(3) DEFAULT NULL COMMENT '最近构建时间',
  `status` varchar(16) NOT NULL DEFAULT 'READY' COMMENT 'READY BUILDING FAILED',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_faq_index_name` (`index_name`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='FAQ 索引版本';

CREATE TABLE IF NOT EXISTS `faq_query_log` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `query_id` varchar(32) NOT NULL COMMENT '请求编号',
  `conversation_id` varchar(32) NOT NULL DEFAULT '' COMMENT '大会话 ID',
  `customer_id` varchar(32) NOT NULL DEFAULT '' COMMENT '用户 ID',
  `raw_question` varchar(1000) NOT NULL DEFAULT '' COMMENT '用户提问原文',
  `question_hash` char(64) NOT NULL COMMENT '归一化问题的 SHA-256',
  `matched_faq_id` varchar(32) DEFAULT NULL COMMENT '命中的 FAQ',
  `match_type` varchar(16) NOT NULL COMMENT 'CLICK EXACT BM25 MISS',
  `score` double DEFAULT NULL COMMENT 'BM25 top1 原始分',
  `top2_score` double DEFAULT NULL COMMENT 'BM25 top2 原始分',
  `confidence` double DEFAULT NULL COMMENT '归一化置信度',
  `latency_ms` int NOT NULL COMMENT 'FAQ 内部耗时',
  `created_at` datetime(3) NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_faq_query_id` (`query_id`),
  KEY `idx_faq_query_time` (`created_at`),
  KEY `idx_faq_query_matched` (`matched_faq_id`, `created_at`),
  KEY `idx_faq_query_customer` (`customer_id`, `created_at`),
  KEY `idx_faq_query_match_type` (`match_type`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='FAQ 查询日志';

CREATE TABLE IF NOT EXISTS `faq_feedback` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `feedback_id` varchar(32) NOT NULL COMMENT '反馈编号',
  `faq_id` varchar(32) NOT NULL COMMENT 'FAQ 编号',
  `message_id` varchar(32) NOT NULL COMMENT 'AI 回复消息 ID，仅用于单条消息防重与权限校验',
  `customer_id` varchar(32) NOT NULL COMMENT '用户 ID',
  `helpful` tinyint NOT NULL COMMENT '1 有用 0 没用',
  `created_at` datetime(3) NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_faq_feedback_id` (`feedback_id`),
  UNIQUE KEY `uk_faq_feedback_message` (`message_id`, `customer_id`),
  KEY `idx_faq_feedback_faq` (`faq_id`, `created_at`),
  KEY `idx_faq_feedback_time` (`created_at`),
  KEY `idx_faq_feedback_customer` (`customer_id`, `created_at`),
  KEY `idx_faq_feedback_helpful` (`helpful`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='FAQ 反馈';

CREATE TABLE IF NOT EXISTS `system_prompt` (
  `prompt_key` varchar(32) NOT NULL COMMENT '固定模型入口键',
  `content` text NOT NULL COMMENT '当前生效的系统提示词',
  `updated_by` varchar(32) NOT NULL COMMENT '最后保存的管理员编号',
  `updated_at` datetime(3) NOT NULL,
  PRIMARY KEY (`prompt_key`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='系统提示词当前配置';

CREATE TABLE IF NOT EXISTS `system_prompt_version` (
  `id` varchar(32) NOT NULL COMMENT '不可变内容版本编号',
  `type` varchar(32) NOT NULL COMMENT '模型入口类型',
  `name` varchar(128) NOT NULL COMMENT '版本名称',
  `content` text NOT NULL COMMENT '该版本的系统提示词',
  `enabled` tinyint NOT NULL DEFAULT 0 COMMENT '同类型只允许一个版本启用',
  `active_type` varchar(32) GENERATED ALWAYS AS (CASE WHEN `enabled` = 1 THEN `type` ELSE NULL END) STORED,
  `created_by` varchar(32) NOT NULL COMMENT '创建人编号',
  `created_at` datetime(3) NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_system_prompt_active_type` (`active_type`),
  KEY `idx_system_prompt_type_created` (`type`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='系统提示词版本历史';

CREATE TABLE IF NOT EXISTS `im_welcome_config` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `config_key` varchar(32) NOT NULL COMMENT '固定 welcome，保证只有一行配置',
  `welcome_message` text DEFAULT NULL COMMENT '飞书智能客服欢迎语。空表示使用系统默认欢迎语',
  `updated_by` varchar(32) DEFAULT NULL COMMENT '最后修改的后台用户 ID',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_im_welcome_config_key` (`config_key`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='欢迎语配置。客户进入助手会话时由机器人优先下发';

-- RAG 可观测性与 RAGAS 评测（Phase 1 离线基准回归 + Phase 2 线上流量观测抽样）。
-- 所有业务表采用自增主键 id + 32 位对外业务 ID 唯一索引，与主库表规范保持一致。
CREATE TABLE IF NOT EXISTS `rag_eval_dataset` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `dataset_id` varchar(32) NOT NULL COMMENT '对外评测数据集编号',
  `name` varchar(128) NOT NULL COMMENT '数据集名称',
  `description` varchar(512) NOT NULL DEFAULT '' COMMENT '数据集说明',
  `case_count` int NOT NULL DEFAULT 0 COMMENT '当前数据集内用例总数（冗余统计）',
  `created_by` varchar(32) NOT NULL DEFAULT '' COMMENT '创建人管理员编号',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_rag_eval_dataset_id` (`dataset_id`),
  UNIQUE KEY `uk_rag_eval_dataset_name` (`name`),
  KEY `idx_rag_eval_dataset_updated` (`updated_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='RAG 评测数据集';

CREATE TABLE IF NOT EXISTS `rag_eval_case` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `case_id` varchar(32) NOT NULL COMMENT '对外评测用例编号',
  `dataset_id` varchar(32) NOT NULL COMMENT '所属评测数据集编号',
  `external_id` varchar(64) NOT NULL DEFAULT '' COMMENT '外部题号，兼容 JSONL 回归集标识',
  `question` varchar(2000) NOT NULL COMMENT '用户提问原文',
  `previous_question` varchar(1000) NOT NULL DEFAULT '' COMMENT '多轮追问场景的上文用户问题',
  `expected_channel` varchar(32) NOT NULL DEFAULT 'ANY' COMMENT '预期通道：ANY FAQ RAG REJECT',
  `expected_behavior` varchar(32) NOT NULL DEFAULT 'ANSWER' COMMENT '预期行为：ANSWER NO_ANSWER OUT_OF_SCOPE',
  `expected_faq_id` varchar(32) NOT NULL DEFAULT '' COMMENT '预期命中的 FAQ 编号，可选',
  `golden_doc_id` varchar(128) NOT NULL DEFAULT '' COMMENT '黄金文档编号，可选',
  `evidence_json` text COMMENT '关键事实证据短语 JSON 数组',
  `reference_answer` text COMMENT '人工校对标准答案，用于 context_precision/context_recall/factual_correctness',
  `answer_check` varchar(512) NOT NULL DEFAULT '' COMMENT '人工复核检查要点',
  `enabled` tinyint(1) NOT NULL DEFAULT 1 COMMENT '是否参与评测：1 启用 0 停用',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_rag_eval_case_id` (`case_id`),
  KEY `idx_rag_eval_case_dataset` (`dataset_id`, `enabled`, `id`),
  KEY `idx_rag_eval_case_external` (`dataset_id`, `external_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='RAG 评测用例';

CREATE TABLE IF NOT EXISTS `rag_eval_run` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `run_id` varchar(32) NOT NULL COMMENT '对外评测批次编号',
  `name` varchar(128) NOT NULL COMMENT '批次名称',
  `run_type` varchar(32) NOT NULL COMMENT '批次类型：OFFLINE_DATASET ONLINE_SAMPLE',
  `channel_mode` varchar(32) NOT NULL DEFAULT 'DUAL_CHANNEL' COMMENT '通道模式：DUAL_CHANNEL RAG_ONLY',
  `include_faq_bridge` tinyint(1) NOT NULL DEFAULT 1 COMMENT 'RAG 检索是否启用 FAQ 灰区桥接',
  `dataset_id` varchar(32) DEFAULT NULL COMMENT '离线评测所属数据集编号；线上抽样为空',
  `status` varchar(32) NOT NULL COMMENT '状态：QUEUED GENERATING SCORING SUCCEEDED PARTIAL_FAILED FAILED CANCELLED',
  `total_cases` int NOT NULL DEFAULT 0 COMMENT '本批计划评测总题数',
  `generated_cases` int NOT NULL DEFAULT 0 COMMENT '已完成问答生成的题数',
  `scored_cases` int NOT NULL DEFAULT 0 COMMENT '已完成 RAGAS 裁判评分的题数',
  `failed_cases` int NOT NULL DEFAULT 0 COMMENT '生成或评分出现异常的题数',
  `metrics_json` varchar(512) NOT NULL DEFAULT '[]' COMMENT '本批启用的 RAGAS 指标列表 JSON',
  `config_snapshot_json` longtext COMMENT '本批冻结的生产配置快照（Prompt版本、索引签名、FAQ版本、模型参数）',
  `judge_config_json` text COMMENT '裁判模型指纹（模型、接口、温度、模式、RAGAS版本、指纹哈希）',
  `summary_json` longtext COMMENT '汇总结果（指标均值、分流统计、证据通过率、P50/P95延迟）',
  `error_message` varchar(512) NOT NULL DEFAULT '' COMMENT '失败或中止原因摘要',
  `created_by` varchar(32) NOT NULL DEFAULT '' COMMENT '发起人管理员编号',
  `started_at` datetime(3) DEFAULT NULL COMMENT '开始执行时间',
  `finished_at` datetime(3) DEFAULT NULL COMMENT '结束时间',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_rag_eval_run_id` (`run_id`),
  KEY `idx_rag_eval_run_created` (`created_at`),
  KEY `idx_rag_eval_run_status` (`status`, `created_at`),
  KEY `idx_rag_eval_run_dataset` (`dataset_id`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='RAG 评测批次';

CREATE TABLE IF NOT EXISTS `rag_eval_result` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `result_id` varchar(32) NOT NULL COMMENT '对外单题评测结果编号',
  `run_id` varchar(32) NOT NULL COMMENT '所属评测批次编号',
  `case_id` varchar(32) DEFAULT NULL COMMENT '来源评测用例编号；线上抽样为空',
  `external_id` varchar(64) NOT NULL DEFAULT '' COMMENT '用例外部题号或 Trace 短标识',
  `trace_id` varchar(32) DEFAULT NULL COMMENT '来源线上 Trace 编号；离线评测为空',
  `user_input` text NOT NULL COMMENT '送入评测的问题正文',
  `previous_question` varchar(1000) NOT NULL DEFAULT '' COMMENT '上文追问问题',
  `rewritten_queries_json` text COMMENT '查询改写产出的检索问句 JSON 数组',
  `intent` varchar(32) NOT NULL DEFAULT '' COMMENT '本轮识别意图：GENERAL CHITCHAT HANDOFF_HUMAN DOMAIN_KNOWLEDGE 或空',
  `retrieval_strategy` varchar(32) NOT NULL DEFAULT '' COMMENT '最终/主要检索策略：DIRECT DECOMPOSE STEP_BACK HYDE 或空',
  `agent_trace_json` longtext COMMENT 'ReAct Agent 步骤轨迹 JSON 数组（每步意图、工具、策略、耗时、命中数、状态）',
  `expected_channel` varchar(32) NOT NULL DEFAULT 'ANY' COMMENT '预期通道',
  `actual_channel` varchar(32) NOT NULL COMMENT '实际通道：FAQ_DIRECT RAG_DOC RAG_FAQ_BRIDGE AGENT_DIRECT HANDOFF_CARD NO_EVIDENCE ERROR',
  `routing_matched` tinyint(1) DEFAULT NULL COMMENT '双通道分流是否符合预期；ANY 时为空',
  `expected_behavior` varchar(32) NOT NULL DEFAULT 'ANSWER' COMMENT '预期行为',
  `matched_faq_id` varchar(32) DEFAULT NULL COMMENT 'FAQ 直答命中的词条编号',
  `faq_bridged` tinyint(1) NOT NULL DEFAULT 0 COMMENT '本轮召回上下文中是否包含 FAQ 灰区候选',
  `answer_status` varchar(32) NOT NULL COMMENT '回答终态：FAQ GENERATED NO_EVIDENCE RETRIEVAL_ERROR MODEL_TIMEOUT MODEL_ERROR',
  `answer_text` longtext COMMENT '系统实际生成的回答正文',
  `reference_answer` text COMMENT '人工参考标准答案',
  `retrieved_contexts_json` longtext COMMENT '完整召回片段快照 JSON 数组（docId/product/title/sourceUrl/text/score）',
  `used_source_ids_json` text COMMENT '最终答案实际引用的主要片段 ID JSON 数组',
  `rerank_status` varchar(32) NOT NULL DEFAULT 'NOT_APPLICABLE' COMMENT '精排执行状态',
  `elapsed_ms` bigint NOT NULL DEFAULT 0 COMMENT '端到端问答耗时（毫秒）',
  `rerank_ms` bigint NOT NULL DEFAULT 0 COMMENT '精排耗时（毫秒）',
  `source_evidence_passed` tinyint(1) DEFAULT NULL COMMENT '黄金文档及证据短语是否全部命中',
  `missing_evidence_json` text COMMENT '缺失的证据短语 JSON 数组',
  `faithfulness` double DEFAULT NULL COMMENT 'RAGAS 忠实度得分 [0,1]',
  `response_relevancy` double DEFAULT NULL COMMENT 'RAGAS 答案相关性得分 [0,1]',
  `context_precision` double DEFAULT NULL COMMENT 'RAGAS 上下文精确率得分 [0,1]',
  `context_recall` double DEFAULT NULL COMMENT 'RAGAS 上下文召回率得分 [0,1]',
  `factual_correctness` double DEFAULT NULL COMMENT 'RAGAS 事实正确性 F1 得分 [0,1]',
  `metric_details_json` longtext COMMENT 'RAGAS 白盒审计明细 JSON（拆解 statements 与逐条 verdicts）',
  `errors_json` text COMMENT '单项指标评分异常类型 JSON 对象',
  `review_status` varchar(32) NOT NULL DEFAULT 'PENDING' COMMENT '人工复核状态：PENDING MANUAL CONFIRMED FALSE_POSITIVE FIXED GENERATION_FAILURE',
  `review_note` varchar(512) NOT NULL DEFAULT '' COMMENT '人工复核备注',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_rag_eval_result_id` (`result_id`),
  KEY `idx_rag_eval_result_run` (`run_id`, `id`),
  KEY `idx_rag_eval_result_channel` (`run_id`, `actual_channel`),
  KEY `idx_rag_eval_result_intent` (`run_id`, `intent`),
  KEY `idx_rag_eval_result_review` (`run_id`, `review_status`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='RAG 评测逐题结果明细';

CREATE TABLE IF NOT EXISTS `rag_eval_trace` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `trace_id` varchar(32) NOT NULL COMMENT '对外线上问答追踪编号',
  `conversation_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 大会话编号',
  `session_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 小会话编号',
  `user_message_id` varchar(32) DEFAULT NULL COMMENT '触发本轮回答的用户消息编号',
  `ai_message_id` varchar(32) DEFAULT NULL COMMENT 'AI 回复消息编号，用于关联客户点踩/点赞',
  `channel` varchar(32) NOT NULL COMMENT '线上实际通道：FAQ_DIRECT RAG_DOC RAG_FAQ_BRIDGE AGENT_DIRECT HANDOFF_CARD NO_EVIDENCE ERROR',
  `matched_faq_id` varchar(32) DEFAULT NULL COMMENT 'FAQ 直答命中的词条编号',
  `faq_match_type` varchar(32) NOT NULL DEFAULT '' COMMENT 'FAQ 命中方式：CLICK EXACT CACHE BM25 SEMANTIC',
  `faq_bridged` tinyint(1) NOT NULL DEFAULT 0 COMMENT 'RAG 上下文中是否桥接了 FAQ 灰区候选',
  `user_question` varchar(2000) NOT NULL COMMENT '用户提问原文',
  `rewritten_queries_json` text COMMENT '查询改写结果 JSON 数组',
  `intent` varchar(32) NOT NULL DEFAULT '' COMMENT '线上识别意图：GENERAL CHITCHAT HANDOFF_HUMAN DOMAIN_KNOWLEDGE 或空',
  `retrieval_strategy` varchar(32) NOT NULL DEFAULT '' COMMENT '线上实际采用的检索策略：DIRECT DECOMPOSE STEP_BACK HYDE 或空',
  `agent_trace_json` longtext COMMENT '线上 ReAct 步骤轨迹 JSON 数组（不含敏感正文，仅保留步数/工具/策略/耗时/命中数）',
  `retrieved_contexts_json` longtext COMMENT '当次喂给模型的完整召回片段快照 JSON 数组',
  `used_source_ids_json` text COMMENT '实际引用来源 ID JSON 数组',
  `answer_text` longtext COMMENT '最终回复正文',
  `answer_status` varchar(32) NOT NULL COMMENT '回答状态：FAQ GENERATED NO_EVIDENCE RETRIEVAL_ERROR MODEL_TIMEOUT MODEL_ERROR',
  `rerank_status` varchar(32) NOT NULL DEFAULT 'NOT_APPLICABLE' COMMENT '精排状态',
  `prompt_revisions_json` varchar(512) NOT NULL DEFAULT '{}' COMMENT '本轮使用的系统提示词版本快照 JSON',
  `index_signature` varchar(128) NOT NULL DEFAULT '' COMMENT 'PGVector 索引签名',
  `elapsed_ms` bigint NOT NULL DEFAULT 0 COMMENT '端到端耗时（毫秒）',
  `rerank_ms` bigint NOT NULL DEFAULT 0 COMMENT '精排耗时（毫秒）',
  `feedback` varchar(16) NOT NULL DEFAULT '' COMMENT '客户反馈：UP DOWN 或空字符串',
  `created_at` datetime(3) NOT NULL COMMENT '记录创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_rag_eval_trace_id` (`trace_id`),
  KEY `idx_rag_eval_trace_ai_msg` (`ai_message_id`),
  KEY `idx_rag_eval_trace_created` (`created_at`),
  KEY `idx_rag_eval_trace_channel` (`channel`, `created_at`),
  KEY `idx_rag_eval_trace_intent` (`intent`, `created_at`),
  KEY `idx_rag_eval_trace_feedback` (`feedback`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='线上真实问答追踪快照（供无参考 RAGAS 抽样评测与坏案例沉淀）';

-- 动态定时任务管理与执行记录。
-- 后台可在 /system/schedule 动态配置 crontab、启停任务、删改配置并分页查看每次执行结果。
CREATE TABLE IF NOT EXISTS `schedule_task` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，只给存储用',
  `task_id` varchar(32) NOT NULL COMMENT '对外定时任务业务编号',
  `cron` varchar(64) NOT NULL COMMENT 'crontab 表达式，5 位精确到分钟，6 位精确到秒',
  `script` varchar(64) NOT NULL COMMENT '已注册的定时任务脚本标识',
  `status` varchar(16) NOT NULL DEFAULT 'ENABLED' COMMENT 'ENABLED 开启 DISABLED 关闭',
  `description` varchar(512) NOT NULL DEFAULT '' COMMENT '任务说明',
  `next_run_at` datetime(3) DEFAULT NULL COMMENT '下次计划触发时间，关闭时为空',
  `last_run_at` datetime(3) DEFAULT NULL COMMENT '最近一次实际触发时间',
  `updated_by` varchar(64) NOT NULL DEFAULT '' COMMENT '最近更新人展示名或管理员编号',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_schedule_task_id` (`task_id`),
  KEY `idx_schedule_task_due` (`status`, `next_run_at`),
  KEY `idx_schedule_task_script` (`script`),
  KEY `idx_schedule_task_updated` (`updated_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='动态定时任务配置';

CREATE TABLE IF NOT EXISTS `schedule_task_log` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增执行记录编号，用于列表展示与倒序分页',
  `task_id` varchar(32) NOT NULL COMMENT '所属定时任务业务编号',
  `script` varchar(64) NOT NULL COMMENT '本次执行的脚本标识',
  `pod` varchar(128) NOT NULL DEFAULT '' COMMENT '执行实例节点名（Pod / Hostname）',
  `status` varchar(16) NOT NULL COMMENT 'SUCCESS 成功 FAILED 失败',
  `result` text COMMENT '执行结果与错误摘要',
  `executed_at` datetime(3) NOT NULL COMMENT '触发执行时间',
  `finished_at` datetime(3) DEFAULT NULL COMMENT '执行结束时间',
  `elapsed_ms` bigint NOT NULL DEFAULT 0 COMMENT '执行耗时（毫秒）',
  PRIMARY KEY (`id`),
  KEY `idx_schedule_log_task` (`task_id`, `id`),
  KEY `idx_schedule_log_script` (`script`, `id`),
  KEY `idx_schedule_log_time` (`executed_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='定时任务执行记录';

-- 客服工单主表与变更流水（覆盖发票 7 场景 + Bug 通用场景，本地 MySQL 闭环）。
-- 自增主键 id 同时作为工具协议的整型 work_order_id；ticket_no 用于后台检索与展示。
CREATE TABLE IF NOT EXISTS `work_order` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键，同时作为工具协议的整型 work_order_id',
  `ticket_no` varchar(32) NOT NULL COMMENT '对外工单编号，供后台展示与检索',
  `customer_id` varchar(32) NOT NULL COMMENT '所属客户 ID，来自可信请求上下文',
  `conversation_id` varchar(32) NOT NULL COMMENT '创建时所属 IM 大会话 ID',
  `session_id` varchar(32) NOT NULL COMMENT '创建时所属 IM 小会话 ID',
  `source_message_id` varchar(32) DEFAULT NULL COMMENT '触发建单的客户消息 ID',
  `domain` varchar(16) NOT NULL COMMENT '工单域：INVOICE / BUG',
  `scene_code` varchar(32) NOT NULL COMMENT '业务场景编码',
  `scene_name` varchar(64) NOT NULL COMMENT '面向用户的工单场景中文名',
  `title_summary` varchar(200) NOT NULL DEFAULT '' COMMENT '非敏感定位摘要，供状态查询定位，不含邮箱/税号/联系方式',
  `module_name` varchar(64) NOT NULL DEFAULT '' COMMENT '功能模块名（Bug 场景便于定位）',
  `status` varchar(16) NOT NULL DEFAULT 'SUBMITTED' COMMENT '状态：SUBMITTED PROCESSING COMPLETED CLOSED CANCELLED',
  `progress` varchar(512) NOT NULL DEFAULT '' COMMENT '最新对外可读处理进度说明',
  `result` varchar(1000) NOT NULL DEFAULT '' COMMENT '处理结果或结案说明',
  `payload_json` longtext NOT NULL COMMENT '当前场景业务参数 JSON，附件只存稳定 attachment_id',
  `attachment_ids_json` text COMMENT '去重后的关联附件 attachment_id JSON 数组',
  `assigned_staff_id` varchar(32) DEFAULT NULL COMMENT '当前受理坐席 ID',
  `cancel_reason` varchar(64) DEFAULT NULL COMMENT '取消原因，如 user_cancelled',
  `idempotency_key` varchar(96) NOT NULL COMMENT '建单幂等键（generationId:sceneCode）',
  `biz_dedup_hash` char(64) NOT NULL DEFAULT '' COMMENT '同用户同场景短窗防重摘要',
  `unread_customer_updates` int NOT NULL DEFAULT 0 COMMENT '客户追加更新未读数，后台打开详情后清零',
  `version` int NOT NULL DEFAULT 0 COMMENT '乐观锁版本号',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '最后更新时间',
  `finished_at` datetime(3) DEFAULT NULL COMMENT '完成、结案或取消时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_work_order_ticket_no` (`ticket_no`),
  UNIQUE KEY `uk_work_order_idempotency` (`idempotency_key`),
  KEY `idx_work_order_customer_scene_time` (`customer_id`, `scene_code`, `created_at`, `id`),
  KEY `idx_work_order_customer_time` (`customer_id`, `created_at`, `id`),
  KEY `idx_work_order_dedup` (`customer_id`, `scene_code`, `biz_dedup_hash`, `status`, `created_at`),
  KEY `idx_work_order_admin_list` (`domain`, `status`, `updated_at`),
  KEY `idx_work_order_staff` (`assigned_staff_id`, `status`, `updated_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='客服工单主表';

CREATE TABLE IF NOT EXISTS `work_order_event` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `event_id` varchar(32) NOT NULL COMMENT '事件业务编号',
  `work_order_id` bigint NOT NULL COMMENT '关联 work_order.id',
  `event_type` varchar(32) NOT NULL COMMENT 'CREATED UPDATED CANCELLED STATUS_CHANGED STAFF_NOTE',
  `actor_type` varchar(16) NOT NULL COMMENT 'CUSTOMER STAFF SYSTEM',
  `actor_id` varchar(32) NOT NULL COMMENT '操作人编号',
  `source_message_id` varchar(32) DEFAULT NULL COMMENT '关联的客户原始 IM 消息 ID',
  `diff_json` longtext COMMENT '本次变更字段明细 JSON',
  `note` varchar(1000) NOT NULL DEFAULT '' COMMENT '操作说明或处理备注',
  `created_at` datetime(3) NOT NULL COMMENT '记录时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_work_order_event_id` (`event_id`),
  KEY `idx_work_order_event_order` (`work_order_id`, `created_at`, `id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='客服工单变更与消息关联流水';

-- Agent 任务头。一次 AI 回复一行，只存编排元数据，不存对话正文。
CREATE TABLE IF NOT EXISTS `agent_task` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `task_id` varchar(32) NOT NULL COMMENT '任务业务 ID，本轮开始生成',
  `conversation_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 大会话 ID',
  `session_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 小会话 ID',
  `customer_id` varchar(32) NOT NULL DEFAULT '' COMMENT '客户 ID，来自可信上下文',
  `generation_id` varchar(64) NOT NULL DEFAULT '' COMMENT '最近一次生成编号，仅用于追踪',
  `source_message_id` varchar(32) NOT NULL DEFAULT '' COMMENT '触发本任务的客户消息 ID',
  `status` varchar(16) NOT NULL DEFAULT 'RUNNING' COMMENT 'RUNNING SUCCEEDED FAILED ABANDONED',
  `user_visible` tinyint NOT NULL DEFAULT 0 COMMENT '本轮回复是否已对客户可见',
  `compensation_scanned` tinyint NOT NULL DEFAULT 0 COMMENT '是否已完成补偿入队扫描',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  `finished_at` datetime(3) DEFAULT NULL COMMENT '结束时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_agent_task_id` (`task_id`),
  KEY `idx_agent_task_session` (`session_id`, `created_at`, `id`),
  KEY `idx_agent_task_generation` (`generation_id`),
  KEY `idx_agent_task_compensation` (`status`, `user_visible`, `compensation_scanned`, `finished_at`, `id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='Agent 任务头';

-- Agent 有副作用工具调用的 WAL。只读工具不写这张表。
CREATE TABLE IF NOT EXISTS `agent_operation` (
  `id` bigint NOT NULL AUTO_INCREMENT COMMENT '自增主键',
  `operation_id` varchar(128) NOT NULL COMMENT '操作单号 taskId:stepNo:toolCallId',
  `task_id` varchar(32) NOT NULL COMMENT '所属 Agent 任务 ID',
  `conversation_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 大会话 ID',
  `session_id` varchar(32) NOT NULL DEFAULT '' COMMENT '所属 IM 小会话 ID',
  `customer_id` varchar(32) NOT NULL DEFAULT '' COMMENT '客户 ID，来自可信上下文',
  `generation_id` varchar(64) NOT NULL DEFAULT '' COMMENT '执行时的生成编号',
  `source_message_id` varchar(32) NOT NULL DEFAULT '' COMMENT '触发本任务的客户消息 ID',
  `step_no` int NOT NULL DEFAULT 0 COMMENT 'ReAct 步号',
  `tool_name` varchar(64) NOT NULL COMMENT '工具名',
  `operation_kind` varchar(32) NOT NULL DEFAULT '' COMMENT '业务动作类型，如 WORK_ORDER_CREATE / WORK_ORDER_UPDATE / WORK_ORDER_CANCEL',
  `side_effect_level` varchar(16) NOT NULL COMMENT 'READ_ONLY REVERSIBLE IRREVERSIBLE',
  `arguments_digest` char(64) NOT NULL DEFAULT '' COMMENT '参数规范化后的 SHA-256',
  `arguments_summary` varchar(2000) NOT NULL DEFAULT '' COMMENT '脱敏后的参数摘要，不存业务原值',
  `business_key` varchar(128) NOT NULL DEFAULT '' COMMENT '业务幂等/对账键',
  `status` varchar(16) NOT NULL DEFAULT 'PENDING' COMMENT 'PENDING SUCCESS FAILED UNKNOWN MANUAL ABANDONED',
  `result_observation` longtext COMMENT '返回给模型的 Observation，用于重放',
  `result_status` varchar(32) NOT NULL DEFAULT '' COMMENT '工具返回的 status',
  `external_ref` varchar(64) NOT NULL DEFAULT '' COMMENT '外部业务主键，如 work_order_id',
  `error_code` varchar(64) NOT NULL DEFAULT '' COMMENT '结构化错误码',
  `compensation_status` varchar(16) NOT NULL DEFAULT 'NONE' COMMENT 'NONE PENDING COMPENSATING COMPENSATED FAILED MANUAL',
  `attempts` int NOT NULL DEFAULT 0 COMMENT '对账或补偿已尝试次数',
  `next_retry_at` datetime(3) NOT NULL COMMENT '下次可处理时间',
  `lease_until` datetime(3) DEFAULT NULL COMMENT '本次领取的租约到期时间',
  `created_at` datetime(3) NOT NULL COMMENT '创建时间',
  `updated_at` datetime(3) NOT NULL COMMENT '更新时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_agent_operation_id` (`operation_id`),
  KEY `idx_agent_operation_task` (`task_id`, `created_at`, `id`),
  KEY `idx_agent_operation_business` (`customer_id`, `source_message_id`, `tool_name`),
  KEY `idx_agent_operation_reconcile` (`status`, `next_retry_at`, `lease_until`),
  KEY `idx_agent_operation_compensate` (`compensation_status`, `next_retry_at`, `lease_until`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='Agent 副作用操作 WAL';
