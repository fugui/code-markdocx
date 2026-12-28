package mdpolish

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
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

var validFlowDirections = map[string]bool{
	"TB": true,
	"TD": true,
	"BT": true,
	"RL": true,
	"LR": true,
}

var (
	headerColonFixRe       = regexp.MustCompile(`(?i)^(flowchart|graph|flowchart-elk|sequenceDiagram|classDiagram|stateDiagram|stateDiagram-v2|erDiagram)\s*:\s*(.*)$`)
	stateUnderscoreFixRe   = regexp.MustCompile(`(?i)^stateDiagram_v2\b`)
	bareEndArrowTargetRe   = regexp.MustCompile(`(-+>+|\.+>+|=+>+|\|[^|]*\|)\s*end(\s*(?:[\[\(\{]|$))`)
	bareEndArrowSourceRe   = regexp.MustCompile(`^(\s*)end(\s*(?:[\[\(\{]|-+>+|\.+>+|=+>+))`)
	seqBadTripleArrowRe    = regexp.MustCompile(`(?:--->>|--->|---x)`)
	seqArrowRe             = regexp.MustCompile(`(?:->>|-->>|-x|--x|-\)|--\)|->|-->)`)
	subgraphKeywordRe      = regexp.MustCompile(`(?i)^(\s*subgraph\s+)(.+)$`)
	subgraphValidBracketRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*\s*\[`)
	quotedEdgeLabelRe      = regexp.MustCompile(`"[^"]*"`)
	plainBracketNodeRe     = regexp.MustCompile(`([A-Za-z0-9_])\[([^\[\]]*)\]`)
)

type MermaidIssue struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
	Code   string `json:"code"`
}

// SanitizeMermaid performs conservative, idempotent cleanups for common VLM Mermaid mistakes
// without altering valid diagrams.
func SanitizeMermaid(code string) string {
	s := strings.ReplaceAll(code, "\ufeff", "")
	s = strings.ReplaceAll(s, "\u200b", "")
	s = strings.ReplaceAll(s, "\u200c", "")
	s = strings.ReplaceAll(s, "\u200d", "")
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimSpace(s)
	s = stripMermaidOuterFence(s)
	if s == "" {
		return ""
	}

	lines := strings.Split(s, "\n")
	headerIdx := -1
	diagramType := ""
	for i, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "%%") {
			continue
		}
		fixed := normalizeMermaidHeader(trimmed)
		if fixed != trimmed {
			lead := leadingWhitespace(raw)
			lines[i] = lead + fixed
		}
		diagramType = strings.ToLower(fieldsFirst(fixed))
		headerIdx = i
		break
	}

	isFlow := diagramType == "graph" || diagramType == "flowchart" || diagramType == "flowchart-elk"
	if isFlow && headerIdx >= 0 {
		sgCounter := 0
		for i := headerIdx + 1; i < len(lines); i++ {
			raw := lines[i]
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || strings.HasPrefix(trimmed, "%%") {
				continue
			}
			// Fix unwrapped subgraph titles with special characters: `subgraph 核心层 (v1)` -> `subgraph sg_1["核心层 (v1)"]`
			if m := subgraphKeywordRe.FindStringSubmatch(raw); len(m) == 3 {
				prefix := m[1]
				title := strings.TrimSpace(m[2])
				if !strings.HasPrefix(title, "\"") && !subgraphValidBracketRe.MatchString(title) &&
					strings.ContainsAny(title, "():/") {
					sgCounter++
					safeTitle := strings.ReplaceAll(title, "\"", "'")
					lines[i] = fmt.Sprintf("%ssg_%d[\"%s\"]", prefix, sgCounter, safeTitle)
					continue
				}
			}
			// Fix bare `end` used as a flowchart node ID, while preserving standalone `end` block closers.
			if strings.EqualFold(trimmed, "end") {
				continue
			}
			lines[i] = rewriteBareEndNodeID(raw)
		}
	}

	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func stripMermaidOuterFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) < 2 {
		return trimmed
	}
	first := strings.TrimSpace(lines[0])
	if !strings.HasPrefix(first, "```") {
		return trimmed
	}
	lines = lines[1:]
	if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "```" {
		lines = lines[:len(lines)-1]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func normalizeMermaidHeader(trimmed string) string {
	if stateUnderscoreFixRe.MatchString(trimmed) {
		trimmed = stateUnderscoreFixRe.ReplaceAllString(trimmed, "stateDiagram-v2")
	}
	if m := headerColonFixRe.FindStringSubmatch(trimmed); len(m) == 3 {
		kw := m[1]
		rest := strings.TrimSpace(m[2])
		if rest == "" {
			return kw
		}
		return kw + " " + rest
	}
	return trimmed
}

func leadingWhitespace(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return s[:i]
}

func rewriteBareEndNodeID(line string) string {
	// Skip edits inside double-quoted segments by rewriting only outside quotes.
	var b strings.Builder
	inQuote := false
	segStart := 0
	flush := func(end int, quoted bool) {
		seg := line[segStart:end]
		if !quoted {
			seg = bareEndArrowTargetRe.ReplaceAllString(seg, "${1} end_node${2}")
			if segStart == 0 {
				seg = bareEndArrowSourceRe.ReplaceAllString(seg, "${1}end_node${2}")
			}
		}
		b.WriteString(seg)
	}
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if ch == '\\' && inQuote && i+1 < len(line) {
			i++
			continue
		}
		if ch == '"' {
			flush(i, inQuote)
			b.WriteByte('"')
			inQuote = !inQuote
			segStart = i + 1
		}
	}
	flush(len(line), inQuote)
	return b.String()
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

	isFlow := first == "graph" || first == "flowchart" || first == "flowchart-elk"
	isSequence := first == "sequencediagram"
	isERDiagram := first == "erdiagram"
	isBlockDiagram := isFlow || isSequence || first == "statediagram" || first == "statediagram-v2"

	if isFlow && len(fields) >= 2 {
		dir := strings.ToUpper(fields[1])
		if !validFlowDirections[dir] {
			return false, fmt.Sprintf("第 %d 行 flowchart/graph 方向参数非法: %q（仅支持 TB/TD/BT/RL/LR）", headerIdx+1, fields[1])
		}
	}

	// Track bracket/quote balance outside comments and strings.
	var stack []rune
	blockDepth := 0

	for i := headerIdx; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "%%") {
			continue
		}
		// Reject multiple diagram type headers concatenated in a single block.
		if i > headerIdx && isDuplicateDiagramHeader(line) {
			return false, fmt.Sprintf("第 %d 行存在重复或混拼的图型声明: %q", i+1, fieldsFirst(line))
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
				if strings.EqualFold(line, "end") {
					blockDepth--
					if blockDepth < 0 {
						return false, fmt.Sprintf("第 %d 行存在多余的 end", i+1)
					}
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
				if len(stack) == 0 {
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

		if i == headerIdx {
			continue
		}

		if isFlow {
			if ok, reason := validateFlowchartLine(i+1, line); !ok {
				return false, reason
			}
		} else if isSequence {
			if ok, reason := validateSequenceLine(i+1, line); !ok {
				return false, reason
			}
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

func isDuplicateDiagramHeader(line string) bool {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false
	}
	first := strings.ToLower(fields[0])
	switch first {
	case "sequencediagram", "classdiagram", "statediagram", "statediagram-v2", "erdiagram",
		"gantt", "gitgraph", "requirementdiagram", "c4context", "c4container",
		"c4component", "c4dynamic", "c4deployment", "sankey-beta", "xychart-beta",
		"block-beta", "architecture-beta":
		return len(fields) == 1
	case "flowchart", "flowchart-elk", "graph":
		if len(fields) == 2 && validFlowDirections[strings.ToUpper(fields[1])] {
			return true
		}
	}
	return false
}

func validateFlowchartLine(lineNo int, line string) (bool, string) {
	// Check unwrapped subgraph titles with special characters.
	if m := subgraphKeywordRe.FindStringSubmatch(line); len(m) == 3 {
		title := strings.TrimSpace(m[2])
		if !strings.HasPrefix(title, "\"") && !subgraphValidBracketRe.MatchString(title) &&
			strings.ContainsAny(title, "():") {
			return false, fmt.Sprintf("第 %d 行 subgraph 标题含特殊字符却未写成 subgraph id[\"标题\"]: %q", lineNo, title)
		}
		return true, ""
	}
	if strings.EqualFold(line, "end") {
		return true, ""
	}
	// Strip double-quoted segments before checking bare `end` IDs and unquoted bracket contents.
	unquoted := quotedEdgeLabelRe.ReplaceAllString(line, "\"\"")
	if bareEndArrowTargetRe.MatchString(unquoted) || bareEndArrowSourceRe.MatchString(unquoted) {
		return false, fmt.Sprintf("第 %d 行使用了保留字 end 作为节点 ID（请改用 end_node 等合法 ID）", lineNo)
	}
	// Flag unquoted square-bracket labels containing parentheses or arrows (e.g. A[Start (1)] or A[a --> b]).
	matches := plainBracketNodeRe.FindAllStringSubmatchIndex(line, -1)
	for _, idx := range matches {
		labelStart, labelEnd := idx[4], idx[5]
		if idx[2] > 0 && line[idx[2]-1] == '(' {
			// Inside stadium/round shape, skip.
			continue
		}
		label := strings.TrimSpace(line[labelStart:labelEnd])
		if label == "" || (strings.HasPrefix(label, "\"") && strings.HasSuffix(label, "\"")) {
			continue
		}
		// Skip valid Mermaid composite shapes: ([...]), [(...)], [/... /], [\...\].
		if strings.HasPrefix(label, "(") && strings.HasSuffix(label, ")") {
			continue
		}
		if strings.HasPrefix(label, "/") && (strings.HasSuffix(label, "/") || strings.HasSuffix(label, "\\")) {
			continue
		}
		if strings.HasPrefix(label, "\\") && (strings.HasSuffix(label, "\\") || strings.HasSuffix(label, "/")) {
			continue
		}
		if strings.ContainsAny(label, "()") || strings.Contains(label, "-->") {
			return false, fmt.Sprintf("第 %d 行节点标签含括号或箭头但未用双引号包裹: [%s]", lineNo, label)
		}
	}
	return true, ""
}

func validateSequenceLine(lineNo int, line string) (bool, string) {
	first := strings.ToLower(fieldsFirst(line))
	switch first {
	case "participant", "actor", "note", "loop", "alt", "else", "opt", "par", "and",
		"critical", "option", "break", "rect", "end", "activate", "deactivate",
		"title", "autonumber", "create", "destroy", "box":
		return true, ""
	}
	unquoted := quotedEdgeLabelRe.ReplaceAllString(line, "\"\"")
	if seqBadTripleArrowRe.MatchString(unquoted) {
		return false, fmt.Sprintf("第 %d 行 sequenceDiagram 存在非法箭头语法（如 ---> / --->>）", lineNo)
	}
	if seqArrowRe.MatchString(unquoted) && !strings.Contains(unquoted, ":") {
		return false, fmt.Sprintf("第 %d 行 sequenceDiagram 消息行缺少冒号分隔符 ':'", lineNo)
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
	return ValidateMarkdownMermaidBlocksWithValidator(context.Background(), markdown, nil)
}

// ValidateMarkdownMermaidBlocksWithValidator scans all fenced mermaid blocks in Markdown
// and validates each block with the provided validator (falling back to ValidateMermaid when nil).
func ValidateMarkdownMermaidBlocksWithValidator(ctx context.Context, markdown string, v MermaidSyntaxValidator) []MermaidIssue {
	var issues []MermaidIssue
	lines := strings.Split(markdown, "\n")
	var activeFence fenceMarker
	inMermaid := false
	startLine := 0
	var buf []string

	check := func(code string) (bool, string) {
		if v != nil {
			return v.Validate(ctx, code)
		}
		return ValidateMermaid(code)
	}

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
				if ok, reason := check(code); !ok {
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
