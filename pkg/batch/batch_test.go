package batch

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code-markdocx/pkg/frontmatter"
	"code-markdocx/pkg/gate"
	"code-markdocx/pkg/imgprep"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/vlm"
)

func buildMinimalDocx(t *testing.T, text string, imgBytes []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	rels := `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`
	imgXML := ""
	if len(imgBytes) > 0 {
		rels += `<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="media/diag.png"/>`
		imgXML = `<w:p><w:r><w:drawing><a:blip r:embed="rId1"/></w:drawing></w:r></w:p>`
	}
	rels += `</Relationships>`
	docXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"
            xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"
            xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>架构总览</w:t></w:r></w:p>
    <w:p><w:r><w:t>` + text + `</w:t></w:r></w:p>
    ` + imgXML + `
  </w:body>
</w:document>`
	styles := `<?xml version="1.0" encoding="UTF-8"?><w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:style w:type="paragraph" w:styleId="Heading1"><w:name w:val="heading 1"/><w:pPr><w:outlineLvl w:val="0"/></w:pPr></w:style></w:styles>`

	for name, body := range map[string]string{
		"word/styles.xml":              styles,
		"word/_rels/document.xml.rels": rels,
		"word/document.xml":            docXML,
	} {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(body))
	}
	if len(imgBytes) > 0 {
		w, _ := zw.Create("word/media/diag.png")
		_, _ = w.Write(imgBytes)
	}
	_ = zw.Close()
	return buf.Bytes()
}

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 40, G: 100, B: 180, A: 255})
		}
	}
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestConvertSingleMermaidAutoRepairAndSplitDir(t *testing.T) {
	dir := t.TempDir()
	pngData := makeTestPNG(t)
	inDoc := filepath.Join(dir, "arch.docx")
	outMD := filepath.Join(dir, "out", "arch.md")
	splitDir := filepath.Join(dir, "split")
	if err := os.WriteFile(inDoc, buildMinimalDocx(t, "正文。", pngData), 0644); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	vlmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// First call returns invalid Mermaid -> triggers 1 automatic RepairImage call
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"category\":\"uml_diagram\",\"diagram_type\":\"flowchart\",\"mermaid_code\":\"badDiag\\nA-->B\",\"summary\":\"broken\",\"confidence\":\"high\"}"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"category\":\"uml_diagram\",\"diagram_type\":\"flowchart\",\"mermaid_code\":\"flowchart TD\\nA-->B\",\"summary\":\"repaired\",\"confidence\":\"high\"}"}}]}`))
	}))
	defer vlmSrv.Close()

	client := vlm.NewClient(vlm.ClientConfig{
		BaseURL: vlmSrv.URL,
		APIKey:  "k",
		Model:   "m",
		Timeout: 3 * time.Second,
	})
	res, err := ConvertSingle(context.Background(), SingleConvertOptions{
		InputPath:       inDoc,
		OutputPath:      outMD,
		KeepPolicy:      mdpolish.KeepPolicyAuto,
		AssetNaming:     imgprep.NamingHash,
		VLMClient:       client,
		VLMConcurrency:  1,
		WithFrontmatter: true,
		FMTemplate:      frontmatter.DefaultTemplate(),
		SplitDir:        splitDir,
		RefDocMaxBytes:  524288,
		ConvertedAt:     "2026-12-26",
	})
	if err != nil {
		t.Fatalf("ConvertSingle failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls (initial + 1 auto repair), got %d", calls.Load())
	}
	mdBytes, _ := os.ReadFile(outMD)
	if !strings.Contains(string(mdBytes), "flowchart TD") {
		t.Fatalf("expected repaired mermaid in output:\n%s", string(mdBytes))
	}
	if len(res.SplitFiles) == 0 {
		t.Fatalf("expected split output files")
	}
	chunkBytes, _ := os.ReadFile(res.SplitFiles[0])
	if !strings.HasPrefix(string(chunkBytes), "---\n") {
		t.Fatalf("expected frontmatter on split chunk:\n%s", string(chunkBytes))
	}
}

func TestLoadManifestMinimalAndBOM(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "manifest.csv")
	// UTF-8 BOM + minimal 2 columns + trailing space inside quoted filename
	content := "\xEF\xBB\xBFinput,output_dir\n\"docs/design (EDS) .docx\",out/arch\n"
	if err := os.WriteFile(csvPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	rows, err := LoadManifest(csvPath)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	if len(rows) != 1 || rows[0].Input != "docs/design (EDS) .docx" || rows[0].OutputDir != "out/arch" || rows[0].Action != ActionConvert {
		t.Fatalf("unexpected row: %+v", rows)
	}
}

func TestBatchEndToEndResumeIdempotencyAndVLMFaultFallback(t *testing.T) {
	srcDir := t.TempDir()
	outDir := t.TempDir()
	stateFile := filepath.Join(outDir, "batch-state.json")
	reportCSV := filepath.Join(outDir, "batch-report.csv")
	verifyJSON := filepath.Join(outDir, "verify-report.json")
	reviewDir := filepath.Join(outDir, "review")

	png := makeTestPNG(t)
	doc1 := filepath.Join(srcDir, "good_V1.0.docx")
	docBad := filepath.Join(srcDir, "empty.docx")
	if err := os.WriteFile(doc1, buildMinimalDocx(t, "系统包含网关与认证。", png), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docBad, nil, 0644); err != nil {
		t.Fatal(err)
	}

	// Simulate VLM server failing with 500 -> should fall back to KeepOriginal with zero dead links
	vlmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	}))
	defer vlmSrv.Close()
	client := vlm.NewClient(vlm.ClientConfig{
		BaseURL:    vlmSrv.URL,
		APIKey:     "test",
		Model:      "mock",
		Timeout:    2 * time.Second,
		MaxRetries: 0,
		CacheDir:   filepath.Join(outDir, ".vlm-cache"),
	})

	manifestPath := filepath.Join(srcDir, "manifest.csv")
	manifest := "input,output_dir,output_file\n" +
		"good_V1.0.docx,arch,good.md\n" +
		"empty.docx,arch,empty.md\n"
	if err := os.WriteFile(manifestPath, []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}
	rows, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	opts := BatchOptions{
		SourceRoot:          srcDir,
		OutRoot:             outDir,
		Workers:             2,
		SkipPreflightErrors: true,
		StateFile:           stateFile,
		ReportCSV:           reportCSV,
		ReviewDir:           reviewDir,
		WithVerify:          true,
		VerifyReport:        verifyJSON,
		XLSXEnabled:         true,
		Defaults: SingleConvertOptions{
			AssetNaming:     imgprep.NamingHash,
			KeepPolicy:      mdpolish.KeepPolicyAuto,
			VLMClient:       client,
			VLMConcurrency:  2,
			WithFrontmatter: true,
			FMTemplate:      frontmatter.DefaultTemplate(),
			Rules:           gate.DefaultRuleConfig(),
			ConvertedAt:     "2026-12-26",
			ConvertedBy:     "code-markdocx/test",
		},
	}

	res1, err := RunBatch(context.Background(), rows, opts)
	if err != nil {
		t.Fatalf("RunBatch failed: %v", err)
	}
	if res1.DoneCount != 1 || res1.FailedCount != 1 {
		t.Fatalf("expected 1 done & 1 failed, got done=%d failed=%d rows=%+v", res1.DoneCount, res1.FailedCount, res1.Rows)
	}
	if res1.VerifyReport == nil || res1.VerifyReport.Summary.Errors != 0 {
		t.Fatalf("expected 0 verify errors (no dead links on VLM failure), got %+v", res1.VerifyReport)
	}

	goodMDPath := filepath.Join(outDir, "arch", "good.md")
	goodMD1, err := os.ReadFile(goodMDPath)
	if err != nil {
		t.Fatalf("missing good.md: %v", err)
	}
	if !strings.Contains(string(goodMD1), "![") || !strings.Contains(string(goodMD1), "assets/img-") {
		t.Fatalf("expected hash-named original asset link on VLM failure:\n%s", string(goodMD1))
	}

	// Second run: resume should skip completed good.md, retry empty.docx
	res2, err := RunBatch(context.Background(), rows, opts)
	if err != nil {
		t.Fatalf("RunBatch resume failed: %v", err)
	}
	if res2.SkippedCount != 1 || res2.FailedCount != 1 {
		t.Fatalf("expected resume skip=1 failed=1, got %+v", res2.Rows)
	}

	// Verify report JSON & BOM CSV written
	rawCSV, _ := os.ReadFile(reportCSV)
	if len(rawCSV) < 3 || rawCSV[0] != 0xEF || rawCSV[1] != 0xBB || rawCSV[2] != 0xBF {
		t.Fatalf("expected UTF-8 BOM on batch-report.csv")
	}
	rawJSON, _ := os.ReadFile(verifyJSON)
	var vr gate.Report
	if err := json.Unmarshal(rawJSON, &vr); err != nil {
		t.Fatalf("invalid verify-report.json: %v", err)
	}
}

func TestBatchPreflightBlocksDuplicateTargetsAndNormalizesOutputFile(t *testing.T) {
	srcDir := t.TempDir()
	outDir := t.TempDir()
	png := makeTestPNG(t)
	a := filepath.Join(srcDir, "XY_MC_V100R001C00_SSDS_V2.0.docx")
	b := filepath.Join(srcDir, "XY_MC_V2.0.docx")
	_ = os.WriteFile(a, buildMinimalDocx(t, "A", png), 0644)
	_ = os.WriteFile(b, buildMinimalDocx(t, "B", png), 0644)

	// Duplicate target must block batch and write NOTHING
	dupRows := []ManifestRow{
		{ID: "1", Input: "XY_MC_V100R001C00_SSDS_V2.0.docx", OutputDir: "dup", OutputFile: "same.md", Action: ActionConvert},
		{ID: "2", Input: "XY_MC_V2.0.docx", OutputDir: "dup", OutputFile: "same.md", Action: ActionConvert},
	}
	pfReport := filepath.Join(outDir, "preflight.json")
	_, err := RunBatch(context.Background(), dupRows, BatchOptions{
		SourceRoot:      srcDir,
		OutRoot:         outDir,
		PreflightReport: pfReport,
		ReportCSV:       filepath.Join(outDir, "dup-report.csv"),
	})
	if err == nil {
		t.Fatalf("expected PreflightError for duplicate target")
	}
	if _, statErr := os.Stat(filepath.Join(outDir, "dup", "same.md")); !os.IsNotExist(statErr) {
		t.Fatalf("duplicate target must not write output file")
	}
	if _, statErr := os.Stat(pfReport); statErr != nil {
		t.Fatalf("expected preflight report written: %v", statErr)
	}

	// Omitted output_file strips versions automatically -> zero V-VERSION-RESIDUAL warning
	cleanRows := []ManifestRow{
		{ID: "10", Input: "XY_MC_V100R001C00_SSDS_V2.0.docx", OutputDir: "norm", Action: ActionConvert},
	}
	res, err := RunBatch(context.Background(), cleanRows, BatchOptions{
		SourceRoot: srcDir,
		OutRoot:    outDir,
		WithVerify: true,
		Defaults: SingleConvertOptions{
			NoVLM:           true,
			AssetNaming:     imgprep.NamingHash,
			KeepPolicy:      mdpolish.KeepPolicyAuto,
			WithFrontmatter: true,
			FMTemplate:      frontmatter.DefaultTemplate(),
			Rules:           gate.DefaultRuleConfig(),
			ConvertedAt:     "2026-12-26",
		},
	})
	if err != nil {
		t.Fatalf("RunBatch clean normalized failed: %v", err)
	}
	expectedPath := filepath.Join(outDir, "norm", "XY_MC_SSDS.md")
	if _, err := os.Stat(expectedPath); err != nil {
		t.Fatalf("expected normalized output %s: %v (got %s)", expectedPath, err, res.Rows[0].Output)
	}
	if res.VerifyReport.Summary.Errors != 0 || res.VerifyReport.Summary.Warnings != 0 {
		t.Fatalf("expected 0 verify errors & warnings on normalized output, got %+v", res.VerifyReport)
	}
}

func TestResolveDocumentTitleAvoidsGenericHeadings(t *testing.T) {
	if got := resolveDocumentTitle("", "简介", "XY SW SSCF软件架构设计说明书(SSDS)"); got != "XY SW SSCF软件架构设计说明书(SSDS)" {
		t.Fatalf("expected filename fallback for 简介, got %q", got)
	}
	if got := resolveDocumentTitle("", "1. 概述", "MC子系统架构设计"); got != "MC子系统架构设计" {
		t.Fatalf("expected filename fallback for 1. 概述, got %q", got)
	}
	if got := resolveDocumentTitle("", "登录认证架构", "doc1"); got != "登录认证架构" {
		t.Fatalf("expected specific H1 preserved, got %q", got)
	}
	if got := resolveDocumentTitle("显式标题", "登录认证架构", "doc1"); got != "显式标题" {
		t.Fatalf("expected explicit override to win, got %q", got)
	}
}

func TestConvertSingleTableImageNoOrphanAsset(t *testing.T) {
	dir := t.TempDir()
	pngData := makeTestPNG(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string]string{
		"word/styles.xml":              `<?xml version="1.0" encoding="UTF-8"?><w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:style w:type="paragraph" w:styleId="Heading1"><w:name w:val="heading 1"/><w:pPr><w:outlineLvl w:val="0"/></w:pPr></w:style></w:styles>`,
		"word/_rels/document.xml.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="r1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="media/cell.png"/></Relationships>`,
		"word/document.xml":            `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><w:body><w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>简介</w:t></w:r></w:p><w:tbl><w:tr><w:tc><w:p><w:r><w:t>架构图</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:drawing><a:blip r:embed="r1"/></w:drawing></w:r></w:p></w:tc></w:tr></w:tbl></w:body></w:document>`,
	}
	for k, v := range entries {
		w, _ := zw.Create(k)
		_, _ = w.Write([]byte(v))
	}
	iw, _ := zw.Create("word/media/cell.png")
	_, _ = iw.Write(pngData)
	_ = zw.Close()

	inDoc := filepath.Join(dir, "XY架构说明书_V2.0.docx")
	outDir := filepath.Join(dir, "out")
	outMD := filepath.Join(outDir, "arch.md")
	_ = os.WriteFile(inDoc, buf.Bytes(), 0644)

	res, err := ConvertSingle(context.Background(), SingleConvertOptions{
		InputPath:       inDoc,
		OutputPath:      outMD,
		NoVLM:           true,
		AssetNaming:     imgprep.NamingHash,
		KeepPolicy:      mdpolish.KeepPolicyAuto,
		WithFrontmatter: true,
		FMTemplate:      frontmatter.DefaultTemplate(),
		ConvertedAt:     "2026-12-26",
	})
	if err != nil {
		t.Fatalf("ConvertSingle failed: %v", err)
	}
	mdBytes, _ := os.ReadFile(outMD)
	fields, _, _, _ := frontmatter.Parse(string(mdBytes))
	if fields["title"] != "XY架构说明书" {
		t.Fatalf("expected title fallback to clean filename, got %v", fields["title"])
	}
	refs := mdpolish.ReferencedAssets(string(mdBytes))
	if len(refs) != 1 || len(res.KeptAssetFilenames) != 1 || refs[0] != res.KeptAssetFilenames[0] {
		t.Fatalf("expected referenced assets == kept assets, refs=%v kept=%v", refs, res.KeptAssetFilenames)
	}
	rep, err := gate.VerifyDir(outDir, gate.DefaultRuleConfig())
	if err != nil || rep.Summary.Errors != 0 || rep.Summary.Warnings != 0 {
		t.Fatalf("expected clean verify with zero orphans, got %+v err=%v", rep, err)
	}
}

func TestConvertSingleInvalidMermaidDowngradesToOriginal(t *testing.T) {
	dir := t.TempDir()
	pngData := makeTestPNG(t)
	inDoc := filepath.Join(dir, "bad_mermaid.docx")
	outDir := filepath.Join(dir, "out")
	outMD := filepath.Join(outDir, "bad_mermaid.md")
	if err := os.WriteFile(inDoc, buildMinimalDocx(t, "架构说明。", pngData), 0644); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	vlmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"category\":\"uml_diagram\",\"diagram_type\":\"flowchart\",\"mermaid_code\":\"badDiag\\nA[unclosed\",\"summary\":\"调用链路摘要\",\"confidence\":\"high\"}"}}]}`))
	}))
	defer vlmSrv.Close()

	client := vlm.NewClient(vlm.ClientConfig{
		BaseURL:  vlmSrv.URL,
		APIKey:   "k",
		Model:    "m",
		Timeout:  3 * time.Second,
		CacheDir: filepath.Join(dir, "cache"),
	})
	res, err := ConvertSingle(context.Background(), SingleConvertOptions{
		InputPath:        inDoc,
		OutputPath:       outMD,
		KeepPolicy:       mdpolish.KeepPolicyAuto,
		AssetNaming:      imgprep.NamingHash,
		VLMClient:        client,
		VLMConcurrency:   1,
		MermaidValidator: mdpolish.NewMermaidValidator(mdpolish.MermaidValidatorOptions{Mode: "go"}),
		WithFrontmatter:  true,
		FMTemplate:       frontmatter.DefaultTemplate(),
		ConvertedAt:      "2026-12-29",
	})
	if err != nil {
		t.Fatalf("ConvertSingle failed: %v", err)
	}
	// 1 initial + 2 default auto-repairs = 3 calls
	if calls.Load() != 3 {
		t.Fatalf("expected 3 VLM calls (1 initial + 2 auto-repairs), got %d", calls.Load())
	}
	mdBytes, _ := os.ReadFile(outMD)
	mdStr := string(mdBytes)
	if strings.Contains(mdStr, "```mermaid") {
		t.Fatalf("invalid mermaid must not be persisted:\n%s", mdStr)
	}
	if !strings.Contains(mdStr, "assets/img-") || !strings.Contains(mdStr, "调用链路摘要") {
		t.Fatalf("expected downgrade to original image + summary:\n%s", mdStr)
	}
	if len(res.Warnings) == 0 {
		t.Fatalf("expected downgrade warning recorded")
	}
	rep, err := gate.VerifyDir(outDir, gate.DefaultRuleConfig())
	if err != nil || rep.Summary.Errors != 0 || rep.Summary.Warnings != 0 {
		t.Fatalf("expected clean verify after downgrade, got %+v err=%v", rep, err)
	}
}
