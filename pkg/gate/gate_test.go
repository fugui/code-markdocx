package gate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifySecretRulesAllowlistAndRedactor(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "sample.md")
	content := strings.Join([]string{
		"---",
		"title: \"Demo\"",
		"status: imported",
		"source_path: \"docs/origin.docx\"",
		"---",
		"",
		"# Demo",
		"",
		"支持导出 .xlsx 报表（纯文本提及不应报错）。",
		"示例链接 https://user:pass@example.com/api 不应报错（命中 allowlist）。",
		"-----BEGIN RSA PRIVATE KEY-----",
		"token=sk-1234567890abcdef123456",
		"url=https://admin:realpass@internal.corp/db",
		"password = \"SuperSecret99\"",
		"![inline](data:image/png;base64," + strings.Repeat("A", 120) + ")",
		"[raw](files/design.docx)",
		"![miss](assets/missing.png)",
		"```mermaid",
		"unknownDiag",
		"```",
	}, "\n")
	if err := os.WriteFile(mdPath, []byte(content), 0644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	rulesPath := filepath.Join(dir, "rules.yaml")
	rulesYAML := `
allowlist:
  - 'example\.com'
require_frontmatter: true
`
	if err := os.WriteFile(rulesPath, []byte(rulesYAML), 0644); err != nil {
		t.Fatalf("write rules: %v", err)
	}
	cfg, err := LoadRuleConfig(rulesPath)
	if err != nil {
		t.Fatalf("LoadRuleConfig failed: %v", err)
	}

	rep, err := VerifyFile(mdPath, cfg)
	if err != nil {
		t.Fatalf("VerifyFile failed: %v", err)
	}

	hasRule := func(list []Finding, rule string) bool {
		for _, f := range list {
			if f.Rule == rule {
				return true
			}
		}
		return false
	}

	for _, wantErr := range []string{
		"V-SECRET-PEM_PRIVATE_KEY",
		"V-SECRET-TOKEN_PREFIX",
		"V-SECRET-URL_CREDENTIAL",
		"V-SECRET-KEY_ASSIGNMENT",
		"V-BASE64",
		"V-BINARY-REF",
		"V-ASSET-DEADLINK",
	} {
		if !hasRule(rep.Errors, wantErr) {
			t.Fatalf("expected error rule %s in %+v", wantErr, rep.Errors)
		}
	}
	// Ensure allowlisted example.com URL did not raise a second credential error
	urlCredCount := 0
	for _, f := range rep.Errors {
		if f.Rule == "V-SECRET-URL_CREDENTIAL" {
			urlCredCount++
		}
	}
	if urlCredCount != 1 {
		t.Fatalf("expected exactly 1 url_credential error (example.com allowlisted), got %d", urlCredCount)
	}
	// Only 1 binary ref error (files/design.docx), NOT source_path or plain text mention .xlsx
	binRefCount := 0
	for _, f := range rep.Errors {
		if f.Rule == "V-BINARY-REF" {
			binRefCount++
		}
	}
	if binRefCount != 1 {
		t.Fatalf("expected exactly 1 V-BINARY-REF error, got %d: %+v", binRefCount, rep.Errors)
	}
	if !hasRule(rep.Warnings, "V-MERMAID-SYNTAX") {
		t.Fatalf("expected V-MERMAID-SYNTAX warning in %+v", rep.Warnings)
	}
	if ExitCode(&Report{Summary: Summary{Errors: len(rep.Errors)}}, false) != 1 {
		t.Fatalf("expected exit code 1 when errors present")
	}

	// Test SecretRedactor + audit CSV
	redacted, records := Redact(content, mdPath, cfg)
	if len(records) < 4 {
		t.Fatalf("expected >=4 redaction records, got %d: %+v", len(records), records)
	}
	if strings.Contains(redacted, "sk-1234567890abcdef123456") || strings.Contains(redacted, "SuperSecret99") {
		t.Fatalf("secrets were not redacted:\n%s", redacted)
	}
	if !strings.Contains(redacted, "example.com") {
		t.Fatalf("allowlisted URL should remain intact")
	}
	auditCSV := filepath.Join(dir, "audit.csv")
	if err := WriteAuditCSV(auditCSV, records); err != nil {
		t.Fatalf("WriteAuditCSV failed: %v", err)
	}
	rawCSV, _ := os.ReadFile(auditCSV)
	if len(rawCSV) < 3 || rawCSV[0] != 0xEF || rawCSV[1] != 0xBB || rawCSV[2] != 0xBF {
		t.Fatalf("expected UTF-8 BOM in audit CSV")
	}
}

func TestVerifyDirSharedAssetsAndOrphan(t *testing.T) {
	dir := t.TempDir()
	assetsDir := filepath.Join(dir, "assets")
	_ = os.MkdirAll(assetsDir, 0755)
	_ = os.WriteFile(filepath.Join(assetsDir, "shared1.png"), []byte("png"), 0644)
	_ = os.WriteFile(filepath.Join(assetsDir, "shared2.png"), []byte("png"), 0644)
	_ = os.WriteFile(filepath.Join(assetsDir, "orphan.png"), []byte("png"), 0644)

	_ = os.WriteFile(filepath.Join(dir, "a.md"), []byte("# A\n\n![1](assets/shared1.png)\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "b.md"), []byte("# B\n\n![2](assets/shared2.png)\n"), 0644)

	rep, err := VerifyDir(dir, DefaultRuleConfig())
	if err != nil {
		t.Fatalf("VerifyDir failed: %v", err)
	}
	if rep.Summary.Errors != 0 {
		t.Fatalf("expected 0 errors, got %+v", rep)
	}
	if rep.Summary.Warnings != 1 || !strings.Contains(rep.Files[len(rep.Files)-1].Warnings[0].Message, "orphan.png") {
		t.Fatalf("expected exactly 1 orphan warning naming orphan.png, got %+v", rep.Files)
	}
	if ExitCode(rep, true) != 3 {
		t.Fatalf("expected exit code 3 in strict mode with warn only")
	}
	if ExitCode(rep, false) != 0 {
		t.Fatalf("expected exit code 0 in non-strict mode with warn only")
	}
}
