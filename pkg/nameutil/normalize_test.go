package nameutil

import (
	"reflect"
	"testing"
)

func TestNormalizeFilename(t *testing.T) {
	r1 := NormalizeFilename(`SS16-MC\XY MC V100R001C00 子系统架构设计说明书(SSDS)_V2.0.docx`, nil)
	if r1.BaseClean != "XY MC 子系统架构设计说明书(SSDS)" {
		t.Fatalf("unexpected clean base: %q", r1.BaseClean)
	}
	if !reflect.DeepEqual(r1.Versions, []string{"V100R001C00", "V2.0"}) {
		t.Fatalf("unexpected versions: %v", r1.Versions)
	}

	// Trailing space before ext + date + edition tag
	r2 := NormalizeFilename("系统设计_20261226（修订版） .docx", nil)
	if r2.Clean != "系统设计.docx" {
		t.Fatalf("expected 系统设计.docx, got %q", r2.Clean)
	}

	// Formal IDs must be preserved
	r3 := NormalizeFilename("FD1601_SFDS2_4+1架构视图.xlsx", nil)
	if r3.Clean != "FD1601_SFDS2_4+1架构视图.xlsx" || len(r3.Versions) != 0 {
		t.Fatalf("formal IDs should not be stripped: %+v", r3)
	}

	// Residual check
	res := DetectVersionResiduals("docs/ssds_V100R001C20B060.md", nil)
	if len(res) != 1 || res[0] != "V100R001C20B060" {
		t.Fatalf("expected residual V100R001C20B060, got %v", res)
	}
	if len(DetectVersionResiduals("docs/ssds.md", nil)) != 0 {
		t.Fatalf("expected no residual on clean filename")
	}
}
