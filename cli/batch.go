package cli

import (
	"context"
	"errors"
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

func RunBatch(args []string) int {
	fs := flag.NewFlagSet("batch", flag.ContinueOnError)
	cfgPath := fs.String("config", "config.yaml", "配置文件路径")
	manifestPath := fs.String("manifest", "", "清单文件路径（CSV 或 JSONL，必填）")
	sourceRoot := fs.String("source-root", "", "源文档默认根目录")
	outRoot := fs.String("out-root", "", "输出默认根目录")
	workers := fs.Int("workers", 0, "并发 worker 数（默认读取 config.yaml）")
	globalConc := fs.Int("global-vlm-concurrency", 0, "跨 worker 共享的 VLM 全局并发上限")
	stateFile := fs.String("state", "", "断点续跑状态文件路径")
	reportCSV := fs.String("report", "", "汇总报告 CSV 输出路径")
	auditCSV := fs.String("audit-csv", "", "脱敏审计 CSV 输出路径")
	force := fs.Bool("force", false, "强制重转已完成项")
	failFast := fs.Bool("fail-fast", false, "单文件失败立即中止剩余任务")
	skipPreflightErrs := fs.Bool("skip-preflight-errors", false, "跳过预检 error 的行（默认存在预检 error 时直接中止并返回退出码 2）")
	preflightReport := fs.String("preflight-report", "", "可选预检明细 JSON 输出路径")
	includeReview := fs.Bool("include-review", false, "同时执行 action=review 的行")
	noVLM := fs.Bool("no-vlm", false, "跳过 VLM 识图")
	cacheDir := fs.String("cache-dir", "", "本地 VLM 缓存目录")
	keepPolicy := fs.String("keep-policy", "", "图片保留策略: auto | all | none")
	assetNaming := fs.String("asset-naming", "", "资产命名策略: hash | sequence")
	glossary := fs.String("glossary", "", "可选内联术语提示")
	glossaryFile := fs.String("glossary-file", "", "可选术语表文件路径")
	redact := fs.Bool("redact", false, "自动打码疑似密钥并输出审计 CSV")
	withFM := fs.Bool("with-frontmatter", false, "注入 YAML Frontmatter")
	fmTplPath := fs.String("fm-template", "", "Frontmatter 模板 YAML 路径")
	fmOverwrite := fs.Bool("fm-overwrite", false, "覆盖已有 Frontmatter")
	withVerify := fs.Bool("with-verify", false, "转换后执行 verify 门禁")
	verifyReport := fs.String("verify-report", "verify-report.json", "verify JSON 报告输出路径")
	strict := fs.Bool("strict", false, "严格模式：仅存在 warn 时返回退出码 3")
	rulesFile := fs.String("rules", "", "门禁规则 rules.yaml 路径")
	withReview := fs.Bool("with-review", false, "生成每篇离线审阅 HTML 与 index.html 汇总页")
	reviewDir := fs.String("review-dir", "", "审阅 HTML 输出目录（开启 --with-review 时默认 <out-root>/review）")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*manifestPath) == "" {
		fmt.Fprintln(os.Stderr, "用法: code-markdocx-server batch --manifest <manifest.csv|.jsonl> [选项]")
		fs.PrintDefaults()
		return 2
	}

	cfg, err := loadCLIConfig(fs, *cfgPath)
	if err != nil {
		printErr("加载配置失败: %v", err)
		return 2
	}

	rows, err := batch.LoadManifest(*manifestPath)
	if err != nil {
		printErr("读取清单失败: %v", err)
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

	effWorkers := cfg.Batch.Workers
	if flagVisited(fs, "workers") && *workers > 0 {
		effWorkers = *workers
	}
	effState := cfg.Batch.StateFile
	if flagVisited(fs, "state") {
		effState = *stateFile
	}
	effReport := cfg.Batch.Report
	if flagVisited(fs, "report") {
		effReport = *reportCSV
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
	effAuditCSV := *auditCSV
	if effRedact && effAuditCSV == "" {
		effAuditCSV = "redact-audit.csv"
	}

	effReviewDir := *reviewDir
	if *withReview && effReviewDir == "" {
		if *outRoot != "" {
			effReviewDir = filepath.Join(*outRoot, "review")
		} else {
			effReviewDir = "review"
		}
	}

	mermaidValidator := buildMermaidValidator(cfg)
	defer mermaidValidator.Close()
	rules.MermaidValidator = mermaidValidator

	vlmClient := buildVLMClient(cfg, *cacheDir, *globalConc, mermaidValidator)
	if *noVLM {
		vlmClient = nil
	}

	effStrict := *strict || strings.EqualFold(strings.TrimSpace(cfg.Verify.FailOn), "warn")
	res, err := batch.RunBatch(context.Background(), rows, batch.BatchOptions{
		SourceRoot:          *sourceRoot,
		OutRoot:             *outRoot,
		Workers:             effWorkers,
		IncludeReview:       *includeReview,
		Force:               *force,
		FailFast:            *failFast,
		SkipPreflightErrors: *skipPreflightErrs,
		PreflightReport:     *preflightReport,
		StateFile:           effState,
		ReportCSV:           effReport,
		AuditCSV:            effAuditCSV,
		ReviewDir:           effReviewDir,
		WithVerify:          *withVerify,
		VerifyReport:        *verifyReport,
		FailOnVerify:        cfg.Batch.FailOnVerify,
		StrictVerify:        effStrict,
		XLSXEnabled:         cfg.XLSX.Enabled,
		VersionRules:        rules.VersionRules,
		Defaults: batch.SingleConvertOptions{
			ConvertedBy:        programVersion(),
			StripTOC:           cfg.Convert.StripTOC,
			StripCover:         cfg.Convert.StripCover,
			StripRevisionTable: cfg.Convert.StripRevisionTable,
			MinImagePx:         cfg.Convert.MinImagePx,
			MaxImageDim:        cfg.Convert.MaxImageDim,
			DedupeLogoThresh:   cfg.Convert.DedupeLogoThreshold,
			SofficePath:        cfg.Convert.SofficePath,
			RefDocMaxBytes:     cfg.Convert.RefDocMaxBytes,
			AssetNaming:        effNaming,
			KeepPolicy:         effKeep,
			NoVLM:              *noVLM,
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
			FMOverwrite:        *fmOverwrite,
			XLSXMaxRows:        cfg.XLSX.MaxRows,
			XLSXMaxCols:        cfg.XLSX.MaxCols,
			XLSXMergeStyle:     cfg.XLSX.MergeStyle,
			ZipLimits:          zipLimitsFromConfig(cfg),
			VersionRules:       rules.VersionRules,
		},
		ProgressFn: func(done, total int, row batch.ReportRow) {
			fmt.Fprintf(os.Stderr, "[%d/%d] id=%s status=%s output=%s\n", done, total, row.ID, row.Status, row.Output)
		},
	})
	if res != nil {
		for _, iss := range res.PreflightIssues {
			fmt.Fprintf(os.Stderr, "[PREFLIGHT:%s] row=%s %s\n", strings.ToUpper(iss.Severity), iss.RowID, iss.Message)
		}
	}
	if err != nil {
		var pfErr *batch.PreflightError
		if errors.As(err, &pfErr) {
			printErr("%v", pfErr)
			return 2
		}
		printErr("批处理失败: %v", err)
		return 1
	}

	fmt.Fprintf(os.Stderr, "批处理完成: done=%d skipped=%d failed=%d preflight_issues=%d\n",
		res.DoneCount, res.SkippedCount, res.FailedCount, len(res.PreflightIssues))
	if res.FailedCount > 0 {
		return 1
	}
	if res.VerifyReport != nil && cfg.Batch.FailOnVerify {
		code := gate.ExitCode(res.VerifyReport, effStrict)
		if code != 0 {
			printErr("verify 门禁未通过: errors=%d warnings=%d", res.VerifyReport.Summary.Errors, res.VerifyReport.Summary.Warnings)
			return code
		}
	}
	return 0
}
