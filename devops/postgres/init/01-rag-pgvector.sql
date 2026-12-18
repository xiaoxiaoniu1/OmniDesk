-- RAG 知识库向量与稀疏倒排存储表结构（PostgreSQL 16 + pgvector）
-- 与业务主库 MySQL 物理隔离，容器首次初始化时自动执行。

CREATE EXTENSION IF NOT EXISTS vector;

-- 1. 索引元信息：记录模型签名、切块版本与 IVFFlat 参数
CREATE TABLE IF NOT EXISTS rag_index_meta (
    meta_key       VARCHAR(64) PRIMARY KEY,
    signature      TEXT NOT NULL,
    embedding_dim  INT NOT NULL,
    doc_count      INT NOT NULL DEFAULT 0,
    parent_count   INT NOT NULL DEFAULT 0,
    child_count    INT NOT NULL DEFAULT 0,
    ivfflat_lists  INT NOT NULL DEFAULT 0,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. 父块表：保留完整章节/语义上下文，供二次精排与 LLM 生成引用
CREATE TABLE IF NOT EXISTS rag_parent_chunk (
    parent_id      VARCHAR(160) PRIMARY KEY,
    doc_id         VARCHAR(128) NOT NULL,
    product        VARCHAR(128) NOT NULL,
    title          TEXT NOT NULL,
    heading_path   TEXT NOT NULL,
    source_url     TEXT NOT NULL,
    content_sha256 VARCHAR(64) NOT NULL,
    language       VARCHAR(16) NOT NULL DEFAULT 'zh-CN',
    parent_index   INT NOT NULL,
    content        TEXT NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_rag_parent_doc
    ON rag_parent_chunk (doc_id);
CREATE INDEX IF NOT EXISTS idx_rag_parent_product_lang
    ON rag_parent_chunk (language, product);

-- 3. 子块表：精细粒度召回单元，保存 1024 维 L2 归一化 Dense 向量
-- 注：IVFFlat 索引不在空表初始化时创建，而在全量 rebuild 灌完数据后按子块数量动态创建
CREATE TABLE IF NOT EXISTS rag_child_chunk (
    child_id       VARCHAR(192) PRIMARY KEY,
    parent_id      VARCHAR(160) NOT NULL REFERENCES rag_parent_chunk(parent_id) ON DELETE CASCADE,
    doc_id         VARCHAR(128) NOT NULL,
    product        VARCHAR(128) NOT NULL,
    language       VARCHAR(16) NOT NULL DEFAULT 'zh-CN',
    child_index    INT NOT NULL,
    content        TEXT NOT NULL,
    dense_vec      vector(1024) NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_rag_child_doc
    ON rag_child_chunk (doc_id);
CREATE INDEX IF NOT EXISTS idx_rag_child_parent
    ON rag_child_chunk (parent_id);
CREATE INDEX IF NOT EXISTS idx_rag_child_product_lang
    ON rag_child_chunk (language, product);

-- 4. 稀疏倒排索引表：等价于 Milvus SPARSE_INVERTED_INDEX，按 token_id 倒排精确内积
CREATE TABLE IF NOT EXISTS rag_child_sparse_posting (
    token_id       INT NOT NULL,
    child_id       VARCHAR(192) NOT NULL REFERENCES rag_child_chunk(child_id) ON DELETE CASCADE,
    product        VARCHAR(128) NOT NULL,
    language       VARCHAR(16) NOT NULL DEFAULT 'zh-CN',
    weight         REAL NOT NULL,
    PRIMARY KEY (token_id, child_id)
);

CREATE INDEX IF NOT EXISTS idx_rag_sparse_inverted
    ON rag_child_sparse_posting (token_id, language, product)
    INCLUDE (child_id, weight);

CREATE INDEX IF NOT EXISTS idx_rag_sparse_child
    ON rag_child_sparse_posting (child_id);
