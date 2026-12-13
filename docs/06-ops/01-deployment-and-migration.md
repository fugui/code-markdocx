# 01 - 部署、持久化卷与平滑迁移运维指南

## 1. 核心配置核对

### 1.1 数据库与表隔离
`code-markdocx` 维护 `markdocx_documents`、`markdocx_conversions`、`markdocx_uploads`、`markdocx_jobs`、`markdocx_job_images`（由 `models.InitDB` 自动迁移）。**不会对共享 `users` 或 `sys_audit_logs` 表执行任何 DDL**。

```yaml
database:
  host: "127.0.0.1"
  port: 5432
  user: "postgres"
  password: "YOUR_POSTGRES_PASSWORD"
  dbname: "code_shield"
  sslmode: "disable"
```

### 1.2 与 `code-bench` 共享 JWT 密钥
当 `code-markdocx` 作为微前端子服务挂载在 `code-bench` 之后时，必须确保两侧 `auth.jwt_secret` 完全一致：

```yaml
auth:
  jwt_secret: "<与 code-bench 完全相同的密钥>"
  standalone_mode: false
  password_login_enabled: false
```

若需直接打开独立端端口进行本地登录调试，可将 `standalone_mode: true`（此时需保证目标 PostgreSQL 中存在 `code-shield` / `code-bench` 的 `users` 表）。

### 1.3 持久化目录、30 天 TTL 与配额调优

```yaml
storage:
  data_dir: "/app/data"            # 建议挂载宿主机持久化目录或云盘卷
  retention_days: 30               # 默认保留 30 天
  asset_retention_days: 365        # 自最后一次上传起，仍被引用时不回收
  reap_interval_minutes: 60        # 每小时清理过期历史任务
  max_running_jobs: 10             # 全局同时运行转译任务上限
  max_running_per_user: 3          # 单用户并发上限
  max_jobs_per_user: 100           # 单用户最多留存历史文档数
  max_storage_mb_per_user: 500     # 单用户历史存储上限 (MB)
```

---

## 2. 容器持久化部署示例

镜像已在 `Dockerfile` 中声明 `VOLUME ["/app/data"]`，运行容器时务必挂载宿主机目录防止容器重建后历史图片与 `doc_ir.json.gz` 丢失：

```bash
docker run -d \
  --name code-markdocx \
  -p 8105:8105 \
  -v /opt/code-markdocx/config.yaml:/app/config.yaml:ro \
  -v /opt/code-markdocx/data:/app/data \
  code-markdocx:latest
```

---

## 3. 从旧版无状态版本平滑升级

1. **配置兼容**：若旧 `config.yaml` 仍保留 `storage.temp_dir` 而未写 `storage.data_dir`，程序会自动回退读取 `temp_dir` 作为持久化目录；旧的 `job_ttl_minutes` / `max_active_jobs` 字段仍可反序列化不会报错，但默认保留期将统一按 `retention_days: 30` 执行。
  asset_retention_days: 365        # 自最后一次上传起，仍被引用时不回收
2. **重启与停机行为**：新版在收到 `SIGTERM`/`SIGINT` 优雅停机时，仅取消仍在运行的后台 VLM 请求并将对应任务标记为 `failed`，不会删除磁盘目录；进程再次启动时，也会通过 `RecoverInterruptedJobs` 自动自愈残留 `running` 任务。
3. **验证清单**：
   - 启动日志中应看到数据库连接成功与 `[Code-Markdocx] ...` 版本指纹日志；
   - 访问 `GET /api/health` 确认 `"retention_days": 30` 与 `"auth_required": true`；
   - 未带 Token 请求 `GET /api/jobs` 应返回 `401`。

## 4. 启用原件存储

- 升级前同步备份 PostgreSQL 和数据卷。限同一可信部署、单服务进程，jobs 和 conversions 需位于支持硬链接的同一文件系统。升级时停旧进程后再启动新进程。旧任务没有原件，无法追溯生成标准版本，重新上传后纳入复用。
- 原始 DOCX 可能包含批注、修订和隐藏内容。限制数据卷访问，禁止将其挂载为静态站点。按组织要求设置正整数 asset_retention_days，并管理备份保留期。删除个人历史只清理工作副本，系统回收按最近上传时间、版本运行状态及个人引用判断。需要提前彻底清除时，先处理全部引用，再在维护窗口同时清理对应原件、版本目录、关联记录与备份。
- 管理端按数据库中的系统资产统计，不将工作副本、索引和备份计入去重节省量。旧任务不参与去重统计。
