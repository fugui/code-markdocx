# Code-Markdocx — Word (.docx) 转 Markdown & UML 转 Mermaid 工作台

面向 `code-archdoc` 与企业研发文档的轻量级、**支持原件去重、标准版本复用与个人审阅**的 `.docx → Markdown` 智能转换子系统（兼容 CLI 零数据库离线批量模式与 `code-bench` 微前端集成）。

## 核心特性

1. **纯 Go 确定性 `.docx` 解析 (`CGO_ENABLED=0`)**：
   - 基于标准库解压与 XML 流式解析，提取标题层级、有序/无序列表、合并单元格表格、代码块与行内格式。
   - 自动去噪：过滤 Word 自动目录 (TOC)、文首修订记录表、重复小图标/页眉 Logo，并保留图片前后正文上下文与图注。
   - EMF/WMF 矢量图：若环境安装 LibreOffice (`soffice`) 则自动转 PNG，未安装则在界面显式标黄提示降级。
2. **多模态 VLM 分类转译（静态 `config.yaml` 配置）**：
   - 携带所在章节路径、图注与前后文上下文调用 OpenAI-compatible 视觉接口：
     - `uml_diagram` → Mermaid (`sequenceDiagram` / `classDiagram` / `stateDiagram-v2` / `erDiagram` / `flowchart`) + 中文摘要
     - `complex_arch` → 控制节点规模的高层骨架 Mermaid + 结构化要点说明
     - `table_screenshot` → OCR 还原为 GFM Markdown 表格
     - `code_screenshot` → 识别代码块语言与格式
     - `ui_or_decorative` → 建议跳过
3. **图文对照审阅、规则排版规整与 AI 结构化排版**：
   - 左侧原图放大对照，右侧实时渲染 Mermaid；前端自动校验语法并在出错时提供「AI 一键修复」和「指令重转」。
   - 支持规则自动规整与可选 AI 排版优化（支持跨重启撤销），内建 `code-archdoc` 合规预检（512 KB 体积预警、Token 估算、零 Base64、疑似凭据提醒，支持按二级标题拆分及含原图打包导出 `.zip`）。
4. **个人工作副本与独立保留期**：
   - **Owner-Only 严格隔离**：Web 服务全面接入平台统一 JWT 鉴权（`code-common/backend/auth`），每个用户仅可见、可编辑、可导出自己上传的历史文档（非属主访问统一返回 `404`）。
   - **30 天持久化与按用户配额**：元数据与文本存 PostgreSQL（`markdocx_jobs` / `markdocx_job_images`），个人图片引用与中间 IR（`doc_ir.json.gz`）持久保存至 `storage.data_dir`，默认保留 **30 天**，支持历史文档继续审阅、顺延 30 天、检索分页及服务重启自动恢复。

5. **系统文档库（Web）**
   - 在同一可信部署内，每次上传完整 DOCX，服务端使用 SHA-256 去重。相同原件、转换选项、术语、模型和引擎版本复用完整标准结果，并发上传共享执行。支持强制重转，失败和降级版本不作为命中结果。
   - 每次上传创建独立工作副本，个人的重试、编辑和删除互不影响。删除个人记录后，系统原件、标准版本和上传记录仍按最近上传时间保留，`storage.asset_retention_days` 默认 365 天，存在任务引用时继续保留。
   - `markdocx_admin` 和 `super_admin` 可在「文档管理」只读查询全部原件索引、标准结果与图片、转换记录和统计。个人副本仍仅属主可见。旧任务保留原功能，重新上传后才有原件索引。

## 快速开始

### 1. 构建与启动 Web 工作台

部署前请核对[升级与原件留存说明](docs/06-ops/01-deployment-and-migration.md)。使用单服务进程以及支持硬链接的本地持久卷。

```bash
cp config.yaml.example config.yaml
# 编辑 config.yaml 填入：
# - database.*（与 code-bench 共享 PostgreSQL，服务仅迁移 markdocx_* 自有表）
# - auth.jwt_secret（接入 code-bench 时必须保持完全一致）
# - vlm.base_url / vlm.api_key / vlm.model

make build
./code-markdocx-server -config config.yaml
```

- 集成到 `code-bench`：在 `code-bench/config.yaml` 的 `gateways` 注册 `markdocx: { url: "http://127.0.0.1:8105", ... }`，确保两端 `auth.jwt_secret` 与 `database` 配置对齐。
- 独立访问：`http://127.0.0.1:8105`（需开启 `auth.standalone_mode: true` 并配置共享库 `users` 表）。

### 2. CLI 离线批量转换、Frontmatter 与门禁校验（零数据库、零登录依赖）

```bash
# 环境自检（配置 / VLM 网关连通 / soffice / 目录可写 / 样例试转）
./code-markdocx-server doctor --config config.yaml

# 单文件转换（注意选项须写在输入文件之前；自动落盘 assets/、Content-Hash 命名、可选 Frontmatter 与拆分）
./code-markdocx-server convert --config config.yaml --with-frontmatter --review-html review.html -o arch.md arch.docx

# 仅提取纯文本与保留原图（不调 VLM）
./code-markdocx-server convert --no-vlm -o arch.md arch.docx

# 清单驱动批量转换（默认预检存在 error 即返回退出码 2 中止，支持断点续跑与 verify 门禁）
./code-markdocx-server batch --manifest manifest.csv --source-root /src --out-root /out \
  --config config.yaml --with-frontmatter --with-verify --with-review

# 单独注入 Frontmatter / 执行门禁校验（默认要求存在 YAML Frontmatter）/ 文件名去版本化
./code-markdocx-server frontmatter --in /out --template fm-template.yaml
./code-markdocx-server verify --config config.yaml --path /out --report verify-report.json
./code-markdocx-server normalize-name "XY MC V100R001C00 设计说明书_V2.0.docx"
```

- **权威 Manifest CSV v1**（最小仅需 `input,output_dir` 两列，完整规范见 [03-sdd-cli-batch-and-gate.md](docs/02-design/03-sdd-cli-batch-and-gate.md)）：
  ```csv
  input,output_dir
  docs/architecture.docx,out/arch
  data/4plus1.xlsx,out/arch
  ```
- **统一退出码**：`0` 通过；`1` 运行失败或门禁 error；`2` 参数/配置/清单错误；`3` 严格模式（`--strict`）下仅存在 warn。
- **架构决策与设计文档**：[02-adr-cli-batch-pipeline.md](docs/02-design/02-adr-cli-batch-pipeline.md)、[03-sdd-cli-batch-and-gate.md](docs/02-design/03-sdd-cli-batch-and-gate.md)。

## 质量门禁

```bash
make lint-arch   # 校验 pkg/* 零 Web/DB 框架依赖与前端弹层安全规范
make test        # 运行 Go 全量单测 (-race，建议设置 TEST_DB_DSN) 与前端纯函数单测
make lint        # TypeScript 严格检查与 ESLint
make build       # 构建前端联邦模块与 CGO_ENABLED=0 单二进制
```
