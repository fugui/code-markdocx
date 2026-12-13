# 03 - API 接口契约规范

> 除显式标注「免密」的接口外，其余所有 `/api/*` 接口均强制校验 `Authorization: Bearer <JWT>`；任务接口均执行严格 `owner_user_id` 属主过滤，非属主访问他人任务统一返回 `404`。

---

## 1. 免密公共与认证接口

### 1.1 `GET /api/health`（免密）
返回服务健康状态、能力探针与保留策略参数。

```json
{
  "status": "ok",
  "version": "v0.1.0",
  "commit_id": "a8afc58",
  "build_time": "2026-12-02T13:00:00Z",
  "full_version": "v0.1.0 (a8afc58)",
  "vlm_configured": true,
  "vlm_model": "gpt-4o",
  "soffice_available": true,
  "max_upload_mb": 50,
  "ref_doc_max_bytes": 524288,
  "retention_days": 30,
  "asset_retention_days": 365,
  "auth_required": true,
  "standalone_mode": false,
  "max_jobs_per_user": 100,
  "max_storage_mb_per_user": 500
}
```

### 1.2 `GET /api/version`（免密）
由 `code-common/backend/server` 自动注册，返回版本指纹。

### 1.3 `GET /api/auth/config`（免密）
供独立运行模式下 `@code/common` `<UnifiedLogin>` 组件读取登录能力开关：

```json
{
  "oauth2_enabled": false,
  "password_login_enabled": false,
  "standalone_mode": false
}
```

### 1.4 `POST /api/login`（免密，按开关启用）
- 仅当 `auth.standalone_mode || auth.password_login_enabled` 且数据库存在 `users` 表时允许账密登录；否则返回 `403`。
- 入参：`{ "username": "...", "email": "...", "password": "..." }`。
- 成功返回：`{ "token": "<JWT>", "user": { ... } }`。

---

## 2. 受保护接口（需 JWT）

### 2.1 `GET /api/auth/me`
返回当前登录用户上下文：

```json
{
  "user_id": 101,
  "username": "alice@company.com",
  "name": "Alice",
  "email": "alice@company.com",
  "employee_id": "E1001",
  "roles": ["user"]
}
```

### 2.2 `GET /api/jobs`
查询当前登录用户的历史文档列表（支持分页、关键字搜索、状态过滤，并返回个人配额）。

- **Query 参数**：
  - `page`：页码，默认 `1`
  - `page_size`：每页条数（建议 `15/25/50/100`，上限 `100`，默认 `25`）
  - `q`：文件名模糊搜索关键字
  - `status`：状态筛选（`running` | `done` | `failed`）
- **响应 `200 OK`**：

```json
{
  "jobs": [
    {
      "id": "uuid",
      "filename": "架构设计.docx",
      "status": "done",
      "created_at": "2026-12-02T12:00:00Z",
      "expires_at": "2027-01-01T12:00:00Z",
      "progress_done": 3,
      "progress_total": 3,
      "image_count": 3,
      "byte_size": 24512,
      "storage_bytes": 182400,
      "noise_stats": {
        "stripped_toc_blocks": 1,
        "stripped_cover_blocks": 0,
        "stripped_revision_tables": 1
      }
    }
  ],
  "total": 1,
  "page": 1,
  "page_size": 25,
  "quota": {
    "used_jobs": 1,
    "max_jobs": 100,
    "used_bytes": 182400,
    "max_bytes": 524288000,
    "retention_days": 30
  }
}
```

### 2.3 `POST /api/jobs`
上传 `.docx` 并创建转换任务，自动绑定当前 `UserID` 为属主，`expires_at = now + 30 天`。
- 请求：`multipart/form-data`（`file`, `glossary`, `strip_toc`, `strip_cover`, `strip_revision_table`, `skip_vlm`, `keep_unconverted_originals`, `ai_layout_polish`, `force_reconvert`）。
- 响应：`201 Created`，返回 `JobDetail`。
- 错误码：
  - `400`：非 `.docx` 或解析失败
  - `401`：未认证
  - `413`：超出 `max_upload_mb`
  - `429`：并发运行超限或用户历史配额/存储空间超限

### 2.4 `GET /api/jobs/:id`
获取当前用户所属任务完整详情（`JobDetail`）。非属主或已过期返回 `404`。

### 2.5 `DELETE /api/jobs/:id`
删除当前用户所属任务（清理个人数据库记录与工作目录，共享转换继续执行）。非属主返回 `404`。
- 响应：`200 OK` `{ "deleted": true }`。

### 2.6 `POST /api/jobs/:id/extend`
将当前用户所属任务的保留截止时间重置顺延为 `now + retention_days`（默认 30 天）。非属主返回 `404`。
- 响应：`200 OK`

```json
{
  "id": "uuid",
  "expires_at": "2027-01-01T12:00:00Z",
  "retention_days": 30
}
```

### 2.7 `GET /api/jobs/:id/images/:img_id`
获取当前用户所属任务的单张原图文件。非属主或不存在返回 `404`。
- 响应头：`Cache-Control: private, no-store`、`Content-Type: image/*`。

### 2.8 `PATCH /api/jobs/:id/images/:img_id`
修改单图转译内容或切换跳过/引用原图，并实时重组装 Markdown 与预检报告。非属主返回 `404`。

### 2.9 `POST /api/jobs/:id/images/keep-originals`
批量切换图片“引用原图”状态。非属主返回 `404`。

### 2.10 `POST /api/jobs/:id/images/:img_id/retry`
带错误/指令重转单张图片。非属主返回 `404`。

### 2.11 `POST /api/jobs/:id/layout-polish` 与 `POST /api/jobs/:id/layout-polish/revert`
执行或撤销 AI 结构化排版优化（跨重启支持撤销）。非属主返回 `404`，任务运行中或排版中返回 `409`。

### 2.12 `GET /api/jobs/:id/export`
导出 `.md` 或 `.zip`（支持 `?split=true`、`?bundle=true`）。非属主返回 `404`。
- 响应头：
  - `Cache-Control: private, no-store`
  - `Content-Disposition: attachment; filename="..."; filename*=UTF-8''...`
  - `Access-Control-Expose-Headers: Content-Disposition`

## 3. 转换复用和管理员接口

`POST /api/jobs` 增加可选表单字段 `force_reconvert=true`，默认复用。仍返回 201 与独立 JobDetail，命中可直接返回 done。仅允许实际上传。个人删除和到期均不直接删除系统原件。

以下 GET 接口要求 JWT 和 `markdocx_admin` 或 `super_admin`。未登录返回 401，非管理员返回 403，资源不存在返回 404。列表支持 page、page_size（默认 25，最大 100）、q，响应为 items、total。无管理写入或导出接口。

| 路径 | 内容 |
| --- | --- |
| /api/admin/documents | 按原件列出文件大小、代表文件名、哈希、上传人数、次数、版本数和时间，支持任意历史文件名搜索 |
| /api/admin/documents/:id | 原件信息与标准版本列表 |
| /api/admin/uploads | 上传记录，可按 document_id 筛选，支持用户名和文件名搜索。方式为 new、hit、joined、forced、legacy |
| /api/admin/conversions/:id | 标准 Markdown 与图片状态，排除个人修改 |
| /api/admin/conversions/:id/images/:image | 鉴权图片预览 |
| /api/admin/stats | 原件数、上传和实际转换次数、命中与合并次数、累计上传、原件及产物字节数 |
