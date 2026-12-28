package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"code-markdocx/pkg/batch"
	"code-markdocx/pkg/frontmatter"
	"code-markdocx/pkg/gate"
	"code-markdocx/pkg/mdpolish"
)

func RunConvert(args []string) int {
	fs := flag.NewFlagSet("convert", flag.ContinueOnError)
	cfgPath := fs.String("config", "config.yaml", "配置文件路径")
	outPath := fs.String("o", "", "输出 Markdown 文件路径（默认同目录同名 .md）")
	glossary := fs.String("glossary", "", "可选项目术语提示")
	glossaryFile := fs.String("glossary-file", "", "可选术语表文件路径")
	noVLM := fs.Bool("no-vlm", false, "跳过 VLM 识图（仅提取文本结构与图片保留）")
	reviewHTML := fs.String("review-html", "", "可选输出离线图文对照审阅 HTML 文件路径")
	splitDir := fs.String("split-dir", "", "当超出单篇体积上限时，自动按二级标题拆分输出到目录（同步 assets 与 Frontmatter）")
	stripTOC := fs.Bool("strip-toc", true, "剔除 Word 自动目录")
	stripCover := fs.Bool("strip-cover", false, "剔除首个标题前的封面内容")
	stripRev := fs.Bool("strip-revision-table", true, "剔除文首修订记录表")
	aiLayout := fs.Bool("ai-layout", false, "可选调用 LLM 对文档块进行结构化排版优化")
	keepPolicy := fs.String("keep-policy", "", "图片保留策略: auto | all | none（默认读取 config.yaml）")
	assetNaming := fs.String("asset-naming", "", "资产命名策略: hash | sequence（默认读取 config.yaml）")
	cacheDir := fs.String("cache-dir", "", "可选本地 VLM 响应缓存目录")
	redact := fs.Bool("redact", false, "自动打码疑似密钥并输出审计 CSV")
	auditCSV := fs.String("audit-csv", "", "脱敏审计 CSV 输出路径（启用 --redact 时可选）")
	rulesFile := fs.String("rules", "", "可选门禁/脱敏规则 YAML 路径")
	withFM := fs.Bool("with-frontmatter", false, "自动注入 YAML Frontmatter")
	fmTplPath := fs.String("fm-template", "", "可选 Frontmatter 模板 YAML 路径")
	sheets := fs.String("sheets", "", "转换 .xlsx 时指定工作表（逗号分隔，或 all）")
	headerRows := fs.Int("header-rows", 0, "转换 .xlsx 时表头行数（0 自动探测）")
	mergeStyle := fs.String("merge-style", "", "转换 .xlsx 时合并单元格策略: top_left | fill | fill_marked")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "用法: code-markdocx-server convert [选项] <input.docx|.xlsx|.doc|.xls>")
		fs.PrintDefaults()
		return 2
	}
	if fs.NArg() > 1 {
		printErr("参数错误: 检测到多余位置参数 %v（注意：所有选项 flag 必须写在输入文件之前，例如 convert -o out.md input.docx）", fs.Args()[1:])
		return 2
	}

	inputPath := fs.Arg(0)
	cfg, err := loadCLIConfig(fs, *cfgPath)
	if err != nil {
		printErr("加载配置失败: %v", err)
		return 2
	}

	gFile := *glossaryFile
	if !flagVisited(fs, "glossary-file") {
		gFile = cfg.Convert.GlossaryFile
	}
	glossaryText, err := loadGlossary(*glossary, gFile)
	if err != nil {
		printErr("%v", err)
		return 2
	}

	rFile := *rulesFile
	if !flagVisited(fs, "rules") {
		rFile = cfg.Verify.RulesFile
	}
	rules, err := gate.LoadRuleConfig(rFile)
	if err != nil {
		printErr("加载规则失败: %v", err)
		return 2
	}
	if !rules.MaxBytesExplicit && cfg.Convert.RefDocMaxBytes > 0 {
		rules.MaxBytes = cfg.Convert.RefDocMaxBytes
	}

	tplPath := *fmTplPath
	if !flagVisited(fs, "fm-template") {
		tplPath = cfg.Frontmatter.TemplateFile
	}
	fmTpl, err := frontmatter.LoadTemplate(tplPath)
	if err != nil {
		printErr("加载 Frontmatter 模板失败: %v", err)
		return 2
	}

	// Config precedence: explicit CLI flag > config.yaml > defaults
	effStripTOC := cfg.Convert.StripTOC
	if flagVisited(fs, "strip-toc") {
		effStripTOC = *stripTOC
	}
	effStripCover := cfg.Convert.StripCover
	if flagVisited(fs, "strip-cover") {
		effStripCover = *stripCover
	}
	effStripRev := cfg.Convert.StripRevisionTable
	if flagVisited(fs, "strip-revision-table") {
		effStripRev = *stripRev
	}
	effKeep := mdpolish.ParseKeepPolicy(cfg.Convert.Assets.KeepPolicy)
	if flagVisited(fs, "keep-policy") && strings.TrimSpace(*keepPolicy) != "" {
		effKeep = mdpolish.ParseKeepPolicy(*keepPolicy)
	}
	effNaming := cfg.Convert.Assets.Naming
	if flagVisited(fs, "asset-naming") && strings.TrimSpace(*assetNaming) != "" {
		effNaming = strings.ToLower(strings.TrimSpace(*assetNaming))
	}
	effRedact := cfg.Convert.Redact
	if flagVisited(fs, "redact") {
		effRedact = *redact
	}

	targetMD := *outPath
	if targetMD == "" {
		ext := filepath.Ext(inputPath)
		targetMD = strings.TrimSuffix(inputPath, ext) + ".md"
	}

	mermaidValidator := buildMermaidValidator(cfg)
	defer mermaidValidator.Close()
	rules.MermaidValidator = mermaidValidator

	var vlmClient = buildVLMClient(cfg, *cacheDir, 0, mermaidValidator)
	if *noVLM {
		vlmClient = nil
	}

	var sheetFilter []string
	if strings.TrimSpace(*sheets) != "" && !strings.EqualFold(strings.TrimSpace(*sheets), "all") {
		for _, s := range strings.Split(*sheets, ",") {
			if t := strings.TrimSpace(s); t != "" {
				sheetFilter = append(sheetFilter, t)
			}
		}
	}

	effMergeStyle := cfg.XLSX.MergeStyle
	if flagVisited(fs, "merge-style") && strings.TrimSpace(*mergeStyle) != "" {
		effMergeStyle = strings.ToLower(strings.TrimSpace(*mergeStyle))
	}

	res, err := batch.ConvertSingle(context.Background(), batch.SingleConvertOptions{
		InputPath:          inputPath,
		OutputPath:         targetMD,
		SourceDisplayPath:  inputPath,
		ConvertedBy:        programVersion(),
		StripTOC:           effStripTOC,
		StripCover:         effStripCover,
		StripRevisionTable: effStripRev,
		MinImagePx:         cfg.Convert.MinImagePx,
		MaxImageDim:        cfg.Convert.MaxImageDim,
		DedupeLogoThresh:   cfg.Convert.DedupeLogoThreshold,
		SofficePath:        cfg.Convert.SofficePath,
		RefDocMaxBytes:     cfg.Convert.RefDocMaxBytes,
		AssetNaming:        effNaming,
		KeepPolicy:         effKeep,
		NoVLM:              *noVLM,
		AILayout:           *aiLayout,
		Glossary:           glossaryText,
		VLMClient:          vlmClient,
		VLMModel:           cfg.VLM.Model,
		VLMConcurrency:     cfg.VLM.MaxConcurrency,
		MermaidValidator:   mermaidValidator,
		MermaidMaxRepairs:  mapMermaidMaxRepairs(cfg.Convert.MermaidMaxRepairs),
		Redact:             effRedact,
		Rules:              rules,
		WithFrontmatter:    *withFM,
		FMTemplate:         fmTpl,
		SplitDir:           *splitDir,
		ReviewHTMLPath:     *reviewHTML,
		XLSXEnabled:        cfg.XLSX.Enabled,
		XLSXSheets:         sheetFilter,
		XLSXMaxRows:        cfg.XLSX.MaxRows,
		XLSXMaxCols:        cfg.XLSX.MaxCols,
		XLSXHeaderRows:     *headerRows,
		XLSXMergeStyle:     effMergeStyle,
		ZipLimits:          zipLimitsFromConfig(cfg),
		VersionRules:       rules.VersionRules,
	})
	if err != nil {
		printErr("转换失败: %v", err)
		return 1
	}

	if len(res.AuditRecords) > 0 && *auditCSV != "" {
		if err := gate.WriteAuditCSV(*auditCSV, res.AuditRecords); err != nil {
			printErr("写入脱敏审计 CSV 失败: %v", err)
			return 1
		}
	}

	fmt.Fprintf(os.Stderr, "已生成: %s (%d bytes, %d mermaid blocks, %d kept assets)\n",
		targetMD, res.ByteSize, res.MermaidBlocks, res.ImagesKeptOrig)
	for _, w := range res.Warnings {
		printErr("提示: %s", w)
	}
	if res.Preflight.ExceedsSizeLimit {
		printErr("提示: 体积超过 %d bytes，建议按二级标题拆分。", res.Preflight.MaxBytes)
	}
	if len(res.Preflight.SecretWarnings) > 0 {
		printErr("警告: 检测到 %d 处疑似凭据文本，提交前请运行 verify 复核。", len(res.Preflight.SecretWarnings))
	}
	if len(res.SplitFiles) > 0 {
		fmt.Fprintf(os.Stderr, "已拆分输出 %d 个文件至: %s\n", len(res.SplitFiles), *splitDir)
	}
	if *reviewHTML != "" {
		fmt.Fprintf(os.Stderr, "已生成离线图文对照页面: %s\n", *reviewHTML)
	}
	return 0
}
