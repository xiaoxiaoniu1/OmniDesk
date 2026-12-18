# PGVector 向量库导出与复原手册

本手册用于备份、迁移和恢复 OmniDesk Python AI 引擎（`ai-python/`）使用的 PostgreSQL 16 + `pgvector` 向量库（容器名 `pgvector`，端口 `15432:5432`，数据库 `customer_service_rag`，用户 `rag_user`，初始化 DDL 位于 `devops/postgres/init/01-rag-pgvector.sql`），避免换机、重建容器或无 GPU/MPS 加速环境下重复执行全量 `BAAI/bge-m3` 向量编码。

---

## 1. 导出前检查（确认数据与索引完整）

在项目根目录执行，确认活跃签名元信息（`meta_key = 'active'`）、父子切片与稀疏倒排表行数，以及 `idx_rag_child_dense_ivfflat` 与 `idx_rag_sparse_inverted` 索引已就绪：

```bash
docker exec pgvector psql -U rag_user -d customer_service_rag \
  -c "SELECT meta_key, signature, embedding_dim, doc_count, parent_count, child_count, ivfflat_lists, updated_at FROM rag_index_meta;" \
  -c "SELECT 'parents' AS tbl, COUNT(*) FROM rag_parent_chunk UNION ALL SELECT 'children', COUNT(*) FROM rag_child_chunk UNION ALL SELECT 'postings', COUNT(*) FROM rag_child_sparse_posting;" \
  -c "SELECT indexname FROM pg_indexes WHERE tablename IN ('rag_parent_chunk','rag_child_chunk','rag_child_sparse_posting') ORDER BY indexname;"
```

---

## 2. 导出向量库快照

推荐使用 PostgreSQL Custom 压缩格式（`-Fc`），体积更小，且支持 `pg_restore` 选择性恢复与清单完整性校验。`./data/` 目录已在 `.gitignore` 中忽略，不会误提交到 Git 仓库。

```bash
mkdir -p ./data
docker exec pgvector pg_dump -U rag_user -Fc customer_service_rag > ./data/customer_service_rag.dump
```

### 校验导出文件完整性

```bash
ls -lh ./data/customer_service_rag.dump
docker exec -i pgvector pg_restore --list < ./data/customer_service_rag.dump | grep -E "TABLE DATA|INDEX|EXTENSION"
```

确认输出中包含 `vector` 扩展、`rag_index_meta` / `rag_parent_chunk` / `rag_child_chunk` / `rag_child_sparse_posting` 的 `TABLE DATA`，以及 `idx_rag_child_dense_ivfflat`（余弦 `vector_cosine_ops`）与 `idx_rag_sparse_inverted` 覆盖索引定义即可。

---

## 3. 复原向量库

### 3.1 确保 `pgvector` 容器已启动

如果目标机器尚未启动 PGVector 容器，先在项目根目录或 `devops/` 下启动：

```bash
cd devops && docker compose up -d pgvector
```

### 3.2 执行导入复原

回到项目根目录，将 dump 文件恢复到 `customer_service_rag`（会先按 `--clean --if-exists` 清理旧表与旧索引再重建，**建议复原期间暂停后台知识库同步任务**）：

```bash
docker exec -i pgvector pg_restore -U rag_user -d customer_service_rag --clean --if-exists --no-owner < ./data/customer_service_rag.dump
```

> 说明：
> - 若目标库是全新初始化的空库，执行 `--clean --if-exists` 时可能会针对尚不存在的 `idx_rag_child_dense_ivfflat` 或预装的 `vector` 扩展输出无害的 `NOTICE` / `WARNING`，只要下一步校验表行数与索引完整即可。

### 3.3 复原后校验与统计信息刷新

导入完成后立即执行 `ANALYZE`，确保 PostgreSQL 查询规划器为 `IVFFlat` 稠密向量扫描和 `idx_rag_sparse_inverted` 覆盖索引（Index-Only Scan）生成最优执行计划：

```bash
docker exec pgvector psql -U rag_user -d customer_service_rag \
  -c "ANALYZE rag_parent_chunk; ANALYZE rag_child_chunk; ANALYZE rag_child_sparse_posting;" \
  -c "SELECT meta_key, signature, doc_count, parent_count, child_count, ivfflat_lists, updated_at FROM rag_index_meta;" \
  -c "SELECT 'parents' AS tbl, COUNT(*) FROM rag_parent_chunk UNION ALL SELECT 'children', COUNT(*) FROM rag_child_chunk UNION ALL SELECT 'postings', COUNT(*) FROM rag_child_sparse_posting;" \
  -c "SELECT indexname FROM pg_indexes WHERE tablename IN ('rag_parent_chunk','rag_child_chunk','rag_child_sparse_posting') ORDER BY indexname;"
```

确认 `doc_count`、`parent_count`、`child_count` 与索引完整后，启动或重启 `ai-python` 服务（`cd ai-python && uv run python -m app.main`），`PgVectorStore` 即会通过异步连接池（`psycopg_pool.AsyncConnectionPool`）自动读取活跃索引签名与产品集合，直接对外提供 gRPC 混合检索服务。

---

## 4. 增量更新与签名复用机制

复原完成后，只要 `ai-python` 配置（`.env` / `ai-python/app/config.py`）中的向量模型与父子块切分签名保持一致：

- 模型指纹：`bge-m3/BAAI/bge-m3/1024/0.05/256`（1024 维 Dense + `min_weight=0.05` / `max_terms=256` 稀疏剪枝）
- 切块签名：`markdown-parent-child-v4/1000/1400/300/400/50`

后续在管理后台触发全量知识库同步（`POST /api/admin/rag/refresh`，`force_full=false`）或单篇同步（`POST /api/admin/rag/document/refresh`）时，`ai-python/app/rag/pgvector_store.py` 中的 `PgVectorStore.rebuild_incremental` 会自动对比每篇 Markdown 正文的 `content_sha256`，**直接跳过未变更文档**，仅对新增或修改的文档调用 `:18080` `BAAI/bge-m3` 重新编码并在事务内级联替换。
