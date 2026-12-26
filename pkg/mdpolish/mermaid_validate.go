package mdpolish

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

var validMermaidTypes = map[string]bool{
	"graph":              true,
	"flowchart":          true,
	"flowchart-elk":      true,
	"sequencediagram":    true,
	"classdiagram":       true,
	"statediagram":       true,
	"statediagram-v2":    true,
	"erdiagram":          true,
	"gantt":              true,
	"pie":                true,
	"mindmap":            true,
	"timeline":           true,
	"gitgraph":           true,
	"journey":            true,
	"quadrantchart":      true,
	"requirementdiagram": true,
	"c4context":          true,
	"c4container":        true,
	"c4component":        true,
	"c4dynamic":          true,
	"c4deployment":       true,
	"sankey-beta":        true,
	"xychart-beta":       true,
	"block-beta":         true,
	"architecture-beta":  true,
	"zenuml":             true,
}

type MermaidIssue struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
	Code   string `json:"code"`
}

// ValidateMermaid performs a lightweight structural check on Mermaid source code.
func ValidateMermaid(code string) (bool, string) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return false, "Mermaid 内容为空"
	}
	lines := strings.Split(trimmed, "\n")
	header := ""
	headerIdx := -1
	for i, raw := range lines {
		l := strings.TrimSpace(raw)
		if l == "" || strings.HasPrefix(l, "%%") {
			continue
		}
		header = l
		headerIdx = i
		break
	}
	if header == "" {
		return false, "未找到 Mermaid 图型声明"
	}
	fields := strings.Fields(header)
	first := strings.ToLower(fields[0])
	if !validMermaidTypes[first] {
		return false, fmt.Sprintf("未知 Mermaid 图型关键字: %q", fields[0])
	}

	// Track bracket/quote balance outside comments and strings.
	var stack []rune
	blockDepth := 0
	isERDiagram := first == "erdiagram"
	isBlockDiagram := first == "graph" || first == "flowchart" || first == "flowchart-elk" ||
		first == "sequencediagram" || first == "statediagram" || first == "statediagram-v2"

	for i := headerIdx; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "%%") {
			continue
		}
		// In erDiagram, relationship lines contain crow's-foot cardinality like ||--o{ or }o..||
		// which are not balanced brace blocks.
		if isERDiagram && (strings.Contains(line, "--") || strings.Contains(line, "..")) {
			continue
		}
		// Count subgraph / sequence block opens and ends.
		if isBlockDiagram {
			lw := strings.ToLower(fieldsFirst(line))
			switch lw {
			case "subgraph", "loop", "alt", "opt", "par", "critical", "break", "rect":
				blockDepth++
			case "end":
				blockDepth--
				if blockDepth < 0 {
					return false, fmt.Sprintf("第 %d 行存在多余的 end", i+1)
				}
			}
		}

		// Check double quotes and brackets on each line.
		inQuote := false
		for j := 0; j < len(line); j++ {
			ch := rune(line[j])
			if ch == '\\' && inQuote && j+1 < len(line) {
				j++
				continue
			}
			if ch == '"' {
				inQuote = !inQuote
				continue
			}
			if inQuote {
				continue
			}
			switch ch {
			case '(', '[', '{':
				stack = append(stack, ch)
			case ')', ']', '}':
				// Skip Mermaid arrow heads like "-->", "->>" or "}" inside state arrows? No, ">" is not in this switch.
				if len(stack) == 0 {
					// Sequence diagram notes or flowchart edge shapes sometimes omit matching opener across lines; flag clearly.
					return false, fmt.Sprintf("第 %d 行括号未匹配: 多余的 %q", i+1, ch)
				}
				top := stack[len(stack)-1]
				if !bracketsCompatible(top, ch) {
					return false, fmt.Sprintf("第 %d 行括号类型不匹配: %q 与 %q", i+1, top, ch)
				}
				stack = stack[:len(stack)-1]
			}
		}
		if inQuote {
			return false, fmt.Sprintf("第 %d 行双引号未闭合", i+1)
		}
	}

	if len(stack) > 0 {
		return false, fmt.Sprintf("存在未闭合的括号: %q", stack[len(stack)-1])
	}
	if blockDepth > 0 {
		return false, fmt.Sprintf("存在 %d 个未闭合的 subgraph/loop/alt 块（缺少 end）", blockDepth)
	}
	return true, ""
}

func bracketsCompatible(open, close rune) bool {
	// Mermaid supports asymmetric/stadium node shapes like ([text]) or [(text)] or {{text}},
	// which naturally nest strictly inside valid pairs.
	return (open == '(' && close == ')') || (open == '[' && close == ']') || (open == '{' && close == '}')
}

func fieldsFirst(line string) string {
	f := strings.Fields(line)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// ValidateMarkdownMermaidBlocks scans all fenced mermaid blocks in Markdown and returns any issues.
func ValidateMarkdownMermaidBlocks(markdown string) []MermaidIssue {
	var issues []MermaidIssue
	lines := strings.Split(markdown, "\n")
	var activeFence fenceMarker
	inMermaid := false
	startLine := 0
	var buf []string

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !activeFence.active {
			if fm, info, ok := parseFenceOpen(trimmed); ok {
				activeFence = fm
				if strings.EqualFold(info, "mermaid") {
					inMermaid = true
					startLine = i + 1
					buf = nil
				}
			}
			continue
		}
		if isFenceClose(trimmed, activeFence) {
			if inMermaid {
				code := strings.Join(buf, "\n")
				if ok, reason := ValidateMermaid(code); !ok {
					issues = append(issues, MermaidIssue{
						Line:   startLine,
						Reason: reason,
						Code:   code,
					})
				}
				inMermaid = false
				buf = nil
			}
			activeFence = fenceMarker{}
			continue
		}
		if inMermaid {
			buf = append(buf, line)
		}
	}
	if inMermaid {
		issues = append(issues, MermaidIssue{
			Line:   startLine,
			Reason: "Mermaid 代码块围栏未闭合",
			Code:   strings.Join(buf, "\n"),
		})
	}
	return issues
}

// ValidateMermaidWithCLI optionally validates Mermaid syntax using an external mmdc command.
// If the binary is unavailable, it returns (true, "", false) so callers can skip gracefully.
func ValidateMermaidWithCLI(ctx context.Context, cliCmd, code string) (valid bool, errMsg string, ran bool) {
	if strings.TrimSpace(cliCmd) == "" {
		return true, "", false
	}
	bin, err := exec.LookPath(cliCmd)
	if err != nil {
		return true, "", false
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, "-i", "-", "-o", "/dev/null")
	cmd.Stdin = strings.NewReader(code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, strings.TrimSpace(string(out)), true
	}
	return true, "", true
}
