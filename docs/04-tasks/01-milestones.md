# 04 - 分阶段 SDD + TDD 实施里程碑

## 阶段执行纪律

每一阶段必须闭环完成以下流程后，方可进入下一阶段：
1. 设计/规范核对
2. TDD 测试先行（Red -> Green -> Refactor）
3. 自检 Diff 与质量门禁（`make lint-arch` / `make lint` / `TEST_DB_DSN=... make test` / `make build`）
4. 按 Conventional Commits 提交（简体中文）并推送 `git push origin main`

---

## Stage 0：SDD 规格与架构设计（当前阶段）

- **交付物**：
  - `docs/01-features/01-user-isolation-and-persistence.md`
  - `docs/02-design/01-architecture-and-storage.md`
  - `docs/03-api/01-api-contract.md`
  - `docs/04-tasks/01-milestones.md`
- **验收标准**：四份文档字段名、配置项、路由路径、30 天默认保留期、Owner-Only 隐私规则完全一致；提交并推送至 `origin/main`。

---

## Stage 1：配置升级 + PostgreSQL 模型 + 持久化 `JobStore`

- **主要变更**：
  - `config/config.go`、`config.yaml.example`、`config/config_test.go`
  - `models/job.go`、`models/db.go`
  - `server/job_store.go`、`server/job_store_test.go`
  - `main.go` 与 `server/handlers.go` 适配存储层
- **TDD 测试矩阵**：
  - 默认配置与 `temp_dir` 向后兼容回退测试
  - 跨重启持久化恢复（含图片文件、`DocumentIR`、AI 排版撤销快照、`Close()` 不删数据）
  - 异常残留 `running` 任务启动自愈为 `failed`
  - 属主隔离（`owner_user_id` 越权全部返回 `ErrJobNotFound`）
  - 30 天默认 TTL 与过期清理（`ReapExpiredOnce` 清理磁盘与 DB，不误删 `running`）
  - 单用户并发/数量/存储配额互不挤占、分页搜索筛选、路径穿越防护

---

## Stage 2：统一 JWT 鉴权、全路由防越权、分页与顺延 API、审计日志

- **主要变更**：
  - `server/auth.go`、`server/auth_test.go`
  - `server/handlers.go`、`server/handlers_test.go`、`main.go`
- **TDD 测试矩阵**：
  - 缺失/伪造/错签/过期 JWT 访问受保护路由全返回 `401`
  - 免密 `/api/health`、`/api/auth/config` 正常返回，`/api/auth/me` 返回用户信息
  - 跨用户（含 `super_admin`）IDOR 越权矩阵测试：对列表/详情/图片/编辑/批量原图/重转/排版/撤销/顺延/导出/删除全覆盖，非属主全部 `404`
  - 分页、关键字、状态过滤、顺延 30 天（`POST /api/jobs/:id/extend`）、`Cache-Control: private, no-store` 与 UTF-8 `Content-Disposition` 校验
  - 独立模式 `POST /api/login` 开关校验与审计中间件联动
  - CLI `convert` 离线零 DB/零鉴权回归验证

---

## Stage 3：前端鉴权媒体下载、历史文档工作台、运维文档与全量验收

- **主要变更**：
  - `frontend/src/utils/markdocxUtils.ts` & `markdocxUtils.test.ts`
  - `frontend/src/types/api.ts`、`frontend/src/api/client.ts`
  - `frontend/src/hooks/useAuthBlobUrl.ts`、`frontend/src/components/AuthImage.tsx`
  - `frontend/src/components/ImageReviewCard.tsx`、`frontend/src/components/PreflightBanner.tsx`
  - `frontend/src/pages/WorkbenchPage.tsx`、`frontend/src/pages/JobsPage.tsx`
  - `frontend/src/menu.ts`、`frontend/src/App.tsx`、`frontend/src/styles/markdocx.css`
  - `Dockerfile`、`README.md`、`docs/06-ops/01-deployment-and-migration.md`
- **TDD 与门禁矩阵**：
  - 纯函数单测：剩余保留期格式化、`Content-Disposition` 文件名解析、配额百分比计算
  - 全量门禁：`make lint-arch` + `make lint`（含 OverlayGuard + `tsc` + `eslint`）+ `TEST_DB_DSN=... make test`（零 SKIP）+ `make build`
  - CLI 冒烟：`./code-markdocx-server version`、`./code-markdocx-server convert --help`

## 全局文档与标准转换

1. 补充集成测试，验证重命名、多人并发合并、个人修改和删除、模型失败再试、参数版本分离、强制重转、跨重启和独立过期。
2. 迁移自有表，接入原件与转换版本存储，兼容存量任务，保留个人配额与鉴权。
3. 验证管理员和普通用户权限矩阵、版本预览及统计，接入双模式管理页面，更新上传和删除提示。
4. 运行隔离数据库测试、前端测试、架构检查、静态检查与生产构建。
