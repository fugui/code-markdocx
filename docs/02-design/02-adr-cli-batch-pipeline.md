# ADR：CLI 批量转换、Frontmatter 与门禁校验流水线

> 状态：已采纳（2026-12-26）  
> 适用范围：`code-markdocx` CLI 离线转换引擎与 `pkg/*` 纯引擎包（Web 工作台行为保持兼容）

---

## ADR-001：纯引擎边界与配置驱动通用性

- **背景**：迁移需求涉及特定项目（DBox → `archdocs`）的目录结构、Frontmatter 字段与密钥规则，而 `code-markdocx` 是面向多团队复用的通用转换工具，且仓库通过 `make lint-arch` 强制保障 `pkg/*` 零 Web/DB/`code-common` 依赖。
- **决策**：
  1. 全部新增引擎能力（`pathutil`、`xlsxparser`、`nameutil`、`frontmatter`、`gate`、`batch`）均落在 `pkg/*`，仅依赖 Go 标准库、`gopkg.in/yaml.v3` 与 `golang.org/x/sync`。
  2. 特定项目的字段规范、规则正则、白名单、版本号模式均通过外置 YAML 配置驱动，不在代码内硬编码单项目业务规则。
  3. 严禁提供「扫描目录全量转换」模式，批处理严格由 Manifest 清单驱动。
- **后果**：工具可复用于任意文档迁移项目，同时单测无需启动数据库或 HTTP 服务即可快速运行。

## ADR-002：权威 Manifest CSV v1 契约

- **背景**：历史文档来源多样，需要一个清晰、最小化且跨 Excel/脚本友好的清单契约，由 `code-markdocx` 侧定义权威格式。
- **决策**：
  1. 支持 CSV（自动兼容 UTF-8 BOM 与无 BOM，保留引号内空格与末尾空格）和 JSONL。
  2. **最小必填仅 2 列**：`input`（源文件路径，可为相对路径配合 `--source-root` 或绝对路径）与 `output_dir`（目标输出目录，可为相对路径配合 `--out-root` 或绝对路径）。
  3. 可选列：`id`、`output_file`、`action`（`convert|review|skip|defer`，默认 `convert`）、`source_root`、`title`、`layer`、`doc_type`、`target_repo`、`tags`、`options`（`k=v;` 分号分隔）、`notes`。
  4. 缺省 `output_file` 时经 `nameutil.NormalizeFilename` 自动去版本化并拼 `.md`。
  5. 预检存在任意 `error`（含重复目标路径）时默认返回退出码 `2` 并中止，绝不静默覆盖；`--skip-preflight-errors` 时跳过全部涉及错误的行（包括重复目标的所有冲突行）。
- **后果**：调用方只需维护 `input,output_dir` 即可启动批处理，复杂迁移场景可逐步补充元数据列。

## ADR-003：图片资产落盘、Content-Hash 命名与共享目录并发安全

- **背景**：此前 CLI 从未将 `PreparedData` 写出到磁盘，导致 MD 引用 `assets/...` 全部死链；`unsupported_vector` 无 PNG 数据无法落盘；多文档共享 `assets/` 目录时存在并发写冲突与误删风险。
- **决策**：
  1. 预处理阶段始终计算 `PreparedSHA256` 与 `AssetFilename`；CLI 默认采用 `hash` 命名（`img-<sha256前12位>.png|.jpg`），Web 端默认保持 `sequence` 向后兼容。
  2. `keep_policy` 支持 `auto|all|none`，复用并下沉 `ImageState` 判定逻辑到 `pkg/mdpolish`；`PreSkipped`（小图标/重复 Logo）与 VLM 跳过严格区分；`unsupported_vector` 因无栅格数据绝不置 `KeepOriginal=true`，避免制造死链。
  3. 写盘统一走临时文件 + 原子 `os.Rename`；`--split-dir` 拆分时同步复制正文实际引用的 `assets/` 文件到拆分目录。
  4. 单篇转换绝不清理孤儿资产，孤儿检测仅在 `verify` 目录级聚合阶段报告。
- **后果**：消除死链、支持多文档安全共享 `assets/` 目录、保证资产名在重跑间稳定无 MR 噪音。

## ADR-004：本地 VLM 磁盘缓存 + 原子状态文件 + 全局并发限流

- **背景**：开启 VLM 时模型输出具非确定性，单纯重跑无法逐字节一致；两层并发（`batch.workers × vlm.max_concurrency`）易打爆内网网关；直接覆写 `batch-state.json` 在中途被 kill 时易损坏。
- **决策**：
  1. `pkg/vlm` 新增 `DiskCache`，以 `sha256(imageBytes|model|promptVersion|glossary|extraSystemPrompt)` 为键原子缓存 `*VLMResult`。
  2. `pkg/vlm.Client` 支持进程级 `MaxGlobalConcurrency` 信号量；`batch` 多 worker 共享同一个 Client，`batch.workers` 仅控制本地解析与 IO 并发。
  3. `batch-state.json` 并发互斥 + 同目录临时文件原子 rename 落盘，支持断点续跑（`done` 且 `source_sha256` 未变且目标文件存在则跳过，保留首次 `converted_at`）。
- **后果**：在调整 Frontmatter/规则/拆分策略后重跑既快又能达到真正的输出幂等；彻底消除网关并发放大效应。

## ADR-005：基于 `yaml.Node` 的结构化 Frontmatter 注入

- **背景**：Windows 路径反斜杠 `\`、标题内冒号 `:` 或双引号 `"` 在纯文本模板拼接 YAML 时极易产生非法 YAML。
- **决策**：
  1. 使用 `gopkg.in/yaml.v3` 的 `yaml.MappingNode` 按模板顺序构建并序列化 YAML。
  2. `source_path` 统一经 `pathutil.NormalizeSlash` 转为 `/`。
  3. 已有 Frontmatter 默认跳过，`--overwrite` 时合并更新并默认保留原 `converted_at`（除非 `--force-date`）。
  4. `--split-dir` 拆分后的每个子 `.md` 均独立注入 Frontmatter（标题附带子章节名）。
- **后果**：保证任意路径与标题均产出合法且字段顺序稳定的 YAML Frontmatter。

## ADR-006：外置规则门禁 `verify` 与 `SecretRedactor`

- **背景**：原有 `preflight.Analyze()` 仅告警不阻断，且 `if ... else if ...` + `FindString` 存在单行漏报缺陷；全文扫描二进制后缀会误报 Frontmatter 的 `source_path` 与普通文字说明；示例代码易触发密钥误报。
- **决策**：
  1. 修复 `preflight.Analyze()` 改为逐规则 `FindAllString` 扫描。
  2. 新建 `pkg/gate`，内置默认 5 条规则，支持外置 `rules.yaml` 扩充规则与 `allowlist` 白名单正则。
  3. 二进制引用检查（`V-BINARY-REF`）跳过 Frontmatter，仅检查 Markdown 链接/图片目标和 HTML `src`/`href`。
  4. `SecretRedactor` 命中替换 `[REDACTED:<rule-id>]` 并导出带 UTF-8 BOM 的审计 CSV；支持配置 `fail_on_redacted_critical` 控制脱敏后 critical 命中是否仍阻断。
  5. 统一 CLI 退出码：`0` 通过、`1` 存在 error、`2` 参数/配置错误、`3` 严格模式仅 warn。
- **后果**：CI/MR 流水线可直接消费 `verify-report.json` 与退出码，误报率可控。

## ADR-007：纯 Go 标准库流式 OOXML `pkg/xlsxparser`

- **背景**：需按清单点名转换约 15 个 `.xlsx` 文档，并严格保留事件码等前导零、处理合并单元格与公式缓存值；当前环境离线且需保持低依赖与 `CGO_ENABLED=0`。
- **决策**：
  1. 不引入重型外部依赖，采用与 `pkg/docxparser` 同构的纯 Go OOXML 解析器 `pkg/xlsxparser`（复用安全 Zip 限制与 OLE2 魔数检测）。
  2. 支持 `sharedStrings`（含富文本）、`styles.xml` 纯零填充格式（如 `0000`）前导零补齐、公式 `<v>` 缓存值、合并单元格 `<mergeCells>`、按 sheet 筛选、`MaxRows` 截断与 `MaxCols` 超限降级 TSV 代码块。
- **后果**：零新增三方依赖、离线可编译、自带解压炸弹防护，完全满足迁移需求。

## ADR-008：大文件按需 Seek 读取、Mermaid 自动修复与 Windows 加固

- **背景**：`OpenSafeZipFile` 一次性 `os.ReadFile` 会放大内存峰值；Windows 存在长路径（>260）、末尾空格文件名、`file://C:\...` LibreOffice URI 错误；VLM 偶发 Mermaid 语法瑕疵。
- **决策**：
  1. `OpenSafeZipFile` 改用 `pathutil.OpenSafe` + `zip.NewReader(f, size)` 按需 seek 读取，并支持 `ZipLimits` 配置化；识别 0 字节文件与 OLE2 魔数给出清晰错误。
  2. Windows 下 `pathutil` 对超长路径或含末尾空格/点号的段自动转 `\\?\`（含 `\\?\UNC\`）路径；LibreOffice Profile 目录经 `pathutil.ToFileURI` 转标准 `file:///C:/...` 并对源文档拷贝至 ASCII 短临时文件名再执行 `soffice --headless`。
  3. 转换后执行 `mdpolish.ValidateMermaid` 语法粗检；若启用 VLM 且失败则自动调 1 次 `Client.RepairImage`（附具体错误），仍失败再由 `keep_policy=auto` 降级保留原图。
- **后果**：显著降低大文件解析内存、根除 Windows 文件系统与 LibreOffice 兼容隐患，并提升 Mermaid 可渲染率。
