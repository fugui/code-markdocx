package batch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"code-markdocx/pkg/docxparser"
	"code-markdocx/pkg/frontmatter"
	"code-markdocx/pkg/gate"
	"code-markdocx/pkg/imgprep"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/nameutil"
	"code-markdocx/pkg/pathutil"
	"code-markdocx/pkg/vlm"
	"code-markdocx/pkg/xlsxparser"
)

// SingleConvertOptions controls converting one document (.docx, .xlsx, or .doc/.xls via soffice).
type SingleConvertOptions struct {
	InputPath          string
	OutputPath         string
	SourceDisplayPath  string
	TitleOverride      string
	Layer              string
	DocType            string
	TargetRepo         string
	Tags               []string
	ConvertedAt        string
	ConvertedBy        string
	StripTOC           bool
	StripCover         bool
	StripRevisionTable bool
	MinImagePx         int
	MaxImageDim        int
	DedupeLogoThresh   int
	SofficePath        string
	RefDocMaxBytes     int64
	AssetNaming        string // hash | sequence
	KeepPolicy         mdpolish.KeepPolicy
	NoVLM              bool
	AILayout           bool
	Glossary           string
	VLMClient          *vlm.Client
	VLMModel           string
	VLMConcurrency     int
	MermaidValidator   mdpolish.MermaidSyntaxValidator
	MermaidMaxRepairs  int // 0 defaults to mdpolish.DefaultMermaidMaxRepairs (2); <0 disables auto-repair
	Redact             bool
	Rules              *gate.RuleConfig
	WithFrontmatter    bool
	FMTemplate         *frontmatter.Template
	FMOverwrite        bool
	SplitDir           string
	ReviewHTMLPath     string
	XLSXEnabled        bool
	XLSXSheets         []string
	XLSXMaxRows        int
	XLSXMaxCols        int
	XLSXHeaderRows     int
	XLSXMergeStyle     string // top_left (default) | fill | fill_marked
	ZipLimits          docxparser.ZipLimits
	VersionRules       []nameutil.Rule
}

// SingleConvertResult summarizes the outcome of converting one document.
type SingleConvertResult struct {
	OutputPath         string
	SourceSHA256       string
	ByteSize           int
	ImagesTotal        int
	ImagesDone         int
	ImagesFailed       int
	ImagesKeptOrig     int
	MermaidBlocks      int
	SplitFiles         []string
	Warnings           []string
	AuditRecords       []gate.AuditRecord
	Preflight          mdpolish.PreflightReport
	States             []*mdpolish.ImageState
	PreparedByID       map[string]*imgprep.PreparedImage
	KeptAssetFilenames []string
}

// ConvertSingle executes the full single-document conversion pipeline used by both
// `convert` and `batch`.
func ConvertSingle(ctx context.Context, opts SingleConvertOptions) (*SingleConvertResult, error) {
	if opts.RefDocMaxBytes <= 0 {
		opts.RefDocMaxBytes = 524288
	}
	if opts.AssetNaming == "" {
		opts.AssetNaming = imgprep.NamingHash
	}
	if opts.KeepPolicy == "" {
		opts.KeepPolicy = mdpolish.KeepPolicyAuto
	}
	if opts.VLMConcurrency <= 0 {
		opts.VLMConcurrency = 3
	}
	if opts.Rules == nil {
		opts.Rules = gate.DefaultRuleConfig()
	}
	if opts.ConvertedAt == "" {
		opts.ConvertedAt = time.Now().Format("2006-01-02")
	}
	if opts.ConvertedBy == "" {
		opts.ConvertedBy = "code-markdocx"
	}

	// Verify file exists and is non-empty; compute source SHA256.
	srcSHA, srcSize, err := hashFileSafe(opts.InputPath)
	if err != nil {
		return nil, err
	}
	if srcSize == 0 {
		return nil, fmt.Errorf("源文件为 0 字节: %s", opts.InputPath)
	}

	actualPath := opts.InputPath
	ext := strings.ToLower(filepath.Ext(opts.InputPath))
	var cleanupTmp string
	defer func() {
		if cleanupTmp != "" {
			_ = os.RemoveAll(cleanupTmp)
		}
	}()

	// Pre-convert legacy .doc / .xls via soffice
	if ext == ".doc" || ext == ".xls" {
		soffice := imgprep.DetectSoffice(opts.SofficePath)
		targetFmt := "docx"
		if ext == ".xls" {
			targetFmt = "xlsx"
		}
		tmpDir, terr := os.MkdirTemp("", "markdocx-preconv-*")
		if terr != nil {
			return nil, terr
		}
		cleanupTmp = tmpDir
		convertedPath, cerr := imgprep.ConvertOfficeDoc(soffice, opts.InputPath, targetFmt, tmpDir)
		if cerr != nil {
			return nil, fmt.Errorf("soffice 预转换失败（需人工预转换）: %w", cerr)
		}
		actualPath = convertedPath
		ext = "." + targetFmt
	}

	sourceDisplay := opts.SourceDisplayPath
	if sourceDisplay == "" {
		sourceDisplay = opts.InputPath
	}
	normRes := nameutil.NormalizeFilename(sourceDisplay, opts.VersionRules)
	sourceVersion := strings.Join(normRes.Versions, "_")

	var md string
	res := &SingleConvertResult{
		OutputPath:   opts.OutputPath,
		SourceSHA256: srcSHA,
	}

	if ext == ".xlsx" {
		if !opts.XLSXEnabled {
			return nil, fmt.Errorf("xlsx 支持未启用: %s", opts.InputPath)
		}
		wb, err := xlsxparser.ParseFile(actualPath, xlsxparser.ParseOptions{
			Sheets:     opts.XLSXSheets,
			MaxRows:    opts.XLSXMaxRows,
			MaxCols:    opts.XLSXMaxCols,
			HeaderRows: opts.XLSXHeaderRows,
			MergeStyle: opts.XLSXMergeStyle,
			ZipLimits:  opts.ZipLimits,
		})
		if err != nil {
			return nil, err
		}
		title := opts.TitleOverride
		if title == "" {
			title = normRes.BaseClean
		}
		md = wb.RenderMarkdown(title)
		res.Warnings = append(res.Warnings, wb.Warnings...)
		res.Preflight = mdpolish.Analyze(md, nil, opts.RefDocMaxBytes)
	} else {
		doc, err := docxparser.ParseFileWithLimits(actualPath, docxparser.ParseOptions{
			StripTOC:           opts.StripTOC,
			StripCover:         opts.StripCover,
			StripRevisionTable: opts.StripRevisionTable,
		}, opts.ZipLimits)
		if err != nil {
			return nil, err
		}
		mdpolish.FormatDocument(doc)

		prepped, err := imgprep.PrepareImages(doc.Images, imgprep.PrepOptions{
			MinImagePx:          opts.MinImagePx,
			MaxImageDim:         opts.MaxImageDim,
			DedupeLogoThreshold: opts.DedupeLogoThresh,
			SofficePath:         opts.SofficePath,
			AssetNaming:         opts.AssetNaming,
		})
		if err != nil {
			return nil, err
		}

		states := make(map[string]*mdpolish.ImageState, len(prepped))
		orderedStates := make([]*mdpolish.ImageState, 0, len(prepped))
		prepByID := make(map[string]*imgprep.PreparedImage, len(prepped))
		var vlmInputs []vlm.ConvertImageInput
		inputByID := make(map[string]vlm.ConvertImageInput)

		vlmActive := !opts.NoVLM && opts.VLMClient != nil
		for _, p := range prepped {
			a := p.Asset
			prepByID[a.ID] = p
			st := &mdpolish.ImageState{
				ImageID:           a.ID,
				OrigFilename:      a.OrigFilename,
				SectionPath:       a.SectionPath,
				Caption:           a.Caption,
				ContextBefore:     a.ContextBefore,
				ContextAfter:      a.ContextAfter,
				Width:             a.Width,
				Height:            a.Height,
				Status:            mdpolish.StatusPending,
				PreSkipped:        a.PreSkipped,
				Skipped:           a.PreSkipped,
				SkipReason:        a.SkipReason,
				AssetFilename:     p.AssetFilename,
				HasImageFile:      len(p.PreparedData) > 0,
				UnsupportedVector: a.UnsupportedVector,
				VectorWarning:     a.VectorWarning,
			}
			if a.PreSkipped {
				st.Status = mdpolish.StatusSkipped
			} else if a.UnsupportedVector {
				st.Status = mdpolish.StatusUnsupportedVector
			} else if vlmActive {
				in := vlm.ConvertImageInput{
					ImageID:       a.ID,
					ImageBytes:    p.PreparedData,
					ContentType:   p.PreparedCT,
					SectionPath:   a.SectionPath,
					Caption:       a.Caption,
					ContextBefore: a.ContextBefore,
					ContextAfter:  a.ContextAfter,
					GlossaryHints: opts.Glossary,
				}
				vlmInputs = append(vlmInputs, in)
				inputByID[a.ID] = in
			}
			states[a.ID] = st
			orderedStates = append(orderedStates, st)
		}

		if vlmActive && len(vlmInputs) > 0 {
			vlm.ProcessBatch(ctx, opts.VLMClient, vlmInputs, opts.VLMConcurrency, func(prog vlm.BatchProgress) {
				st := states[prog.ImageID]
				if st == nil {
					return
				}
				if prog.Err != nil {
					st.Status = mdpolish.StatusFailed
					st.Error = prog.Err.Error()
					return
				}
				applyVLMResult(st, prog.Result)
			})

			// Sanitize, validate, and auto-repair generated Mermaid blocks before persistence.
			maxRepairs := opts.MermaidMaxRepairs
			if maxRepairs == 0 {
				maxRepairs = mdpolish.DefaultMermaidMaxRepairs
			} else if maxRepairs < 0 {
				maxRepairs = 0
			}
			for _, st := range orderedStates {
				if st.Status != mdpolish.StatusDone || strings.TrimSpace(st.MermaidCode) == "" {
					continue
				}
				if st.Category == vlm.CategoryTableShot || st.Category == vlm.CategoryCodeShot || st.Category == vlm.CategoryUIOrDecorative {
					continue
				}
				in := inputByID[st.ImageID]
				outcome := mdpolish.ValidateAndRepairMermaid(ctx, in, &vlm.VLMResult{
					Category:      st.Category,
					DiagramType:   st.DiagramType,
					MermaidCode:   st.MermaidCode,
					MarkdownTable: st.MarkdownTable,
					CodeLanguage:  st.CodeLanguage,
					CodeContent:   st.CodeContent,
					Summary:       st.Summary,
					Confidence:    st.Confidence,
					Notes:         st.Notes,
				}, mdpolish.MermaidRepairOptions{
					VLMClient:         opts.VLMClient,
					Validator:         opts.MermaidValidator,
					MaxRepairAttempts: maxRepairs,
				})
				if outcome.Valid {
					applyVLMResult(st, outcome.Result)
					st.MermaidError = ""
					continue
				}
				// Still invalid after repair: clear Mermaid and downgrade to KeepOriginal if auto/all.
				res.Warnings = append(res.Warnings, fmt.Sprintf(
					"图片 %s Mermaid 语法校验失败（后端=%s，已自动修复 %d 次：%s），已降级保留原图",
					st.ImageID, outcome.ValidatorUsed, outcome.RepairAttempts, outcome.Error,
				))
				st.MermaidCode = ""
				st.MermaidError = outcome.Error
				st.Confidence = vlm.ConfidenceLow
			}
		}

		if vlmActive {
			codeTasks := mdpolish.ExtractCodePolishTasks(doc, opts.Glossary, 12)
			if len(codeTasks) > 0 {
				codeInputs := make([]vlm.CodePolishInput, 0, len(codeTasks))
				for _, t := range codeTasks {
					codeInputs = append(codeInputs, t.Input)
				}
				codeResults := vlm.ProcessCodePolishBatch(ctx, opts.VLMClient, codeInputs, opts.VLMConcurrency, nil)
				mdpolish.ApplyCodePolishResults(doc, codeTasks, codeResults)
			}
			if opts.AILayout {
				layoutChunks := mdpolish.ExtractLayoutPolishChunks(doc, opts.Glossary, 8)
				if len(layoutChunks) > 0 {
					if layoutResults, lerr := vlm.ProcessLayoutPolishBatch(ctx, opts.VLMClient, layoutChunks, opts.VLMConcurrency, nil); lerr == nil {
						var allOps []vlm.LayoutPolishOp
						for _, ch := range layoutChunks {
							if lr := layoutResults[ch.ChunkID]; lr != nil && len(lr.Ops) > 0 {
								allOps = append(allOps, lr.Ops...)
							}
						}
						mdpolish.ApplyLayoutPolishOps(doc, allOps)
					}
				}
			}
		}

		// Apply keep policy (noVLM + auto behaves like all, excluding pre-skipped icons and unsupported vectors).
		mdpolish.ApplyKeepPolicy(orderedStates, opts.KeepPolicy, !vlmActive)

		// Assemble Markdown and persist ONLY assets actually referenced by the assembled Markdown.
		md = mdpolish.Assemble(doc, states)
		refSet := make(map[string]bool)
		for _, r := range mdpolish.ReferencedAssets(md) {
			refSet[r] = true
		}
		mdDir := filepath.Dir(opts.OutputPath)
		assetsDir := filepath.Join(mdDir, "assets")
		keptSet := make(map[string][]byte)
		for _, st := range orderedStates {
			if st.KeepOriginal && st.AssetFilename != "" && refSet[st.AssetFilename] {
				if p := prepByID[st.ImageID]; p != nil && len(p.PreparedData) > 0 {
					keptSet[st.AssetFilename] = p.PreparedData
				}
			}
		}
		for fname, data := range keptSet {
			assetPath := filepath.Join(assetsDir, fname)
			if err := pathutil.WriteFileAtomic(assetPath, data, 0644); err != nil {
				return nil, fmt.Errorf("write asset %s: %w", assetPath, err)
			}
			res.KeptAssetFilenames = append(res.KeptAssetFilenames, fname)
		}

		res.Preflight = mdpolish.Analyze(md, orderedStates, opts.RefDocMaxBytes)
		res.ImagesTotal = res.Preflight.ImageStats.Total
		res.ImagesDone = res.Preflight.ImageStats.Done
		res.ImagesFailed = res.Preflight.ImageStats.Failed
		res.ImagesKeptOrig = len(res.KeptAssetFilenames)
		res.MermaidBlocks = res.Preflight.MermaidBlockCount
		res.States = orderedStates
		res.PreparedByID = prepByID
	}

	if opts.Redact {
		redacted, audit := gate.Redact(md, opts.OutputPath, opts.Rules)
		md = redacted
		res.AuditRecords = audit
	}

	baseTitle := resolveDocumentTitle(opts.TitleOverride, frontmatter.ExtractFirstH1(md), normRes.BaseClean)

	if opts.WithFrontmatter {
		fmVars := frontmatter.Vars{
			Title:         baseTitle,
			SourcePath:    pathutil.NormalizeSlash(sourceDisplay),
			SourceVersion: sourceVersion,
			TargetRepo:    opts.TargetRepo,
			DocType:       opts.DocType,
			Layer:         opts.Layer,
			ConvertedAt:   opts.ConvertedAt,
			ConvertedBy:   opts.ConvertedBy,
			SourceSHA256:  srcSHA,
			Tags:          opts.Tags,
		}
		injected, _, err := frontmatter.Inject(md, opts.FMTemplate, fmVars, frontmatter.InjectOptions{Overwrite: opts.FMOverwrite})
		if err != nil {
			return nil, err
		}
		md = injected
	}

	if err := pathutil.WriteFileAtomic(opts.OutputPath, []byte(md), 0644); err != nil {
		return nil, fmt.Errorf("write markdown %s: %w", opts.OutputPath, err)
	}
	res.ByteSize = len(md)

	if opts.SplitDir != "" {
		if err := os.MkdirAll(opts.SplitDir, 0755); err != nil {
			return nil, fmt.Errorf("create split dir %s: %w", opts.SplitDir, err)
		}
		_, _, bodyOnly, _ := frontmatter.Parse(md)
		chunks := mdpolish.SplitByH2(bodyOnly, filepath.Base(opts.OutputPath), opts.RefDocMaxBytes)
		srcAssetsDir := filepath.Join(filepath.Dir(opts.OutputPath), "assets")
		splitAssetsDir := filepath.Join(opts.SplitDir, "assets")
		for _, ch := range chunks {
			chunkMD := ch.Content
			if opts.WithFrontmatter {
				chunkTitle := baseTitle
				if ch.Title != "" && ch.Title != chunkTitle {
					chunkTitle = baseTitle + " - " + ch.Title
				}
				fmVars := frontmatter.Vars{
					Title:         chunkTitle,
					SourcePath:    pathutil.NormalizeSlash(sourceDisplay),
					SourceVersion: sourceVersion,
					TargetRepo:    opts.TargetRepo,
					DocType:       opts.DocType,
					Layer:         opts.Layer,
					ConvertedAt:   opts.ConvertedAt,
					ConvertedBy:   opts.ConvertedBy,
					SourceSHA256:  srcSHA,
					Tags:          opts.Tags,
				}
				if injected, _, err := frontmatter.Inject(chunkMD, opts.FMTemplate, fmVars, frontmatter.InjectOptions{Overwrite: true}); err == nil {
					chunkMD = injected
				}
			}
			dest := filepath.Join(opts.SplitDir, ch.Filename)
			if err := pathutil.WriteFileAtomic(dest, []byte(chunkMD), 0644); err != nil {
				return nil, fmt.Errorf("write split file %s: %w", dest, err)
			}
			res.SplitFiles = append(res.SplitFiles, dest)
			for _, assetName := range mdpolish.ReferencedAssets(chunkMD) {
				if data, err := pathutil.ReadFileSafe(filepath.Join(srcAssetsDir, assetName)); err == nil {
					if werr := pathutil.WriteFileAtomic(filepath.Join(splitAssetsDir, assetName), data, 0644); werr != nil {
						return nil, werr
					}
				}
			}
		}
	}

	if opts.ReviewHTMLPath != "" && len(res.States) > 0 {
		htmlDoc := BuildOfflineReviewHTML(filepath.Base(opts.InputPath), res.States, res.PreparedByID)
		if err := pathutil.WriteFileAtomic(opts.ReviewHTMLPath, []byte(htmlDoc), 0644); err != nil {
			return nil, fmt.Errorf("write review html %s: %w", opts.ReviewHTMLPath, err)
		}
	}

	return res, nil
}

func applyVLMResult(st *mdpolish.ImageState, r *vlm.VLMResult) {
	if r == nil {
		return
	}
	st.Status = mdpolish.StatusDone
	st.Category = r.Category
	st.DiagramType = r.DiagramType
	st.MermaidCode = r.MermaidCode
	st.MarkdownTable = r.MarkdownTable
	st.CodeLanguage = r.CodeLanguage
	st.CodeContent = r.CodeContent
	st.Summary = r.Summary
	st.Confidence = r.Confidence
	st.Notes = r.Notes
	if r.RecommendedSkip {
		st.Skipped = true
		st.Status = mdpolish.StatusSkipped
		st.SkipReason = "VLM 判定为非架构装饰/界面图"
	}
}

func hashFileSafe(p string) (shaHex string, size int64, err error) {
	f, err := pathutil.OpenSafe(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), info.Size(), nil
}

// PreflightError is returned by RunBatch when blocking preflight errors occur
// and SkipPreflightErrors is false.
type PreflightError struct {
	Issues []PreflightIssue
}

func (e *PreflightError) Error() string {
	errCount := 0
	for _, iss := range e.Issues {
		if iss.Severity == "error" {
			errCount++
		}
	}
	return fmt.Sprintf("清单预检失败: 发现 %d 个 error 级问题，已中止批处理（未写入任何目标文档）", errCount)
}

var (
	sectionPrefixRe = regexp.MustCompile(`^(?:第[一二三四五六七八九十百\d]+[章节条款]\s*|[Cc]hapter\s+\d+[\s.:：-]*|\d+(?:\.\d+)*[\s.、:：-]*|[一二三四五六七八九十]+[、.．\s]+)`)
	genericTitles   = map[string]bool{
		"简介": true, "概述": true, "引言": true, "背景": true, "前言": true,
		"总则": true, "目的": true, "范围": true, "目录": true, "文档说明": true,
		"版本说明": true, "编写目的": true, "文档概述": true, "修订历史": true, "修订记录": true,
		"overview": true, "introduction": true, "preface": true, "abstract": true,
		"background": true, "purpose": true, "scope": true, "toc": true,
	}
)

func isGenericSectionTitle(h1 string) bool {
	s := strings.TrimSpace(h1)
	if s == "" {
		return true
	}
	s = strings.TrimSpace(sectionPrefixRe.ReplaceAllString(s, ""))
	if s == "" {
		return true
	}
	return genericTitles[strings.ToLower(s)]
}

func resolveDocumentTitle(override, firstH1, cleanFilename string) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	if s := strings.TrimSpace(firstH1); s != "" && !isGenericSectionTitle(s) {
		return s
	}
	if s := strings.TrimSpace(cleanFilename); s != "" {
		return s
	}
	return strings.TrimSpace(firstH1)
}

// BatchOptions configures a manifest-driven batch run.
type BatchOptions struct {
	SourceRoot          string
	OutRoot             string
	Workers             int
	IncludeReview       bool
	Force               bool
	FailFast            bool
	SkipPreflightErrors bool
	PreflightReport     string
	StateFile           string
	ReportCSV           string
	AuditCSV            string
	ReviewDir           string
	WithVerify          bool
	VerifyReport        string
	FailOnVerify        bool
	StrictVerify        bool
	SofficeResolved     string
	Defaults            SingleConvertOptions
	XLSXEnabled         bool
	VersionRules        []nameutil.Rule
	ProgressFn          func(done, total int, row ReportRow)
}

// ReportRow records one row in batch-report.csv.
type ReportRow struct {
	ID             string
	Input          string
	Output         string
	Status         string
	DurationMS     int64
	ImagesTotal    int
	ImagesDone     int
	ImagesFailed   int
	ImagesKeptOrig int
	MermaidBlocks  int
	ByteSize       int
	VerifyErrors   int
	VerifyWarnings int
	Error          string
	Notes          string
}

// BatchResult aggregates results from running a manifest batch.
type BatchResult struct {
	PreflightIssues []PreflightIssue
	Rows            []ReportRow
	AuditRecords    []gate.AuditRecord
	VerifyReport    *gate.Report
	FailedCount     int
	SkippedCount    int
	DoneCount       int
}

// RunBatch executes preflight, concurrent conversion with resume state, optional review HTML,
// optional verify gate, and writes report/audit files.
func RunBatch(ctx context.Context, rows []ManifestRow, opts BatchOptions) (*BatchResult, error) {
	if opts.Workers <= 0 {
		opts.Workers = 2
	}
	opts.SofficeResolved = imgprep.DetectSoffice(opts.Defaults.SofficePath)

	preflightIssues := PreflightManifest(rows, opts)
	res := &BatchResult{
		PreflightIssues: preflightIssues,
		Rows:            make([]ReportRow, len(rows)),
	}

	if opts.PreflightReport != "" {
		if raw, merr := json.MarshalIndent(preflightIssues, "", "  "); merr == nil {
			_ = pathutil.WriteFileAtomic(opts.PreflightReport, raw, 0644)
		}
	}

	preflightErrMsgs := make(map[string][]string)
	hasPreflightErr := false
	for _, iss := range preflightIssues {
		if iss.Severity == "error" {
			hasPreflightErr = true
			preflightErrMsgs[iss.RowID] = append(preflightErrMsgs[iss.RowID], iss.Message)
		}
	}

	if hasPreflightErr && !opts.SkipPreflightErrors {
		for i, row := range rows {
			rr := ReportRow{ID: row.ID, Input: row.Input, Notes: row.Notes}
			if msgs := preflightErrMsgs[row.ID]; len(msgs) > 0 {
				rr.Status = StateFailed
				rr.Error = "preflight: " + strings.Join(msgs, " | ")
				res.FailedCount++
			} else {
				rr.Status = StateSkipped
				rr.Error = "预检阶段存在其他行 error，已整体中止"
				res.SkippedCount++
			}
			res.Rows[i] = rr
		}
		if opts.ReportCSV != "" {
			_ = WriteBatchReportCSV(opts.ReportCSV, res.Rows)
		}
		return res, &PreflightError{Issues: preflightIssues}
	}

	stateStore, err := OpenStateStore(opts.StateFile)
	if err != nil {
		return nil, fmt.Errorf("open state file %s: %w", opts.StateFile, err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type workItem struct {
		idx int
		row ManifestRow
	}
	jobs := make(chan workItem, len(rows))
	var wg sync.WaitGroup
	var auditMu sync.Mutex
	var imgStatsMu sync.Mutex
	imgStatsByOutput := make(map[string]mdpolish.ImageStats)
	var doneCounter atomic.Int32
	total := int32(len(rows))

	worker := func() {
		defer wg.Done()
		for item := range jobs {
			if msgs := preflightErrMsgs[item.row.ID]; len(msgs) > 0 {
				rr := ReportRow{
					ID:     item.row.ID,
					Input:  item.row.Input,
					Notes:  item.row.Notes,
					Status: StateFailed,
					Error:  "preflight: " + strings.Join(msgs, " | "),
				}
				res.Rows[item.idx] = rr
				if opts.ProgressFn != nil {
					opts.ProgressFn(int(doneCounter.Add(1)), int(total), rr)
				}
				continue
			}
			rr, stats := processManifestRow(runCtx, item.row, opts, stateStore, &auditMu, &res.AuditRecords)
			if stats != nil && rr.Output != "" {
				imgStatsMu.Lock()
				imgStatsByOutput[pathutil.NormalizeSlash(rr.Output)] = *stats
				imgStatsMu.Unlock()
			}
			res.Rows[item.idx] = rr
			if opts.ProgressFn != nil {
				opts.ProgressFn(int(doneCounter.Add(1)), int(total), rr)
			}
			if rr.Status == StateFailed && opts.FailFast {
				cancel()
			}
		}
	}

	for i := 0; i < opts.Workers; i++ {
		wg.Add(1)
		go worker()
	}
	for idx, row := range rows {
		jobs <- workItem{idx: idx, row: row}
	}
	close(jobs)
	wg.Wait()

	for _, rr := range res.Rows {
		switch rr.Status {
		case StateDone:
			res.DoneCount++
		case StateFailed:
			res.FailedCount++
		case StateSkipped:
			res.SkippedCount++
		}
	}

	if opts.ReviewDir != "" {
		_ = WriteReviewIndex(filepath.Join(opts.ReviewDir, "index.html"), res.Rows)
	}

	if opts.AuditCSV != "" && len(res.AuditRecords) > 0 {
		if err := gate.WriteAuditCSV(opts.AuditCSV, res.AuditRecords); err != nil {
			return res, fmt.Errorf("write audit csv: %w", err)
		}
	}

	if opts.WithVerify {
		vRep := &gate.Report{Files: make([]gate.FileReport, 0)}
		verifyMap := make(map[string]gate.FileReport)
		dirSet := make(map[string]bool)
		for _, rr := range res.Rows {
			if rr.Status != StateDone && rr.Status != StateSkipped {
				continue
			}
			if rr.Output == "" {
				continue
			}
			if _, err := pathutil.StatSafe(rr.Output); err != nil {
				continue
			}
			fr, err := gate.VerifyFile(rr.Output, opts.Defaults.Rules)
			if err != nil {
				continue
			}
			normOut := pathutil.NormalizeSlash(rr.Output)
			if opts.Defaults.Rules != nil && opts.Defaults.Rules.LowConfidenceRatioWarn > 0 {
				if st, ok := imgStatsByOutput[normOut]; ok && st.Total > 0 {
					ratio := float64(st.LowConfidence) / float64(st.Total)
					if ratio > opts.Defaults.Rules.LowConfidenceRatioWarn {
						fr.Warnings = append(fr.Warnings, gate.Finding{
							Rule:    "V-LOW-CONFIDENCE-RATIO",
							Message: fmt.Sprintf("低置信度图片占比 %.1f%% 超过阈值 %.1f%% (%d/%d)", ratio*100, opts.Defaults.Rules.LowConfidenceRatioWarn*100, st.LowConfidence, st.Total),
						})
					}
				}
			}
			verifyMap[normOut] = fr
			vRep.Files = append(vRep.Files, fr)
			dirSet[filepath.Dir(rr.Output)] = true
		}
		// Aggregate orphan assets across converted output directories
		for dir := range dirSet {
			assetsDir := filepath.Join(dir, "assets")
			entries, err := os.ReadDir(assetsDir)
			if err != nil {
				continue
			}
			refs := make(map[string]bool)
			dirEntries, _ := os.ReadDir(dir)
			for _, de := range dirEntries {
				if de.IsDir() || !strings.EqualFold(filepath.Ext(de.Name()), ".md") {
					continue
				}
				if b, rerr := pathutil.ReadFileSafe(filepath.Join(dir, de.Name())); rerr == nil {
					for _, ref := range mdpolish.ReferencedAssets(string(b)) {
						refs[ref] = true
					}
				}
			}
			var orphans []string
			for _, e := range entries {
				if !e.IsDir() && !refs[e.Name()] {
					orphans = append(orphans, e.Name())
				}
			}
			if len(orphans) > 0 {
				vRep.Files = append(vRep.Files, gate.FileReport{
					File:     pathutil.NormalizeSlash(assetsDir),
					Errors:   []gate.Finding{},
					Warnings: []gate.Finding{{Rule: "V-ORPHAN-ASSET", Message: fmt.Sprintf("孤儿资产: %s", strings.Join(orphans, ", "))}},
				})
			}
		}
		vRep.Summary = gate.Summary{Files: len(vRep.Files)}
		for _, fr := range vRep.Files {
			vRep.Summary.Errors += len(fr.Errors)
			vRep.Summary.Warnings += len(fr.Warnings)
		}
		for i := range res.Rows {
			if fr, ok := verifyMap[pathutil.NormalizeSlash(res.Rows[i].Output)]; ok {
				res.Rows[i].VerifyErrors = len(fr.Errors)
				res.Rows[i].VerifyWarnings = len(fr.Warnings)
			}
		}
		res.VerifyReport = vRep
		if opts.VerifyReport != "" {
			if err := gate.WriteReportJSON(opts.VerifyReport, vRep); err != nil {
				return res, fmt.Errorf("write verify report: %w", err)
			}
		}
	}

	if opts.ReportCSV != "" {
		if err := WriteBatchReportCSV(opts.ReportCSV, res.Rows); err != nil {
			return res, fmt.Errorf("write batch report csv: %w", err)
		}
	}

	return res, nil
}

func processManifestRow(
	ctx context.Context,
	row ManifestRow,
	opts BatchOptions,
	stateStore *StateStore,
	auditMu *sync.Mutex,
	auditAll *[]gate.AuditRecord,
) (ReportRow, *mdpolish.ImageStats) {
	start := time.Now()
	rr := ReportRow{
		ID:    row.ID,
		Input: row.Input,
		Notes: row.Notes,
	}

	if row.Action == ActionSkip || row.Action == ActionDefer {
		rr.Status = StateSkipped
		rr.Error = fmt.Sprintf("action=%s", row.Action)
		return rr, nil
	}
	if row.Action == ActionReview && !opts.IncludeReview {
		rr.Status = StateSkipped
		rr.Error = "action=review（未开启 --include-review）"
		return rr, nil
	}

	srcPath, dstPath, err := ResolvePathsWithRules(row, opts.SourceRoot, opts.OutRoot, opts.VersionRules)
	if err != nil {
		rr.Status = StateFailed
		rr.Error = err.Error()
		_ = stateStore.Set(RowState{ID: row.ID, Status: StateFailed, Error: err.Error(), Attempts: 1})
		return rr, nil
	}
	rr.Output = dstPath

	srcSHA, srcSize, err := hashFileSafe(srcPath)
	if err != nil {
		rr.Status = StateFailed
		rr.Error = err.Error()
		_ = stateStore.Set(RowState{ID: row.ID, Status: StateFailed, Output: dstPath, Error: err.Error(), Attempts: 1})
		return rr, nil
	}
	if srcSize == 0 {
		msg := "源文件为 0 字节占位文件"
		rr.Status = StateFailed
		rr.Error = msg
		_ = stateStore.Set(RowState{ID: row.ID, Status: StateFailed, Output: dstPath, Error: msg, Attempts: 1})
		return rr, nil
	}

	prev, hasPrev := stateStore.Get(row.ID)
	if !opts.Force && hasPrev && prev.Status == StateDone && prev.SourceSHA256 == srcSHA {
		if _, statErr := pathutil.StatSafe(dstPath); statErr == nil {
			rr.Status = StateSkipped
			rr.Error = "断点续跑跳过（源 SHA 未变且产物存在）"
			rr.DurationMS = time.Since(start).Milliseconds()
			return rr, nil
		}
	}

	if err := ctx.Err(); err != nil {
		rr.Status = StateFailed
		rr.Error = "任务已取消"
		return rr, nil
	}

	convOpts := opts.Defaults
	convOpts.InputPath = srcPath
	convOpts.OutputPath = dstPath
	convOpts.SourceDisplayPath = row.Input
	convOpts.TitleOverride = row.Title
	convOpts.Layer = row.Layer
	convOpts.DocType = row.DocType
	convOpts.TargetRepo = row.TargetRepo
	convOpts.Tags = row.Tags
	convOpts.XLSXEnabled = opts.XLSXEnabled
	if hasPrev && prev.ConvertedAt != "" && !opts.Force {
		convOpts.ConvertedAt = prev.ConvertedAt
	} else if convOpts.ConvertedAt == "" {
		convOpts.ConvertedAt = time.Now().Format("2006-01-02")
	}
	if opts.ReviewDir != "" {
		convOpts.ReviewHTMLPath = filepath.Join(opts.ReviewDir, row.ID+".html")
	}

	if err := applyRowOptions(&convOpts, row.Options); err != nil {
		rr.Status = StateFailed
		rr.Error = err.Error()
		_ = stateStore.Set(RowState{ID: row.ID, Status: StateFailed, Output: dstPath, Error: err.Error(), Attempts: prev.Attempts + 1, SourceSHA256: srcSHA})
		return rr, nil
	}

	sRes, err := ConvertSingle(ctx, convOpts)
	rr.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		rr.Status = StateFailed
		rr.Error = err.Error()
		_ = stateStore.Set(RowState{
			ID:           row.ID,
			Status:       StateFailed,
			Output:       dstPath,
			Error:        err.Error(),
			Attempts:     prev.Attempts + 1,
			SourceSHA256: srcSHA,
		})
		return rr, nil
	}

	if len(sRes.AuditRecords) > 0 {
		auditMu.Lock()
		*auditAll = append(*auditAll, sRes.AuditRecords...)
		auditMu.Unlock()
	}

	rr.Status = StateDone
	rr.ImagesTotal = sRes.ImagesTotal
	rr.ImagesDone = sRes.ImagesDone
	rr.ImagesFailed = sRes.ImagesFailed
	rr.ImagesKeptOrig = sRes.ImagesKeptOrig
	rr.MermaidBlocks = sRes.MermaidBlocks
	rr.ByteSize = sRes.ByteSize
	if len(sRes.Warnings) > 0 {
		rr.Error = strings.Join(sRes.Warnings, " | ")
	}
	_ = stateStore.Set(RowState{
		ID:           row.ID,
		Status:       StateDone,
		Output:       dstPath,
		Attempts:     prev.Attempts + 1,
		SourceSHA256: srcSHA,
		ConvertedAt:  convOpts.ConvertedAt,
	})
	statsCopy := sRes.Preflight.ImageStats
	return rr, &statsCopy
}

func applyRowOptions(opts *SingleConvertOptions, m map[string]string) error {
	if len(m) == 0 {
		return nil
	}
	parseBool := func(v string) bool {
		b, _ := strconv.ParseBool(strings.ToLower(strings.TrimSpace(v)))
		return b
	}
	for k, v := range m {
		switch k {
		case "strip_cover":
			opts.StripCover = parseBool(v)
		case "strip_toc":
			opts.StripTOC = parseBool(v)
		case "strip_revision_table":
			opts.StripRevisionTable = parseBool(v)
		case "no_vlm":
			opts.NoVLM = parseBool(v)
		case "redact":
			opts.Redact = parseBool(v)
		case "ai_layout":
			opts.AILayout = parseBool(v)
		case "keep_policy":
			opts.KeepPolicy = mdpolish.ParseKeepPolicy(v)
		case "asset_naming":
			opts.AssetNaming = strings.ToLower(strings.TrimSpace(v))
		case "glossary_file":
			b, err := pathutil.ReadFileSafe(v)
			if err != nil {
				return fmt.Errorf("load row glossary_file %s: %w", v, err)
			}
			opts.Glossary = strings.TrimSpace(string(b))
		case "sheets":
			if strings.EqualFold(strings.TrimSpace(v), "all") {
				opts.XLSXSheets = nil
			} else {
				var sheets []string
				for _, s := range strings.Split(v, ",") {
					if t := strings.TrimSpace(s); t != "" {
						sheets = append(sheets, t)
					}
				}
				opts.XLSXSheets = sheets
			}
		case "header_rows":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				opts.XLSXHeaderRows = n
			}
		case "max_rows":
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				opts.XLSXMaxRows = n
			}
		case "max_cols":
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				opts.XLSXMaxCols = n
			}
		case "merge_style":
			opts.XLSXMergeStyle = strings.ToLower(strings.TrimSpace(v))
		case "split_dir":
			opts.SplitDir = v
		}
	}
	return nil
}

// WriteBatchReportCSV writes batch-report.csv with a UTF-8 BOM for Excel compatibility.
func WriteBatchReportCSV(targetPath string, rows []ReportRow) error {
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(&buf)
	header := []string{
		"id", "input", "output", "status", "duration_ms",
		"images_total", "images_done", "images_failed", "images_kept_original",
		"mermaid_blocks", "byte_size", "verify_errors", "verify_warnings", "error", "notes",
	}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, r := range rows {
		if err := w.Write([]string{
			r.ID, r.Input, r.Output, r.Status, strconv.FormatInt(r.DurationMS, 10),
			strconv.Itoa(r.ImagesTotal), strconv.Itoa(r.ImagesDone), strconv.Itoa(r.ImagesFailed), strconv.Itoa(r.ImagesKeptOrig),
			strconv.Itoa(r.MermaidBlocks), strconv.Itoa(r.ByteSize),
			strconv.Itoa(r.VerifyErrors), strconv.Itoa(r.VerifyWarnings), r.Error, r.Notes,
		}); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return pathutil.WriteFileAtomic(targetPath, buf.Bytes(), 0644)
}
