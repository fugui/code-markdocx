# SDD：CLI 批量转换、Frontmatter 注入与门禁校验系统设计

> 版本：v1.0（2026-12-26）  
> 关联 ADR：[02-adr-cli-batch-pipeline.md](02-adr-cli-batch-pipeline.md)

---

## 1. CLI 子命令体系与统一退出码

| 子命令 | 用途 |
| :--- | :--- |
| `convert` | 单文件转换（`.docx` / `.xlsx`；`.doc` / `.xls` 自动走 soffice 预转），支持资产落盘、缓存、打码、拆分、审阅 HTML |
| `batch` | 清单驱动批量转换：清单预检 → 并发转换 → 断点续跑 → 可选打码/Frontmatter/拆分/审阅 HTML/verify 门禁 |
| `frontmatter` | 对单个或目录下 `.md` 文件注入/更新结构化 YAML Frontmatter |
| `verify` | 对单个或目录下 `.md` 文件执行安全与质量门禁，输出 `verify-report.json` |
| `doctor` | 环境自检（配置解析、VLM 1×1 PNG 连通探测、soffice 探测、输出目录可写、磁盘检查、内置样例 `.docx` 试转） |
| `normalize-name` | 文件名去版本化与版本串提取（输出 JSON `{clean, base_clean, ext, versions}`） |
| `version` | 输出版本信息 |
| `serve`（默认） | 启动 Web 工作台 HTTP 服务 |

### 统一退出码

| 退出码 | 含义 |
| :---: | :--- |
| `0` | 成功且无门禁 error（非 `--strict` 时允许存在 warn） |
| `1` | 运行失败，或存在门禁 error 级违规 |
| `2` | CLI 参数错误、显式 `--config` 缺失或配置非法、Manifest 格式错误 |
| `3` | 开启 `--strict` 且无 error，但存在 warn 级违规 |

> 配置优先级：**行级 `options` > 显式 CLI flag > `config.yaml` > 内置默认值**。显式传入的 `--config` 若不存在或解析失败，直接返回退出码 `2`。

---

## 2. 权威 Manifest CSV v1 契约（供调用方对齐）

### 2.1 格式要求
- 支持 `.csv`（UTF-8 with BOM 或无 BOM，标准 RFC 4180 引号转义，保留引号内空格与末尾空格）与 `.jsonl`。
- **最小必填列仅 2 列**：`input`、`output_dir`。其余列均为可选。

### 2.2 列定义

| 列名 | 必填 | 默认值 | 说明 |
| :--- | :---: | :--- | :--- |
| `input` | 是 | — | 源文档路径（可为相对 `--source-root` 的路径，或绝对路径；支持 `.docx`/`.xlsx`/`.doc`/`.xls`） |
| `output_dir` | 是 | — | 目标输出目录（可为相对 `--out-root` 的路径，或绝对路径） |
| `id` | 否 | 行号（从 1 开始） | 行唯一标识，用于 `batch-state.json` 与 `batch-report.csv` 追踪 |
| `output_file` | 否 | 去版本化源文件名 + `.md` | 输出文件名（仅文件名或相对 `output_dir` 的安全子路径，禁止 `..` 与绝对路径） |
| `action` | 否 | `convert` | `convert` 执行；`review` 仅在 `--include-review` 时执行；`skip` / `defer` 跳过并记录原因 |
| `source_root` | 否 | 全局 `--source-root` | 按行覆盖源根路径（适合多棵源树） |
| `title` | 否 | 首个 H1 → 去版本化文件名 | Frontmatter `title` 覆盖值 |
| `layer` | 否 | 空 | Frontmatter `layer`（如 `product`/`subsystem`/`module`） |
| `doc_type` | 否 | 空 | Frontmatter `doc_type`（如 `ssds`/`sfds`/`xlsx`） |
| `target_repo` | 否 | 空 | Frontmatter `target_repo` |
| `tags` | 否 | `[]` | 逗号或分号分隔的标签列表 |
| `options` | 否 | 空 | 分号分隔的 `k=v` 行级覆盖项，支持：`strip_cover`, `strip_toc`, `strip_revision_table`, `glossary_file`, `sheets`, `header_rows`, `split_dir`, `keep_policy`, `asset_naming`, `no_vlm`, `redact`, `ai_layout`, `max_rows`, `max_cols` |
| `notes` | 否 | 空 | 备注信息（原样写入报告） |

### 2.3 最小 2 列示例

```csv
input,output_dir
docs/architecture.docx,out/arch
data/4plus1.xlsx,out/arch
```

### 2.4 完整列示例

```csv
id,input,output_dir,output_file,action,source_root,title,layer,doc_type,target_repo,tags,options,notes
1,SS16-MC/SSDS_V2.0.docx,arch-subsys-mc/docs,subsystem-architecture.md,convert,/data/dbox,,subsystem,ssds,arch-subsys-mc,"mc,arch",strip_cover=true,P0 核心
2,SS16-MC/4plus1.xlsx,arch-subsys-mc/docs,architecture-4plus1.md,convert,/data/dbox,MC 4+1 架构视图,subsystem,xlsx,arch-subsys-mc,mc,"sheets=all;header_rows=1",点名表格
```

> 禁止路径穿越：`output_dir`（相对模式）与 `output_file` 中不得含 `..`、NUL 字符或越界盘符；同一批内禁止两个有效行输出到完全相同的目标文件路径。

---

## 3. 配置与外置规则文件

### 3.1 `config.yaml` 新增配置段

```yaml
vlm:
  global_max_concurrency: 0  # batch 多 worker 共享的 VLM 全局并发上限；0 表示回退 max_concurrency
  cache_dir: ""              # 本地 VLM 响应缓存目录（留空不启用）

convert:
  assets:
    naming: hash             # hash | sequence（CLI 默认 hash，Web 保持 sequence）
    keep_policy: auto        # auto | all | none
  redact: false              # 自动脱敏开关
  glossary_file: ""          # 批量/CLI 场景术语表文件路径
  zip_max_files: 2000
  zip_max_single_entry_mb: 50
  zip_max_total_mb: 200

batch:
  workers: 2
  fail_on_verify: true
  state_file: "batch-state.json"
  report: "batch-report.csv"

xlsx:
  enabled: true
  max_rows: 2000
  max_cols: 40
  merge_style: top_left      # top_left | fill | fill_marked

frontmatter:
  template_file: ""          # 可选 fm-template.yaml 路径

verify:
  rules_file: ""             # 可选 rules.yaml 路径
  fail_on: error             # error | warn
```

### 3.2 `fm-template.yaml` 模板

支持有序 YAML 映射与 `{{var}}` 占位符：`{{title}}`、`{{source_path}}`、`{{source_version}}`、`{{target_repo}}`、`{{doc_type}}`、`{{layer}}`、`{{converted_at}}`、`{{converted_by}}`、`{{source_sha256}}`、`{{tags}}`。未指定模板时使用默认结构：

```yaml
title: "{{title}}"
status: imported
layer: "{{layer}}"
doc_type: "{{doc_type}}"
source_path: "{{source_path}}"
source_version: "{{source_version}}"
target_repo: "{{target_repo}}"
converted_at: "{{converted_at}}"
converted_by: "{{converted_by}}"
source_sha256: "{{source_sha256}}"
tags: "{{tags}}"
```

### 3.3 `rules.yaml` 门禁规则

```yaml
allowlist:
  - 'example\.com'
  - 'YOUR_[A-Z0-9_]+'
  - '<[^>]+>'
binary_extensions: [".docx", ".doc", ".xlsx", ".xls", ".pptx", ".ppt", ".zip", ".7z", ".emmx", ".chm"]
require_frontmatter: true
check_empty_sections: false
required_frontmatter: ["title", "status"]
allowed_statuses: ["draft", "imported", "active"]
fail_on_redacted_critical: false
max_bytes: 524288            # 未显式设置时继承 config.yaml 的 convert.ref_doc_max_bytes
max_html_table_line_bytes: 4096
low_confidence_ratio_warn: 0.3  # 在 batch --with-verify 中生效
rules:
  - id: employee_id
    severity: warn
    pattern: '\bEMP-\d{6}\b'
    description: "疑似工号"
    critical: false
    redact: true
```

---

## 4. 状态与报告产物

| 文件 | 编码 | 用途 |
| :--- | :--- | :--- |
| `batch-state.json` | UTF-8 JSON | 断点续跑状态（`version`, `rows[id]` 含 `status`, `output`, `error`, `attempts`, `source_sha256`, `converted_at`, `updated_at`） |
| `batch-report.csv` | UTF-8 with BOM | 人工评审与迁移审计对照表（`id,input,output,status,duration_ms,images_total,images_done,images_failed,images_kept_original,mermaid_blocks,byte_size,verify_errors,verify_warnings,error,notes`） |
| `verify-report.json` | UTF-8 JSON | `{summary: {files, errors, warnings}, files: [{file, errors[], warnings[], stats}]}` |
| `redact-audit.csv` | UTF-8 with BOM | `{file,line,rule_id,severity,masked_snippet}` |
| `review/<id>.html` + `review/index.html` | UTF-8 HTML | 单篇离线图文对照审阅页与批汇总入口 |
