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
		SourceRoot:   srcDir,
		OutRoot:      outDir,
		Workers:      2,
		StateFile:    stateFile,
		ReportCSV:    reportCSV,
		ReviewDir:    reviewDir,
		WithVerify:   true,
		VerifyReport: verifyJSON,
		XLSXEnabled:  true,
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
