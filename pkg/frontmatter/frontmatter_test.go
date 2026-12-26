package frontmatter

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestInjectHandlesSpecialCharsAndWindowsPaths(t *testing.T) {
	md := "# MC子系统: 架构\"总览\"\n\n正文内容。\n"
	vars := Vars{
		SourcePath:    `SS16-MC\01-设计\XY MC_V2.0.docx`,
		SourceVersion: "V2.0",
		TargetRepo:    "arch-subsys-mc",
		DocType:       "ssds",
		Layer:         "subsystem",
		ConvertedAt:   "2026-12-26",
		ConvertedBy:   "code-markdocx/test",
		SourceSHA256:  "abc123",
		Tags:          []string{"mc", "arch"},
	}

	out, status, err := Inject(md, DefaultTemplate(), vars, InjectOptions{})
	if err != nil {
		t.Fatalf("Inject failed: %v", err)
	}
	if status != "injected" {
		t.Fatalf("expected status=injected, got %q", status)
	}

	fields, rawYAML, body, hasFM := Parse(out)
	if !hasFM {
		t.Fatalf("expected frontmatter in output:\n%s", out)
	}
	// Verify valid YAML round-trip
	var check map[string]any
	if err := yaml.Unmarshal([]byte(rawYAML), &check); err != nil {
		t.Fatalf("generated YAML is invalid: %v\n%s", err, rawYAML)
	}
	if fields["source_path"] != "SS16-MC/01-设计/XY MC_V2.0.docx" {
		t.Fatalf("expected normalized slash path, got %v", fields["source_path"])
	}
	if fields["status"] != "imported" {
		t.Fatalf("expected status=imported, got %v", fields["status"])
	}
	if fields["title"] != `MC子系统: 架构"总览"` {
		t.Fatalf("expected H1 title extracted safely, got %v", fields["title"])
	}
	if !strings.Contains(body, "正文内容。") {
		t.Fatalf("body missing:\n%s", body)
	}

	// Default re-inject skips existing frontmatter
	_, status2, err := Inject(out, DefaultTemplate(), Vars{ConvertedAt: "2099-01-01"}, InjectOptions{})
	if err != nil || status2 != "skipped" {
		t.Fatalf("expected skipped on existing FM, got %q %v", status2, err)
	}

	// Overwrite preserves converted_at unless ForceDate=true
	varsUpdated := vars
	varsUpdated.ConvertedAt = "2027-01-01"
	outOver, status3, err := Inject(out, DefaultTemplate(), varsUpdated, InjectOptions{Overwrite: true})
	if err != nil || status3 != "updated" {
		t.Fatalf("expected updated, got %q %v", status3, err)
	}
	fieldsOver, _, _, _ := Parse(outOver)
	if fieldsOver["converted_at"] != "2026-12-26" {
		t.Fatalf("expected original converted_at preserved, got %v", fieldsOver["converted_at"])
	}

	outForced, _, _ := Inject(out, DefaultTemplate(), varsUpdated, InjectOptions{Overwrite: true, ForceDate: true})
	fieldsForced, _, _, _ := Parse(outForced)
	if fieldsForced["converted_at"] != "2027-01-01" {
		t.Fatalf("expected forced converted_at, got %v", fieldsForced["converted_at"])
	}
}
