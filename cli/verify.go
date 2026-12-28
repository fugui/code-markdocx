package cli

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"code-markdocx/pkg/gate"
	"code-markdocx/pkg/pathutil"
)

func RunVerify(args []string) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	cfgPath := fs.String("config", "config.yaml", "配置文件路径")
	targetPath := fs.String("path", "", "待校验的 Markdown 文件或目录（必填）")
	rulesPath := fs.String("rules", "", "可选 rules.yaml 规则文件路径（优先于 config.yaml 的 verify.rules_file）")
	reportPath := fs.String("report", "", "可选 verify-report.json 输出路径")
	failOn := fs.String("fail-on", "error", "阻断级别: error | warn（优先于 config.yaml 的 verify.fail_on）")
	strict := fs.Bool("strict", false, "严格模式：仅存在 warn 时返回退出码 3")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*targetPath) == "" {
		fmt.Fprintln(os.Stderr, "用法: code-markdocx-server verify --path <file.md|dir> [--config config.yaml] [--rules rules.yaml] [--report verify-report.json] [--strict]")
		fs.PrintDefaults()
		return 2
	}

	cfgFile, err := loadCLIConfig(fs, *cfgPath)
	if err != nil {
		printErr("加载配置失败: %v", err)
		return 2
	}

	effRulesPath := *rulesPath
	if !flagVisited(fs, "rules") {
		effRulesPath = cfgFile.Verify.RulesFile
	}
	cfg, err := gate.LoadRuleConfig(effRulesPath)
	if err != nil {
		printErr("加载规则失败: %v", err)
		return 2
	}
	if !cfg.MaxBytesExplicit && cfgFile.Convert.RefDocMaxBytes > 0 {
		cfg.MaxBytes = cfgFile.Convert.RefDocMaxBytes
	}

	mermaidValidator := buildMermaidValidator(cfgFile)
	defer mermaidValidator.Close()
	cfg.MermaidValidator = mermaidValidator

	effFailOn := cfgFile.Verify.FailOn
	if flagVisited(fs, "fail-on") {
		effFailOn = *failOn
	}

	info, err := pathutil.StatSafe(*targetPath)
	if err != nil {
		printErr("访问目标路径失败: %v", err)
		return 2
	}

	var rep *gate.Report
	if info.IsDir() {
		rep, err = gate.VerifyDir(*targetPath, cfg)
		if err != nil {
			printErr("校验目录失败: %v", err)
			return 1
		}
	} else {
		fr, ferr := gate.VerifyFile(*targetPath, cfg)
		if ferr != nil {
			printErr("校验文件失败: %v", ferr)
			return 1
		}
		rep = &gate.Report{
			Summary: gate.Summary{
				Files:    1,
				Errors:   len(fr.Errors),
				Warnings: len(fr.Warnings),
			},
			Files: []gate.FileReport{fr},
		}
	}

	if strings.TrimSpace(*reportPath) != "" {
		if err := gate.WriteReportJSON(*reportPath, rep); err != nil {
			printErr("写入报告失败: %v", err)
			return 1
		}
	}

	fmt.Fprintf(os.Stderr, "Verify 完成: files=%d errors=%d warnings=%d\n",
		rep.Summary.Files, rep.Summary.Errors, rep.Summary.Warnings)
	for _, fr := range rep.Files {
		for _, e := range fr.Errors {
			fmt.Fprintf(os.Stderr, "  [ERROR] %s:%d (%s) %s\n", fr.File, e.Line, e.Rule, e.Message)
		}
		for _, w := range fr.Warnings {
			fmt.Fprintf(os.Stderr, "  [WARN]  %s:%d (%s) %s\n", fr.File, w.Line, w.Rule, w.Message)
		}
	}

	effStrict := *strict || strings.EqualFold(strings.TrimSpace(effFailOn), "warn")
	return gate.ExitCode(rep, effStrict)
}
