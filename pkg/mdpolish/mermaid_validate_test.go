package mdpolish

import (
	"strings"
	"testing"
)

func TestValidateMermaid(t *testing.T) {
	validCases := []string{
		"flowchart TD\n  A[Start] --> B([Process])\n  B --> C{OK?}\n  C -->|yes| D[(DB)]",
		"%%{init: {'theme': 'neutral'}}%%\nsequenceDiagram\n  Client->>Auth: Login\n  alt ok\n    Auth-->>Client: 200\n  end",
		"classDiagram\n  class User {\n    +string name\n  }",
		"erDiagram\n  USER ||--o{ ORDER : places",
		"stateDiagram-v2\n  [*] --> Active",
	}
	for _, c := range validCases {
		if ok, reason := ValidateMermaid(c); !ok {
			t.Fatalf("expected valid mermaid, got %q for:\n%s", reason, c)
		}
	}

	invalidCases := []struct {
		code string
		want string
	}{
		{"", "空"},
		{"notADiagram\n  A --> B", "关键字"},
		{"flowchart TD\n  A[Open --> B", "未闭合"},
		{"flowchart TD\n  A[\"unclosed] --> B", "双引号"},
		{"flowchart TD\n  subgraph G\n  A --> B", "end"},
	}
	for _, tc := range invalidCases {
		if ok, reason := ValidateMermaid(tc.code); ok || !strings.Contains(reason, tc.want) {
			t.Fatalf("expected invalid (%s) for %q, got ok=%v reason=%q", tc.want, tc.code, ok, reason)
		}
	}
}

func TestValidateMarkdownMermaidBlocks(t *testing.T) {
	md := "# Title\n\n```mermaid\nflowchart TD\n  A --> B\n```\n\n```mermaid\nunknownDiag\n  X --> Y\n```\n"
	issues := ValidateMarkdownMermaidBlocks(md)
	if len(issues) != 1 || issues[0].Line != 8 {
		t.Fatalf("expected 1 issue at line 8, got %+v", issues)
	}

	unclosed := "```mermaid\nflowchart TD\n  A --> B\n"
	issues2 := ValidateMarkdownMermaidBlocks(unclosed)
	if len(issues2) != 1 || !strings.Contains(issues2[0].Reason, "未闭合") {
		t.Fatalf("expected unclosed fence issue, got %+v", issues2)
	}
}
