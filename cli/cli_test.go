package cli

import (
	"archive/zip"
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeDocxWithImage(t *testing.T, bodyText string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 30, G: 90, B: 180, A: 255})
		}
	}
	var imgBuf bytes.Buffer
	_ = png.Encode(&imgBuf, img)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string]string{
		"word/styles.xml":              `<?xml version="1.0" encoding="UTF-8"?><w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:style w:type="paragraph" w:styleId="Heading1"><w:name w:val="heading 1"/><w:pPr><w:outlineLvl w:val="0"/></w:pPr></w:style></w:styles>`,
		"word/_rels/document.xml.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="media/a.png"/></Relationships>`,
		"word/document.xml":            `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><w:body><w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>CLI 端到端</w:t></w:r></w:p><w:p><w:r><w:t>` + bodyText + `</w:t></w:r></w:p><w:p><w:r><w:drawing><a:blip r:embed="rId1"/></w:drawing></w:r></w:p></w:body></w:document>`,
	}
	for k, v := range entries {
		w, _ := zw.Create(k)
		_, _ = w.Write([]byte(v))
	}
	iw, _ := zw.Create("word/media/a.png")
	_, _ = iw.Write(imgBuf.Bytes())
	_ = zw.Close()
	return buf.Bytes()
}

func TestCLISubcommandsEndToEnd(t *testing.T) {
	dir := t.TempDir()

	// 1. Explicit missing --config returns exit code 2
	if code := RunConvert([]string{"--config", filepath.Join(dir, "nope.yaml"), "in.docx"}); code != 2 {
		t.Fatalf("expected exit code 2 for missing explicit --config, got %d", code)
	}

	// 2. doctor --skip-vlm returns 0
	if code := RunDoctor([]string{"--skip-vlm", "--out-dir", dir}); code != 0 {
		t.Fatalf("expected doctor exit code 0, got %d", code)
	}

	// 3. convert with --no-vlm, --with-frontmatter, asset persistence, and verify
	inDoc := filepath.Join(dir, "arch_V1.0.docx")
	outMD := filepath.Join(dir, "out", "arch.md")
	if err := os.WriteFile(inDoc, makeDocxWithImage(t, "架构正文"), 0644); err != nil {
		t.Fatal(err)
	}
	if code := RunConvert([]string{"--no-vlm", "--with-frontmatter", "-o", outMD, inDoc}); code != 0 {
		t.Fatalf("convert failed with code %d", code)
	}
	mdBytes, err := os.ReadFile(outMD)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(mdBytes), "---\n") || !strings.Contains(string(mdBytes), "assets/img-") {
		t.Fatalf("expected frontmatter and hash asset link:\n%s", string(mdBytes))
	}

	// verify clean output -> exit code 0
	reportJSON := filepath.Join(dir, "verify.json")
	if code := RunVerify([]string{"--path", filepath.Join(dir, "out"), "--report", reportJSON}); code != 0 {
		t.Fatalf("expected verify exit code 0 on clean output, got %d", code)
	}

	// 4. verify secret -> exit code 1
	secretMD := filepath.Join(dir, "secret.md")
	_ = os.WriteFile(secretMD, []byte("# Secret\n\ntoken=sk-1234567890abcdef123456\n"), 0644)
	if code := RunVerify([]string{"--path", secretMD}); code != 1 {
		t.Fatalf("expected verify exit code 1 on secret, got %d", code)
	}

	// 5. verify warn + --strict -> exit code 3 (with valid frontmatter)
	warnMD := filepath.Join(dir, "warn.md")
	_ = os.WriteFile(warnMD, []byte("---\ntitle: Warn\nstatus: imported\n---\n\n# Warn\n\nTODO fix me\n"), 0644)
	if code := RunVerify([]string{"--path", warnMD, "--strict"}); code != 3 {
		t.Fatalf("expected verify exit code 3 in strict warn mode, got %d", code)
	}

	// 5b. verify default config rejects missing frontmatter -> exit code 1
	noFMMD := filepath.Join(dir, "nofm.md")
	_ = os.WriteFile(noFMMD, []byte("# No Frontmatter\n"), 0644)
	if code := RunVerify([]string{"--path", noFMMD}); code != 1 {
		t.Fatalf("expected verify exit code 1 for missing frontmatter, got %d", code)
	}

	// 5c. verify --config reads verify.fail_on: warn
	warnCfgPath := filepath.Join(dir, "warn-config.yaml")
	_ = os.WriteFile(warnCfgPath, []byte("verify:\n  fail_on: warn\n"), 0644)
	if code := RunVerify([]string{"--config", warnCfgPath, "--path", warnMD}); code != 3 {
		t.Fatalf("expected verify --config fail_on:warn exit code 3, got %d", code)
	}

	// 5d. convert rejects trailing flags after positional input -> exit code 2
	if code := RunConvert([]string{inDoc, "-o", filepath.Join(dir, "wrong.md")}); code != 2 {
		t.Fatalf("expected convert exit code 2 for trailing flag after input, got %d", code)
	}

	// 6. frontmatter standalone command
	plainMD := filepath.Join(dir, "plain.md")
	_ = os.WriteFile(plainMD, []byte("# Plain Title\n\nHello\n"), 0644)
	if code := RunFrontmatter([]string{"--in", plainMD, "--target-repo", "repo-a"}); code != 0 {
		t.Fatalf("frontmatter command failed with code %d", code)
	}
	fmOut, _ := os.ReadFile(plainMD)
	if !strings.Contains(string(fmOut), "target_repo: repo-a") {
		t.Fatalf("expected injected target_repo:\n%s", string(fmOut))
	}

	// 7. normalize-name
	if code := RunNormalizeName([]string{"XY_V100R001C00_V2.0.docx"}); code != 0 {
		t.Fatalf("normalize-name failed with code %d", code)
	}
	// 8. batch minimal 2-column manifest
	manifest := filepath.Join(dir, "manifest.csv")
	_ = os.WriteFile(manifest, []byte("input,output_dir\n"+inDoc+","+filepath.Join(dir, "batch-out")+"\n"), 0644)
	if code := RunBatch([]string{
		"--manifest", manifest,
		"--no-vlm",
		"--with-frontmatter",
		"--with-verify",
		"--state", filepath.Join(dir, "state.json"),
		"--report", filepath.Join(dir, "report.csv"),
		"--verify-report", filepath.Join(dir, "batch-verify.json"),
	}); code != 0 {
		t.Fatalf("batch command failed with code %d", code)
	}

	// 9. batch duplicate target fails preflight with exit code 2
	dupManifest := filepath.Join(dir, "dup-manifest.csv")
	_ = os.WriteFile(dupManifest, []byte(
		"input,output_dir,output_file\n"+
			inDoc+","+filepath.Join(dir, "dup-out")+",same.md\n"+
			inDoc+","+filepath.Join(dir, "dup-out")+",same.md\n"), 0644)
	if code := RunBatch([]string{
		"--manifest", dupManifest,
		"--no-vlm",
		"--report", filepath.Join(dir, "dup-report.csv"),
		"--preflight-report", filepath.Join(dir, "pf.json"),
	}); code != 2 {
		t.Fatalf("expected batch exit code 2 for preflight duplicate target, got %d", code)
	}
}
