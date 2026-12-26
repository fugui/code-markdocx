package batch

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"code-markdocx/pkg/nameutil"
	"code-markdocx/pkg/pathutil"
)

const (
	ActionConvert = "convert"
	ActionReview  = "review"
	ActionSkip    = "skip"
	ActionDefer   = "defer"
)

// ManifestRow represents a single entry in the authoritative Manifest CSV/JSONL v1.
type ManifestRow struct {
	ID         string            `json:"id"`
	Input      string            `json:"input"`
	OutputDir  string            `json:"output_dir"`
	OutputFile string            `json:"output_file,omitempty"`
	Action     string            `json:"action,omitempty"`
	SourceRoot string            `json:"source_root,omitempty"`
	Title      string            `json:"title,omitempty"`
	Layer      string            `json:"layer,omitempty"`
	DocType    string            `json:"doc_type,omitempty"`
	TargetRepo string            `json:"target_repo,omitempty"`
	Tags       []string          `json:"tags,omitempty"`
	Options    map[string]string `json:"options,omitempty"`
	Notes      string            `json:"notes,omitempty"`

	LineNo int `json:"-"`
}

// PreflightIssue describes a manifest validation finding prior to conversion.
type PreflightIssue struct {
	RowID    string `json:"row_id"`
	Severity string `json:"severity"` // error | warn
	Message  string `json:"message"`
}

// LoadManifest loads a CSV (UTF-8 with/without BOM) or JSONL manifest.
// Required columns: input, output_dir.
func LoadManifest(filePath string) ([]ManifestRow, error) {
	data, err := pathutil.ReadFileSafe(filePath)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", filePath, err)
	}
	// Strip UTF-8 BOM if present.
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})

	ext := strings.ToLower(filepath.Ext(filePath))
	if ext == ".jsonl" || ext == ".ndjson" {
		return parseJSONLManifest(data)
	}
	return parseCSVManifest(data)
}

func parseJSONLManifest(data []byte) ([]ManifestRow, error) {
	var rows []ManifestRow
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var raw struct {
			ID         string `json:"id"`
			Input      string `json:"input"`
			OutputDir  string `json:"output_dir"`
			OutputFile string `json:"output_file"`
			Action     string `json:"action"`
			SourceRoot string `json:"source_root"`
			Title      string `json:"title"`
			Layer      string `json:"layer"`
			DocType    string `json:"doc_type"`
			TargetRepo string `json:"target_repo"`
			Tags       any    `json:"tags"`
			Options    any    `json:"options"`
			Notes      string `json:"notes"`
		}
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return nil, fmt.Errorf("parse manifest JSONL line %d: %w", lineNo, err)
		}
		if strings.TrimSpace(raw.Input) == "" || strings.TrimSpace(raw.OutputDir) == "" {
			return nil, fmt.Errorf("manifest JSONL line %d missing required field input or output_dir", lineNo)
		}
		row := ManifestRow{
			ID:         strings.TrimSpace(raw.ID),
			Input:      raw.Input, // preserve trailing spaces inside filename!
			OutputDir:  strings.TrimSpace(raw.OutputDir),
			OutputFile: strings.TrimSpace(raw.OutputFile),
			Action:     normalizeAction(raw.Action),
			SourceRoot: strings.TrimSpace(raw.SourceRoot),
			Title:      strings.TrimSpace(raw.Title),
			Layer:      strings.TrimSpace(raw.Layer),
			DocType:    strings.TrimSpace(raw.DocType),
			TargetRepo: strings.TrimSpace(raw.TargetRepo),
			Notes:      strings.TrimSpace(raw.Notes),
			LineNo:     lineNo,
		}
		if row.ID == "" {
			row.ID = strconv.Itoa(len(rows) + 1)
		}
		row.Tags = parseAnyTags(raw.Tags)
		row.Options = parseAnyOptions(raw.Options)
		rows = append(rows, row)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

func parseCSVManifest(data []byte) ([]ManifestRow, error) {
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	r.LazyQuotes = false

	header, err := r.Read()
	if err == io.EOF {
		return nil, fmt.Errorf("manifest CSV is empty")
	}
	if err != nil {
		return nil, fmt.Errorf("read manifest CSV header: %w", err)
	}

	colIdx := make(map[string]int, len(header))
	for i, h := range header {
		key := strings.ToLower(strings.TrimSpace(h))
		if key != "" {
			colIdx[key] = i
		}
	}
	if _, ok := colIdx["input"]; !ok {
		return nil, fmt.Errorf("manifest CSV missing required column: input")
	}
	if _, ok := colIdx["output_dir"]; !ok {
		return nil, fmt.Errorf("manifest CSV missing required column: output_dir")
	}

	get := func(rec []string, name string) string {
		idx, ok := colIdx[name]
		if !ok || idx >= len(rec) {
			return ""
		}
		return rec[idx]
	}

	var rows []ManifestRow
	lineNo := 1
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		lineNo++
		if err != nil {
			return nil, fmt.Errorf("read manifest CSV line %d: %w", lineNo, err)
		}
		// Skip completely blank lines
		allEmpty := true
		for _, cell := range rec {
			if strings.TrimSpace(cell) != "" {
				allEmpty = false
				break
			}
		}
		if allEmpty {
			continue
		}

		input := get(rec, "input") // preserve exact filename (including spaces before ext)
		outDir := strings.TrimSpace(get(rec, "output_dir"))
		id := strings.TrimSpace(get(rec, "id"))
		if id == "" {
			id = strconv.Itoa(len(rows) + 1)
		}
		row := ManifestRow{
			ID:         id,
			Input:      input,
			OutputDir:  outDir,
			OutputFile: strings.TrimSpace(get(rec, "output_file")),
			Action:     normalizeAction(get(rec, "action")),
			SourceRoot: strings.TrimSpace(get(rec, "source_root")),
			Title:      strings.TrimSpace(get(rec, "title")),
			Layer:      strings.TrimSpace(get(rec, "layer")),
			DocType:    strings.TrimSpace(get(rec, "doc_type")),
			TargetRepo: strings.TrimSpace(get(rec, "target_repo")),
			Tags:       parseTagsString(get(rec, "tags")),
			Options:    ParseOptionsString(get(rec, "options")),
			Notes:      strings.TrimSpace(get(rec, "notes")),
			LineNo:     lineNo,
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func normalizeAction(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ActionConvert
	}
	return s
}

func parseTagsString(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	sep := ","
	if !strings.Contains(raw, ",") && strings.Contains(raw, ";") {
		sep = ";"
	}
	var tags []string
	for _, p := range strings.Split(raw, sep) {
		if t := strings.TrimSpace(p); t != "" {
			tags = append(tags, t)
		}
	}
	return tags
}

func parseAnyTags(v any) []string {
	switch t := v.(type) {
	case string:
		return parseTagsString(t)
	case []any:
		var out []string
		for _, item := range t {
			if s := strings.TrimSpace(fmt.Sprintf("%v", item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func parseAnyOptions(v any) map[string]string {
	switch t := v.(type) {
	case string:
		return ParseOptionsString(t)
	case map[string]any:
		out := make(map[string]string, len(t))
		for k, val := range t {
			out[strings.ToLower(strings.TrimSpace(k))] = fmt.Sprintf("%v", val)
		}
		return out
	default:
		return map[string]string{}
	}
}

// ParseOptionsString parses semicolon-separated k=v pairs, supporting quoted values.
func ParseOptionsString(raw string) map[string]string {
	out := make(map[string]string)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out
	}
	var parts []string
	var cur strings.Builder
	inQuote := false
	quoteChar := byte(0)
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if !inQuote && (ch == '"' || ch == '\'') {
			inQuote = true
			quoteChar = ch
			continue
		}
		if inQuote && ch == quoteChar {
			inQuote = false
			continue
		}
		if !inQuote && ch == ';' {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	parts = append(parts, cur.String())
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out
}

// ResolvePaths computes the absolute source file path and target Markdown file path for a row
// using default version normalization rules when output_file is omitted.
func ResolvePaths(row ManifestRow, defaultSourceRoot, defaultOutRoot string) (srcPath, dstMDPath string, err error) {
	return ResolvePathsWithRules(row, defaultSourceRoot, defaultOutRoot, nil)
}

// ResolvePathsWithRules behaves like ResolvePaths but normalizes omitted output_file names
// using the supplied version stripping rules (falling back to nameutil.DefaultRules).
func ResolvePathsWithRules(row ManifestRow, defaultSourceRoot, defaultOutRoot string, versionRules []nameutil.Rule) (srcPath, dstMDPath string, err error) {
	if strings.TrimSpace(row.Input) == "" {
		return "", "", fmt.Errorf("input path is empty")
	}
	if strings.TrimSpace(row.OutputDir) == "" {
		return "", "", fmt.Errorf("output_dir is empty")
	}

	// Source path resolution
	if isAbsAny(row.Input) {
		srcPath = row.Input
	} else {
		root := row.SourceRoot
		if root == "" {
			root = defaultSourceRoot
		}
		if root != "" {
			srcPath = filepath.Join(root, filepath.FromSlash(pathutil.NormalizeSlash(row.Input)))
		} else {
			srcPath = filepath.FromSlash(pathutil.NormalizeSlash(row.Input))
		}
	}

	// Output directory resolution
	var outDir string
	if isAbsAny(row.OutputDir) {
		outDir = filepath.Clean(row.OutputDir)
	} else {
		safeDir, verr := pathutil.ValidateSafeRelPath(row.OutputDir)
		if verr != nil {
			return "", "", fmt.Errorf("invalid output_dir %q: %w", row.OutputDir, verr)
		}
		if defaultOutRoot != "" {
			outDir = filepath.Join(defaultOutRoot, filepath.FromSlash(safeDir))
		} else {
			outDir = filepath.FromSlash(safeDir)
		}
	}

	// Output filename resolution (default strips version tokens to satisfy repo naming policy).
	outFile := row.OutputFile
	if outFile == "" {
		normIn := pathutil.NormalizeSlash(row.Input)
		base := filepath.Base(normIn)
		norm := nameutil.NormalizeFilename(base, versionRules)
		stem := strings.TrimSpace(norm.BaseClean)
		if stem == "" {
			ext := filepath.Ext(base)
			stem = strings.TrimSpace(strings.TrimSuffix(base, ext))
		}
		if stem == "" {
			stem = "document-" + row.ID
		}
		outFile = stem + ".md"
	} else {
		safeFile, verr := pathutil.ValidateSafeRelPath(outFile)
		if verr != nil {
			return "", "", fmt.Errorf("invalid output_file %q: %w", row.OutputFile, verr)
		}
		outFile = filepath.FromSlash(safeFile)
	}

	return srcPath, filepath.Join(outDir, outFile), nil
}

func isAbsAny(p string) bool {
	if filepath.IsAbs(p) {
		return true
	}
	norm := pathutil.NormalizeSlash(p)
	if len(norm) >= 2 && ((norm[0] >= 'a' && norm[0] <= 'z') || (norm[0] >= 'A' && norm[0] <= 'Z')) && norm[1] == ':' {
		return true
	}
	return strings.HasPrefix(norm, "//")
}

// PreflightManifest validates all rows prior to executing conversions.
// Duplicate target paths mark ALL conflicting rows as errors so none overwrite each other.
func PreflightManifest(rows []ManifestRow, opts BatchOptions) []PreflightIssue {
	var issues []PreflightIssue
	targetOwners := make(map[string][]string)
	targetPaths := make(map[string]string)
	seenIDs := make(map[string]bool)

	for _, row := range rows {
		if seenIDs[row.ID] {
			issues = append(issues, PreflightIssue{
				RowID:    row.ID,
				Severity: "error",
				Message:  fmt.Sprintf("清单存在重复 id: %s", row.ID),
			})
		}
		seenIDs[row.ID] = true

		switch row.Action {
		case ActionConvert, ActionReview, ActionSkip, ActionDefer:
		default:
			issues = append(issues, PreflightIssue{
				RowID:    row.ID,
				Severity: "error",
				Message:  fmt.Sprintf("非法 action 取值: %q（允许 convert|review|skip|defer）", row.Action),
			})
			continue
		}
		if row.Action == ActionSkip || row.Action == ActionDefer {
			continue
		}
		if row.Action == ActionReview && !opts.IncludeReview {
			continue
		}

		srcPath, dstPath, err := ResolvePathsWithRules(row, opts.SourceRoot, opts.OutRoot, opts.VersionRules)
		if err != nil {
			issues = append(issues, PreflightIssue{RowID: row.ID, Severity: "error", Message: err.Error()})
			continue
		}

		normDst := strings.ToLower(pathutil.NormalizeSlash(filepath.Clean(dstPath)))
		targetOwners[normDst] = append(targetOwners[normDst], row.ID)
		targetPaths[normDst] = dstPath

		info, err := pathutil.StatSafe(srcPath)
		if err != nil {
			issues = append(issues, PreflightIssue{
				RowID:    row.ID,
				Severity: "error",
				Message:  fmt.Sprintf("源文件不存在或不可访问: %s (%v)", srcPath, err),
			})
		} else if info.IsDir() {
			issues = append(issues, PreflightIssue{
				RowID:    row.ID,
				Severity: "error",
				Message:  fmt.Sprintf("源路径是目录而非文件: %s", srcPath),
			})
		} else if info.Size() == 0 {
			issues = append(issues, PreflightIssue{
				RowID:    row.ID,
				Severity: "error",
				Message:  fmt.Sprintf("源文件为 0 字节占位文件: %s", srcPath),
			})
		}

		ext := strings.ToLower(filepath.Ext(srcPath))
		if ext == ".xlsx" && !opts.XLSXEnabled {
			issues = append(issues, PreflightIssue{
				RowID:    row.ID,
				Severity: "error",
				Message:  fmt.Sprintf("xlsx 支持已关闭，无法处理: %s", srcPath),
			})
		}
		if (ext == ".doc" || ext == ".xls") && opts.SofficeResolved == "" {
			issues = append(issues, PreflightIssue{
				RowID:    row.ID,
				Severity: "warn",
				Message:  fmt.Sprintf("未检测到 soffice，旧格式 %s 将在执行阶段报失败并提示人工预转换", ext),
			})
		}

		if residuals := nameutil.DetectVersionResiduals(dstPath, opts.VersionRules); len(residuals) > 0 {
			issues = append(issues, PreflightIssue{
				RowID:    row.ID,
				Severity: "warn",
				Message:  fmt.Sprintf("目标文件名残留版本标识: %s", strings.Join(residuals, ", ")),
			})
		}
	}

	// Emit duplicate target errors for EVERY conflicting row so none silently overwrites another.
	for normDst, owners := range targetOwners {
		if len(owners) > 1 {
			dstPath := targetPaths[normDst]
			for _, id := range owners {
				issues = append(issues, PreflightIssue{
					RowID:    id,
					Severity: "error",
					Message:  fmt.Sprintf("目标路径冲突 (%s)，涉及行: %s", dstPath, strings.Join(owners, ", ")),
				})
			}
		}
	}
	return issues
}
