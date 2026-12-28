package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"code-markdocx/pkg/frontmatter"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/nameutil"
	"code-markdocx/pkg/pathutil"
)

// Finding describes a single error or warning discovered during verification.
type Finding struct {
	Rule    string `json:"rule"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`
	Snippet string `json:"snippet,omitempty"`
}

// FileStats records quality metrics collected for a Markdown file.
type FileStats struct {
	ByteSize      int `json:"byte_size"`
	MermaidBlocks int `json:"mermaid_blocks"`
	AssetRefs     int `json:"asset_refs"`
}

// FileReport aggregates errors, warnings, and stats for one Markdown file.
type FileReport struct {
	File     string    `json:"file"`
	Errors   []Finding `json:"errors"`
	Warnings []Finding `json:"warnings"`
	Stats    FileStats `json:"stats"`
}

// Summary holds report-wide counters.
type Summary struct {
	Files    int `json:"files"`
	Errors   int `json:"errors"`
	Warnings int `json:"warnings"`
}

// Report is the JSON output emitted by `verify`.
type Report struct {
	Summary Summary      `json:"summary"`
	Files   []FileReport `json:"files"`
}

var (
	mdLinkTargetRe = regexp.MustCompile(`!?\[[^\]]*\]\(([^)\s]+)(?:\s+["'][^"']*["'])?\)`)
	htmlAttrRefRe  = regexp.MustCompile(`(?i)\b(?:src|href)\s*=\s*["']([^"']+)["']`)
	redactedMarkRe = regexp.MustCompile(`\[REDACTED:([A-Za-z0-9_.-]+)\]`)
	placeholderRe  = regexp.MustCompile(`> \[图片转译待补充:|> \[未转换矢量图:|\bTODO\b`)
)

// VerifyFile runs all configured error and warning checks against a single Markdown file.
func VerifyFile(filePath string, cfg *RuleConfig) (FileReport, error) {
	if cfg == nil {
		cfg = DefaultRuleConfig()
	}
	if len(cfg.compiledRules) == 0 {
		_ = cfg.compile()
	}
	data, err := pathutil.ReadFileSafe(filePath)
	if err != nil {
		return FileReport{}, err
	}
	return verifyMarkdownContent(filePath, string(data), cfg), nil
}

// VerifyDir verifies every .md file under root and checks for unreferenced orphan files
// in any sibling assets/ directory aggregated across all Markdown files in that directory.
func VerifyDir(root string, cfg *RuleConfig) (*Report, error) {
	if cfg == nil {
		cfg = DefaultRuleConfig()
	}
	if len(cfg.compiledRules) == 0 {
		_ = cfg.compile()
	}

	var mdFiles []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.EqualFold(filepath.Ext(p), ".md") {
			mdFiles = append(mdFiles, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(mdFiles)

	rep := &Report{Files: make([]FileReport, 0, len(mdFiles))}
	refsByDir := make(map[string]map[string]bool)

	for _, mf := range mdFiles {
		fr, err := VerifyFile(mf, cfg)
		if err != nil {
			return nil, err
		}
		dir := filepath.Dir(mf)
		if refsByDir[dir] == nil {
			refsByDir[dir] = make(map[string]bool)
		}
		if data, err := pathutil.ReadFileSafe(mf); err == nil {
			for _, ref := range mdpolish.ReferencedAssets(string(data)) {
				refsByDir[dir][ref] = true
			}
		}
		rep.Files = append(rep.Files, fr)
	}

	// Directory-level orphan asset check (never false-positives on shared assets).
	for dir, refs := range refsByDir {
		assetsDir := filepath.Join(dir, "assets")
		entries, err := os.ReadDir(assetsDir)
		if err != nil {
			continue
		}
		var orphans []string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if !refs[e.Name()] {
				orphans = append(orphans, e.Name())
			}
		}
		if len(orphans) > 0 {
			sort.Strings(orphans)
			fr := FileReport{
				File:   pathutil.NormalizeSlash(assetsDir),
				Errors: []Finding{},
				Warnings: []Finding{{
					Rule:    "V-ORPHAN-ASSET",
					Message: fmt.Sprintf("assets 目录存在 %d 个未被同级 Markdown 引用的孤儿文件: %s", len(orphans), strings.Join(orphans, ", ")),
				}},
			}
			rep.Files = append(rep.Files, fr)
		}
	}

	recomputeSummary(rep)
	return rep, nil
}

// ExitCode maps a Report to the unified CLI exit code (0=ok, 1=error, 3=strict warn).
func ExitCode(rep *Report, strict bool) int {
	if rep == nil {
		return 0
	}
	if rep.Summary.Errors > 0 {
		return 1
	}
	if strict && rep.Summary.Warnings > 0 {
		return 3
	}
	return 0
}

// WriteReportJSON atomically writes verify-report.json.
func WriteReportJSON(targetPath string, rep *Report) error {
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return pathutil.WriteFileAtomic(targetPath, data, 0644)
}

func recomputeSummary(rep *Report) {
	rep.Summary = Summary{Files: len(rep.Files)}
	for _, f := range rep.Files {
		rep.Summary.Errors += len(f.Errors)
		rep.Summary.Warnings += len(f.Warnings)
	}
}

func verifyMarkdownContent(filePath, content string, cfg *RuleConfig) FileReport {
	fr := FileReport{
		File:     pathutil.NormalizeSlash(filePath),
		Errors:   []Finding{},
		Warnings: []Finding{},
		Stats: FileStats{
			ByteSize: len(content),
		},
	}

	// Frontmatter checks
	fields, _, body, hasFM := frontmatter.Parse(content)
	if hasFM {
		for _, reqKey := range cfg.RequiredFrontmatter {
			v, ok := fields[reqKey]
			if !ok || strings.TrimSpace(fmt.Sprintf("%v", v)) == "" {
				fr.Errors = append(fr.Errors, Finding{
					Rule:    "V-FM-INVALID",
					Line:    1,
					Message: fmt.Sprintf("Frontmatter 缺少必填字段: %s", reqKey),
				})
			}
		}
		if len(cfg.allowedStatusSet) > 0 {
			if stVal, ok := fields["status"]; ok {
				s := strings.TrimSpace(fmt.Sprintf("%v", stVal))
				if !cfg.allowedStatusSet[s] {
					fr.Errors = append(fr.Errors, Finding{
						Rule:    "V-FM-INVALID",
						Line:    1,
						Message: fmt.Sprintf("Frontmatter status 值非法: %q（允许: %s）", s, strings.Join(cfg.AllowedStatuses, ", ")),
					})
				}
			}
		}
	} else if cfg.IsRequireFrontmatter() {
		fr.Errors = append(fr.Errors, Finding{
			Rule:    "V-FM-MISSING",
			Line:    1,
			Message: "缺少 YAML Frontmatter 头",
		})
	}

	// Secret & custom regex rules across entire file (each rule scanned independently with FindAllString).
	criticalRuleIDs := make(map[string]bool)
	for _, r := range cfg.Rules {
		if r.Critical {
			criticalRuleIDs[r.ID] = true
		}
	}

	allLines := strings.Split(content, "\n")
	for i, line := range allLines {
		lineNo := i + 1
		for _, cr := range cfg.compiledRules {
			matches := cr.re.FindAllString(line, -1)
			for _, m := range matches {
				if cfg.isAllowed(m) || strings.Contains(m, "[REDACTED:") {
					continue
				}
				ruleName := "V-SECRET-" + strings.ToUpper(strings.ReplaceAll(cr.def.ID, "-", "_"))
				if cr.def.ID == "inline_base64" {
					ruleName = "V-BASE64"
				}
				f := Finding{
					Rule:    ruleName,
					Line:    lineNo,
					Message: cr.def.Description,
					Snippet: maskSnippet(m),
				}
				if cr.def.Severity == SeverityWarn {
					fr.Warnings = append(fr.Warnings, f)
				} else {
					fr.Errors = append(fr.Errors, f)
				}
			}
		}
		if cfg.FailOnRedactedCritical {
			for _, sub := range redactedMarkRe.FindAllStringSubmatch(line, -1) {
				if len(sub) > 1 && criticalRuleIDs[sub[1]] {
					fr.Errors = append(fr.Errors, Finding{
						Rule:    "V-REDACTED-CRITICAL",
						Line:    lineNo,
						Message: fmt.Sprintf("检测到已脱敏的 critical 规则命中 (%s)，仍需人工核验清除原件", sub[1]),
						Snippet: sub[0],
					})
				}
			}
		}
	}

	// Body-only checks (skip Frontmatter so source_path like foo.docx never triggers V-BINARY-REF).
	bodyStartLine := countLines(content) - countLines(body)
	if bodyStartLine < 0 {
		bodyStartLine = 0
	}
	bodyLines := strings.Split(body, "\n")
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	inMermaid := false

	for i, line := range bodyLines {
		lineNo := bodyStartLine + i + 1
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if ch, n, info, ok := openFence(trimmed); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
				if strings.EqualFold(info, "mermaid") {
					inMermaid = true
					fr.Stats.MermaidBlocks++
				}
				continue
			}
		} else {
			if closeFence(trimmed, fenceChar, fenceLen) {
				inFence = false
				inMermaid = false
			}
			continue
		}
		_ = inMermaid

		// Large raw HTML table dump line check
		if cfg.MaxHTMLTableLineBytes > 0 && len(line) > cfg.MaxHTMLTableLineBytes {
			low := strings.ToLower(line)
			if strings.Contains(low, "<table") || strings.Contains(low, "<tr") || strings.Contains(low, "<td") {
				fr.Errors = append(fr.Errors, Finding{
					Rule:    "V-HTML-TABLE-DUMP",
					Line:    lineNo,
					Message: fmt.Sprintf("疑似完整 HTML 表格转储超大行 (%d bytes)", len(line)),
				})
			}
		}

		// Binary reference check on Markdown link/image destinations & HTML src/href only
		checkBinaryRefs := func(target string) {
			clean := strings.SplitN(target, "#", 2)[0]
			clean = strings.SplitN(clean, "?", 2)[0]
			ext := strings.ToLower(filepath.Ext(clean))
			if ext != "" && cfg.binaryExtSet[ext] {
				fr.Errors = append(fr.Errors, Finding{
					Rule:    "V-BINARY-REF",
					Line:    lineNo,
					Message: fmt.Sprintf("正文引用了禁止进仓的二进制文件: %s", target),
					Snippet: target,
				})
			}
		}
		for _, sub := range mdLinkTargetRe.FindAllStringSubmatch(line, -1) {
			if len(sub) > 1 {
				checkBinaryRefs(sub[1])
			}
		}
		for _, sub := range htmlAttrRefRe.FindAllStringSubmatch(line, -1) {
			if len(sub) > 1 {
				checkBinaryRefs(sub[1])
			}
		}

		// Placeholder / TODO warnings
		if m := placeholderRe.FindString(line); m != "" {
			fr.Warnings = append(fr.Warnings, Finding{
				Rule:    "V-PLACEHOLDER",
				Line:    lineNo,
				Message: fmt.Sprintf("存在待补充占位或 TODO: %s", m),
			})
		}
	}

	// Empty heading section detection (opt-in via check_empty_sections: true in rules.yaml).
	if cfg.IsCheckEmptySections() {
		detectEmptySections(bodyLines, bodyStartLine, &fr)
	}

	// Asset deadlink check
	assetRefs := mdpolish.ReferencedAssets(body)
	fr.Stats.AssetRefs = len(assetRefs)
	mdDir := filepath.Dir(filePath)
	for _, ref := range assetRefs {
		assetPath := filepath.Join(mdDir, "assets", ref)
		if _, err := pathutil.StatSafe(assetPath); err != nil {
			fr.Errors = append(fr.Errors, Finding{
				Rule:    "V-ASSET-DEADLINK",
				Message: fmt.Sprintf("引用的图片资产不存在: assets/%s", ref),
				Snippet: "assets/" + ref,
			})
		}
	}

	// Size limit warning with H2 split suggestions
	if cfg.MaxBytes > 0 && int64(len(content)) > cfg.MaxBytes {
		chunks := mdpolish.SplitByH2(body, filepath.Base(filePath), cfg.MaxBytes)
		fr.Warnings = append(fr.Warnings, Finding{
			Rule:    "V-SIZE-LIMIT",
			Message: fmt.Sprintf("文档体积 %d bytes 超过上限 %d bytes，建议按二级标题拆分为 %d 篇", len(content), cfg.MaxBytes, len(chunks)),
		})
	}

	// Mermaid syntax check
	for _, iss := range mdpolish.ValidateMarkdownMermaidBlocksWithValidator(context.Background(), body, cfg.MermaidValidator) {
		fr.Warnings = append(fr.Warnings, Finding{
			Rule:    "V-MERMAID-SYNTAX",
			Line:    bodyStartLine + iss.Line,
			Message: "Mermaid 语法校验未通过: " + iss.Reason,
		})
	}

	// Version residual check on filename
	if residuals := nameutil.DetectVersionResiduals(filePath, cfg.VersionRules); len(residuals) > 0 {
		fr.Warnings = append(fr.Warnings, Finding{
			Rule:    "V-VERSION-RESIDUAL",
			Message: fmt.Sprintf("目标文件名残留版本标识: %s", strings.Join(residuals, ", ")),
		})
	}

	return fr
}

func detectEmptySections(bodyLines []string, offset int, fr *FileReport) {
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	lastHeadingLine := -1
	lastHeadingLevel := 0
	hasContent := false

	for i, line := range bodyLines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if ch, n, _, ok := openFence(trimmed); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
				hasContent = true
				continue
			}
		} else {
			if closeFence(trimmed, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			lvl := 0
			for lvl < len(trimmed) && trimmed[lvl] == '#' {
				lvl++
			}
			if lvl <= 6 && (lvl == len(trimmed) || trimmed[lvl] == ' ') {
				if lastHeadingLine >= 0 && !hasContent && lvl <= lastHeadingLevel {
					fr.Warnings = append(fr.Warnings, Finding{
						Rule:    "V-EMPTY-SECTION",
						Line:    offset + lastHeadingLine + 1,
						Message: "检测到空章节（标题后无正文内容）",
					})
				}
				lastHeadingLine = i
				lastHeadingLevel = lvl
				hasContent = false
				continue
			}
		}
		if trimmed != "" {
			hasContent = true
		}
	}
	if lastHeadingLine >= 0 && !hasContent {
		fr.Warnings = append(fr.Warnings, Finding{
			Rule:    "V-EMPTY-SECTION",
			Line:    offset + lastHeadingLine + 1,
			Message: "检测到空章节（标题后无正文内容）",
		})
	}
}

func openFence(trimmed string) (byte, int, string, bool) {
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	info := strings.TrimSpace(trimmed[n:])
	if sp := strings.IndexAny(info, " \t"); sp >= 0 {
		info = info[:sp]
	}
	return ch, n, info, true
}

func closeFence(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}
