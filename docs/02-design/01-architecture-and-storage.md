# 02 - 系统架构与持久化存储设计

## 1. 总体架构

```text
+-----------------------+        Authorization: Bearer <JWT>        +-------------------------+
|  code-bench 门户 /    | ----------------------------------------> |  code-markdocx-server   |
|  独立模式前端 SPA     | <---------------------------------------- |  (Gin + AuthMiddleware) |
+-----------------------+   JSON / AuthImage Blob / Export Blob     +------------+------------+
                                                                                 |
                                                +--------------------------------+--------------------------------+
                                                |                                                                 |
                                                v                                                                 v
                                 +------------------------------+                                 +------------------------------+
                                 | PostgreSQL (共享库)          |                                 | 本地持久化卷 (data_dir)      |
                                 | - markdocx_jobs              |                                 | jobs/<job_id>/               |
                                 | - markdocx_job_images        |                                 |   ├─ images/<asset>          |
                                 | - (只读 users / 写 sys_audit)|                                 |   ├─ doc_ir.json.gz          |
                                 +------------------------------+                                 |   └─ doc_before_polish.json.gz
                                                                                                  +------------------------------+
```

### 模块分层约束（ArchGuard）

- `pkg/docxparser`、`pkg/imgprep`、`pkg/mdpolish`、`pkg/vlm`：保持纯 Go 领域引擎，零 `gin`/`gorm`/`code-common`/`server` 依赖，CLI `convert` 直接复用。
- `models/`：定义 `markdocx_*` GORM 模型与 `InitDB` / `SetupWithDB`。
- `server/`：认证中间件、HTTP Handler、持久化 `JobStore`、VLM 异步编排与定时清理器。

---

## 2. 数据库模型设计（表前缀 `markdocx_`）

### 2.1 `markdocx_jobs`

| 字段名 | 类型 | 约束/索引 | 说明 |
| :--- | :--- | :--- | :--- |
| `id` | `varchar(64)` | `PK` | 任务 UUID |
| `owner_user_id` | `uint` | `NOT NULL`, `idx_markdocx_jobs_owner_created` | 属主用户 ID（来自 JWT `UserID`） |
| `owner_name` | `varchar(128)` | `NOT NULL DEFAULT ''` | 属主显示名称（冗余展示与日志） |
| `owner_email` | `varchar(192)` | `NOT NULL DEFAULT ''` | 属主邮箱 |
| `filename` | `varchar(255)` | `NOT NULL` | 上传的 `.docx` 文件名 |
| `file_size` | `bigint` | `NOT NULL DEFAULT 0` | 原始上传 `.docx` 字节数 |
| `glossary_hints` | `text` | `NOT NULL DEFAULT ''` | 术语提示 |
| `options_json` | `text` | `NOT NULL DEFAULT '{}'` | `JobOptions` JSON |
| `status` | `varchar(32)` | `NOT NULL`, `index` | `running` / `done` / `failed` |
| `error` | `text` | `NOT NULL DEFAULT ''` | 失败或中断原因 |
| `progress_done` | `int` | `NOT NULL DEFAULT 0` | 已完成子任务数 |
| `progress_total` | `int` | `NOT NULL DEFAULT 0` | 总子任务数 |
| `noise_stats_json` | `text` | `NOT NULL DEFAULT '{}'` | `docxparser.NoiseStats` JSON |
| `format_stats_json` | `text` | `NOT NULL DEFAULT '{}'` | `mdpolish.FormatStats` JSON |
| `layout_polished` | `bool` | `NOT NULL DEFAULT false` | 是否已应用 AI 排版 |
| `layout_polish_applied_ops` | `int` | `NOT NULL DEFAULT 0` | 累计应用的排版操作数 |
| `layout_polish_summary` | `text` | `NOT NULL DEFAULT ''` | AI 排版摘要 |
| `has_layout_snapshot` | `bool` | `NOT NULL DEFAULT false` | 磁盘是否存在 `doc_before_polish.json.gz` |
| `markdown` | `text` | `NOT NULL DEFAULT ''` | 当前组装后的完整 Markdown |
| `preflight_json` | `text` | `NOT NULL DEFAULT '{}'` | `mdpolish.PreflightReport` JSON |
| `image_count` | `int` | `NOT NULL DEFAULT 0` | 图片总数（列表展示免扫描子表） |
| `byte_size` | `int` | `NOT NULL DEFAULT 0` | Markdown 字节大小 |
| `storage_bytes` | `bigint` | `NOT NULL DEFAULT 0` | 该任务占用的磁盘+Markdown 总字节数 |
| `expires_at` | `timestamptz` | `NOT NULL`, `index` | 过期清理时间（默认 `created_at + 30 天`） |
| `created_at` | `timestamptz` | `NOT NULL`, `idx_markdocx_jobs_owner_created` | 创建时间 |
| `updated_at` | `timestamptz` | `NOT NULL` | 最近更新时间 |

### 2.2 `markdocx_job_images`

| 字段名 | 类型 | 约束/索引 | 说明 |
| :--- | :--- | :--- | :--- |
| `id` | `uint` | `PK AUTO_INCREMENT` | 自增主键 |
| `job_id` | `varchar(64)` | `NOT NULL`, `uniqueIndex:idx_markdocx_job_img` | 关联任务 ID |
| `image_id` | `varchar(64)` | `NOT NULL`, `uniqueIndex:idx_markdocx_job_img` | 图片逻辑 ID（如 `img-001`） |
| `seq_order` | `int` | `NOT NULL DEFAULT 0`, `index` | 在文档中的顺序索引 |
| `state_json` | `text` | `NOT NULL DEFAULT '{}'` | `mdpolish.ImageState` JSON |
| `rel_path` | `varchar(512)` | `NOT NULL DEFAULT ''` | 相对 `jobs/<job_id>` 的文件路径（如 `images/img-001.png`） |
| `content_type` | `varchar(128)` | `NOT NULL DEFAULT ''` | MIME 类型 |
| `file_size` | `bigint` | `NOT NULL DEFAULT 0` | 磁盘图片字节大小 |

> 说明：单图状态（`PATCH` / `Retry` / `runBatchVLM` 回调）只需更新对应 `markdocx_job_images` 行与 `markdocx_jobs` 的 `markdown`、`preflight_json`、`progress_done`，避免在高频进度更新时重写大体积 `DocumentIR`。

---

## 3. 磁盘持久化目录与安全防线

### 3.1 目录结构

```text
<storage.data_dir>/
  └── jobs/
      └── <job_id>/
          ├── doc_ir.json.gz               # 压缩后的 DocumentIR（ImageAsset.RawBytes 标记 json:"-" 不落盘）
          ├── doc_before_polish.json.gz    # AI 排版优化前的 DocumentIR 快照（支持跨重启撤销）
          └── images/
              ├── img-001.png
              └── ...
```

### 3.2 相对路径与防穿越校验

- 数据库仅保存 `rel_path`（如 `images/img-001.png`），不保存宿主绝对路径，确保挂载卷迁移或容器重建后图片依然可读。
- 读取任意文件前均通过 `resolveSafeJobPath(jobID, relPath)`：
  1. 校验 `jobID` 非空且不含 `/`、`\`、`..`；
  2. 计算 `cleanRel := filepath.Clean(relPath)`，拒绝绝对路径或以 `..` 开头；
  3. 拼接 `fullPath := filepath.Join(jobDir, cleanRel)` 并断言 `strings.HasPrefix(fullPath, jobDir+string(filepath.Separator))`。
- 写入 `doc_ir.json.gz` 与 `doc_before_polish.json.gz` 一律采用「同目录临时文件 + `os.Rename`」原子替换。

---

## 4. 生命周期、并发锁与配额控制

### 4.1 内存运行态控制（非持久事实源）

`JobStore` 在内存中仅维护轻量的运行控制结构：
- `jobLocks map[string]*sync.Mutex`：按 `job_id` 粒度加锁，保障同一任务的并发修改串行化而不阻塞其他用户；
- `cancels map[string]context.CancelFunc`：登记独立转换版本的取消句柄，停机时统一取消并等待退出；
- `layoutPolishing map[string]bool`：防止同一任务并发触发多次 AI 排版优化。

### 4.2 启动自愈与优雅停机

- **启动自愈（`RecoverInterruptedJobs`）**：`NewJobStore` 初始化时，将数据库内残留的 `status = 'running'` 任务批量更新为 `status = 'failed'`，错误原因写入 `"服务重启导致后台转译中断，请重新上传文档或手动重试单图"`。
- **优雅停机（`Close()`）**：
  1. 停止定时清理协程；
  2. 取消所有运行中的 `cancels` 上下文；
  3. 将当前仍处于 `running` 状态的任务落库标记为 `failed`（原因同上）；
  4. **绝对不删除任何任务目录或已完成历史记录**。

### 4.3 过期清理（TTL = 30 天）

- 新建任务 `ExpiresAt = now.AddDate(0, 0, retentionDays)`（默认 `30` 天）。
- 用户可调用 `POST /api/jobs/:id/extend` 将 `ExpiresAt` 重置为 `now.AddDate(0, 0, retentionDays)`（防止无限累加）。
- `reapLoop` 默认每 `60` 分钟执行一次 `ReapExpiredOnce(time.Now())`：
  - 查询 `expires_at < now AND status != 'running'` 的过期任务列表；
  - 在任务锁内复核过期条件，事务删除个人记录和图片状态，提交后清理个人目录。随后独立检查系统原件。

### 4.4 配额与并发隔离

| 配置项 | 默认值 | 含义 | 超限响应 |
| :--- | :--- | :--- | :--- |
| `max_running_jobs` | `10` | 全局同时运行中任务上限 | `429` |
| `max_running_per_user` | `3` | 单用户同时运行中任务上限 | `429` |
| `max_jobs_per_user` | `100` | 单用户历史留存文档数量上限 | `429` |
| `max_storage_mb_per_user` | `500` | 单用户历史文档磁盘+文本占用上限（MB） | `429` |

---

## 5. 认证与前端鉴权媒体方案

1. **后端 JWT 验签**：
   - 挂载 `code-common/backend/auth.AuthMiddleware`，使用与 `code-bench` 共享的 `auth.jwt_secret` 校验 `Authorization: Bearer <token>`（纯 Claims 模式，零共享表查询依赖）。
   - 若请求无合法 Token 或 `uc.UserID == 0`，直接返回 `401 Unauthorized`。
   - 独立部署模式按需开启 `auth.standalone_mode` / `auth.password_login_enabled`，复用 `POST /api/login`（只读查询共享 `users` 表校验 bcrypt）。
2. **前端鉴权图片与导出**：
   - 图片预览与大图灯箱封装 `useAuthBlobUrl` / `<AuthImage>` 与 `useAuthAssetUrlMap`，通过 `fetch`（经 `setupFetchInterceptor` 自动附带 `Authorization`）获取响应转为 `URL.createObjectURL`，并在切换或卸载时调用 `URL.revokeObjectURL` 释放内存。
   - `.md` 与 `.zip` 导出通过 `downloadJobExport` 发起带鉴权 `fetch` 拉取 `Blob`，解析 `Content-Disposition` 中的 UTF-8 文件名后触发浏览器下载。

## 6. 全局原件与标准转换（Web）

本节扩展前述个人存储模型。单个服务进程管理同一数据库和持久卷，沿用启动时将中断工作标记失败的机制。

| 表 | 持久化职责 |
| --- | --- |
| markdocx_documents | 服务端 SHA-256 主键，原件字节数、首次及最近上传时间 |
| markdocx_conversions | 版本 UUID，原件、指纹、引擎和模型、选项、质量状态、耗时与产物大小 |
| markdocx_uploads | 每次受理的请求，保存用户、文件名、方式和版本关联，独立于个人历史清理 |
| markdocx_jobs | 增加原件与版本引用，旧记录为空，个人资源和审阅功能保持兼容 |
| markdocx_job_images | 个人图片状态与相对路径 |

1. 服务端按完整字节计算哈希。转换指纹包含文件摘要、解析和图片参数、矢量工具能力、模型端点与生成参数、提示词、术语、引擎版本。仅保存指纹及非敏感元数据。升级解析器、提示词、模型别名背后的版本或依赖时更新引擎版本。
2. 按原件加锁完成查找和任务登记，同一指纹仅允许一个运行版本。强制重转绕过已完成版本，已有同条件转换在运行时加入该版本。模型调用在锁外执行。标准状态独立演进，再同步到订阅任务，删除发起者不会取消其他人的转换。并发上限按实际转换计算，个人仍按任务计算。
3. 原件位于 `documents/<前两位>/<sha256>.docx`。版本目录 `conversions/<uuid>/` 保存只读图片与原子写入的 `result.json.gz`，包含 Markdown、IR、图片状态、排版前快照。个人目录通过硬链接共享图片，独立保存可编辑状态。命中时校验产物，缺损时重新生成。标准结果从不从个人记录反向生成。
4. 先准备文件，事务提交原件、版本、请求和个人记录。异步结果按 running → done / partial / failed 发布。仅 done 可命中。清理器按最后上传时间检查整份原件，在锁内复核个人引用和运行状态，再清理版本、原件与记录。个人空间按逻辑字节计费。
