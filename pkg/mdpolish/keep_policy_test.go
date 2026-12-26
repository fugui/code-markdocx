package mdpolish

import (
	"reflect"
	"testing"

	"code-markdocx/pkg/vlm"
)

func TestApplyKeepPolicy(t *testing.T) {
	states := []*ImageState{
		{ImageID: "ok-mermaid", Status: StatusDone, HasImageFile: true, AssetFilename: "img-a.png", MermaidCode: "flowchart TD\nA-->B", Confidence: vlm.ConfidenceHigh},
		{ImageID: "failed", Status: StatusFailed, HasImageFile: true, AssetFilename: "img-b.png", Error: "timeout"},
		{ImageID: "low-empty", Status: StatusDone, HasImageFile: true, AssetFilename: "img-c.png", Confidence: vlm.ConfidenceLow},
		{ImageID: "ui-empty", Status: StatusSkipped, Skipped: true, Category: vlm.CategoryUIOrDecorative, HasImageFile: true, AssetFilename: "img-d.png"},
		{ImageID: "preskip-logo", Status: StatusSkipped, PreSkipped: true, Skipped: true, HasImageFile: false},
		{ImageID: "vec-fail", Status: StatusUnsupportedVector, UnsupportedVector: true, HasImageFile: false},
	}

	n := ApplyKeepPolicy(states, KeepPolicyAuto, false)
	if n != 3 {
		t.Fatalf("expected 3 kept originals in auto mode, got %d", n)
	}
	if states[0].KeepOriginal {
		t.Fatalf("mermaid image should not keep original")
	}
	if !states[1].KeepOriginal || !states[2].KeepOriginal || !states[3].KeepOriginal {
		t.Fatalf("expected failed, low-empty, ui-empty to keep original")
	}
	if states[4].KeepOriginal || states[5].KeepOriginal {
		t.Fatalf("pre-skipped logo and unsupported vector must never keep original")
	}

	// noVLM + auto behaves like all (excluding PreSkipped and unsupported vectors)
	noVLMStates := []*ImageState{
		{ImageID: "pending-1", Status: StatusPending, HasImageFile: true, AssetFilename: "img-1.png"},
		{ImageID: "preskip-1", Status: StatusSkipped, PreSkipped: true, Skipped: true, HasImageFile: false},
	}
	if got := ApplyKeepPolicy(noVLMStates, KeepPolicyAuto, true); got != 1 {
		t.Fatalf("expected 1 kept original in noVLM mode, got %d", got)
	}
	if !noVLMStates[0].KeepOriginal || noVLMStates[1].KeepOriginal {
		t.Fatalf("unexpected noVLM keep policy result: %+v", noVLMStates)
	}
}

func TestReferencedAssetsIgnoresFences(t *testing.T) {
	md := "# Doc\n" +
		"![a](assets/img-111.png)\n" +
		"```markdown\n![fake](assets/img-fake.png)\n```\n" +
		"![b](assets/img-222.jpg)\n" +
		"![dup](assets/img-111.png)\n"
	got := ReferencedAssets(md)
	want := []string{"img-111.png", "img-222.jpg"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ReferencedAssets = %v, want %v", got, want)
	}
}
