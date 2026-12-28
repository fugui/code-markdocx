package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"code-markdocx/config"
	"code-markdocx/pkg/docxparser"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/pathutil"
	"code-markdocx/pkg/vlm"
)

func loadCLIConfig(fs *flag.FlagSet, cfgPath string) (*config.Config, error) {
	explicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			explicit = true
		}
	})
	if explicit {
		return config.LoadConfigStrict(cfgPath)
	}
	return config.LoadConfig(cfgPath)
}

func flagVisited(fs *flag.FlagSet, name string) bool {
	visited := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			visited = true
		}
	})
	return visited
}

func buildMermaidValidator(cfg *config.Config) mdpolish.MermaidSyntaxValidator {
	mode := "auto"
	dir := ""
	if cfg != nil {
		mode = cfg.Convert.MermaidValidator
		dir = cfg.Convert.MermaidValidatorDir
	}
	return mdpolish.NewMermaidValidator(mdpolish.MermaidValidatorOptions{
		Mode:         mode,
		ValidatorDir: dir,
	})
}

func mapMermaidMaxRepairs(n int) int {
	if n <= 0 {
		return -1
	}
	return n
}

func buildVLMClient(cfg *config.Config, cacheDirOverride string, maxGlobal int, validator mdpolish.MermaidSyntaxValidator) *vlm.Client {
	if cfg == nil || !cfg.VLM.IsConfigured() {
		return nil
	}
	cacheDir := strings.TrimSpace(cacheDirOverride)
	if cacheDir == "" {
		cacheDir = strings.TrimSpace(cfg.VLM.CacheDir)
	}
	globalConc := maxGlobal
	if globalConc <= 0 {
		globalConc = cfg.VLM.GlobalMaxConcurrency
	}
	if globalConc <= 0 {
		globalConc = cfg.VLM.MaxConcurrency
	}
	var resultValidator func(*vlm.VLMResult) (bool, string)
	if validator != nil {
		resultValidator = func(r *vlm.VLMResult) (bool, string) {
			if r == nil || r.RecommendedSkip || strings.TrimSpace(r.MermaidCode) == "" {
				return true, ""
			}
			if r.Category == vlm.CategoryTableShot || r.Category == vlm.CategoryCodeShot || r.Category == vlm.CategoryUIOrDecorative {
				return true, ""
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return validator.Validate(ctx, mdpolish.SanitizeMermaid(r.MermaidCode))
		}
	}
	return vlm.NewClient(vlm.ClientConfig{
		BaseURL:              cfg.VLM.BaseURL,
		APIKey:               cfg.VLM.APIKey,
		Model:                cfg.VLM.Model,
		Timeout:              time.Duration(cfg.VLM.TimeoutSeconds) * time.Second,
		MaxRetries:           cfg.VLM.MaxRetries,
		Temperature:          cfg.VLM.Temperature,
		MaxTokens:            cfg.VLM.MaxTokens,
		UserAgent:            cfg.VLM.EffectiveUserAgent(),
		ExtraSystemPrompt:    cfg.VLM.ExtraSystemPrompt,
		MaxGlobalConcurrency: globalConc,
		CacheDir:             cacheDir,
		ResultValidator:      resultValidator,
	})
}

func zipLimitsFromConfig(cfg *config.Config) docxparser.ZipLimits {
	if cfg == nil {
		return docxparser.DefaultZipLimits()
	}
	return docxparser.ZipLimits{
		MaxFiles:                  cfg.Convert.ZipMaxFiles,
		MaxSingleEntryBytes:       int64(cfg.Convert.ZipMaxSingleEntryMB) * 1024 * 1024,
		MaxTotalUncompressedBytes: uint64(cfg.Convert.ZipMaxTotalMB) * 1024 * 1024,
	}
}

func loadGlossary(inline, filePath string) (string, error) {
	if strings.TrimSpace(inline) != "" {
		return strings.TrimSpace(inline), nil
	}
	p := strings.TrimSpace(filePath)
	if p == "" {
		return "", nil
	}
	b, err := pathutil.ReadFileSafe(p)
	if err != nil {
		return "", fmt.Errorf("读取术语表文件 %s 失败: %w", p, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func programVersion() string {
	v := strings.TrimSpace(config.AppVersion)
	if v == "" {
		v = "dev"
	}
	return "code-markdocx/" + v
}

func printErr(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
