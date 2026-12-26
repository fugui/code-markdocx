package frontmatter

import (
	"fmt"
	"os"
	"strings"

	"code-markdocx/pkg/pathutil"
	"gopkg.in/yaml.v3"
)

// Template holds an ordered list of YAML key/value entries (parsed via yaml.Node).
type Template struct {
	Fields []TemplateField
}

type TemplateField struct {
	Key   string
	Value *yaml.Node
}

// Vars supplies values substituted into {{var}} placeholders.
type Vars struct {
	Title         string
	SourcePath    string
	SourceVersion string
	TargetRepo    string
	DocType       string
	Layer         string
	ConvertedAt   string
	ConvertedBy   string
	SourceSHA256  string
	Tags          []string
}

type InjectOptions struct {
	Overwrite bool
	ForceDate bool
}

// DefaultTemplate returns the built-in ordered Frontmatter template.
func DefaultTemplate() *Template {
	raw := `title: "{{title}}"
status: imported
layer: "{{layer}}"
doc_type: "{{doc_type}}"
source_path: "{{source_path}}"
source_version: "{{source_version}}"
target_repo: "{{target_repo}}"
converted_at: "{{converted_at}}"
converted_by: "{{converted_by}}"
source_sha256: "{{source_sha256}}"
tags: "{{tags}}"
`
	tpl, _ := ParseTemplate([]byte(raw))
	return tpl
}

// LoadTemplate loads a YAML Frontmatter template file preserving field order.
func LoadTemplate(path string) (*Template, error) {
	if strings.TrimSpace(path) == "" {
		return DefaultTemplate(), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read frontmatter template %s: %w", path, err)
	}
	return ParseTemplate(data)
}

// ParseTemplate parses YAML bytes into an ordered Template.
func ParseTemplate(data []byte) (*Template, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse frontmatter template: %w", err)
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return nil, fmt.Errorf("frontmatter template is empty")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("frontmatter template root must be a YAML mapping")
	}
	tpl := &Template{Fields: make([]TemplateField, 0, len(root.Content)/2)}
	for i := 0; i+1 < len(root.Content); i += 2 {
		tpl.Fields = append(tpl.Fields, TemplateField{
			Key:   root.Content[i].Value,
			Value: root.Content[i+1],
		})
	}
	return tpl, nil
}

// Parse extracts an existing YAML frontmatter block if present at the start of markdown.
func Parse(markdown string) (fields map[string]any, rawYAML string, body string, hasFM bool) {
	src := strings.ReplaceAll(markdown, "\r\n", "\n")
	if !strings.HasPrefix(src, "---\n") {
		return nil, "", markdown, false
	}
	rest := src[4:]
	idx := strings.Index(rest, "\n---\n")
	endLen := 5
	if idx < 0 {
		if strings.HasSuffix(rest, "\n---") {
			idx = len(rest) - 4
			endLen = 4
		} else {
			return nil, "", markdown, false
		}
	}
	rawYAML = rest[:idx]
	body = rest[idx+endLen:]
	fields = make(map[string]any)
	_ = yaml.Unmarshal([]byte(rawYAML), &fields)
	return fields, rawYAML, body, true
}

// ExtractFirstH1 returns the first ATX `# ` heading outside frontmatter and fenced code blocks.
func ExtractFirstH1(markdown string) string {
	_, _, body, _ := Parse(markdown)
	lines := strings.Split(body, "\n")
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
				ch := trimmed[0]
				n := 0
				for n < len(trimmed) && trimmed[n] == ch {
					n++
				}
				if n >= 3 {
					inFence = true
					fenceChar = ch
					fenceLen = n
					continue
				}
			}
			if strings.HasPrefix(trimmed, "# ") {
				return strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
			}
		} else if len(trimmed) >= fenceLen && strings.Trim(trimmed, string(fenceChar)) == "" {
			inFence = false
		}
	}
	return ""
}

// Inject inserts or updates a deterministic YAML Frontmatter block using yaml.Node serialization.
// Status returns "injected", "updated", or "skipped".
func Inject(markdown string, tpl *Template, vars Vars, opts InjectOptions) (result string, status string, err error) {
	if tpl == nil {
		tpl = DefaultTemplate()
	}
	existing, _, body, hasFM := Parse(markdown)
	if hasFM && !opts.Overwrite {
		return markdown, "skipped", nil
	}
	if !hasFM {
		body = strings.ReplaceAll(markdown, "\r\n", "\n")
	}

	// Preserve original converted_at when overwriting unless ForceDate is requested.
	if hasFM && opts.Overwrite && !opts.ForceDate {
		if prevDate, ok := existing["converted_at"]; ok {
			if ds := fmt.Sprintf("%v", prevDate); strings.TrimSpace(ds) != "" {
				vars.ConvertedAt = ds
			}
		}
	}

	// Normalize Windows backslashes so YAML never suffers escape corruption.
	vars.SourcePath = pathutil.NormalizeSlash(vars.SourcePath)
	if strings.TrimSpace(vars.Title) == "" {
		vars.Title = ExtractFirstH1(body)
	}

	mapping := &yaml.Node{Kind: yaml.MappingNode}
	writtenKeys := make(map[string]bool, len(tpl.Fields))
	for _, f := range tpl.Fields {
		valNode := renderValueNode(f.Value, vars)
		mapping.Content = append(mapping.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: f.Key},
			valNode,
		)
		writtenKeys[f.Key] = true
	}

	// Preserve any custom keys already present on overwrite.
	if hasFM && opts.Overwrite && len(existing) > 0 {
		// Append sorted keys not in template for determinism.
		var extraKeys []string
		for k := range existing {
			if !writtenKeys[k] {
				extraKeys = append(extraKeys, k)
			}
		}
		sortStrings(extraKeys)
		for _, k := range extraKeys {
			var vn yaml.Node
			if err := vn.Encode(existing[k]); err == nil {
				mapping.Content = append(mapping.Content,
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k},
					&vn,
				)
			}
		}
	}

	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(mapping); err != nil {
		return "", "", fmt.Errorf("encode frontmatter yaml: %w", err)
	}
	_ = enc.Close()

	body = strings.TrimLeft(body, "\n")
	out := "---\n" + strings.TrimRight(buf.String(), "\n") + "\n---\n\n" + body
	if hasFM {
		return out, "updated", nil
	}
	return out, "injected", nil
}

func renderValueNode(src *yaml.Node, vars Vars) *yaml.Node {
	if src == nil {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""}
	}
	if src.Kind == yaml.ScalarNode && src.Tag == "!!str" && strings.TrimSpace(src.Value) == "{{tags}}" {
		seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, t := range vars.Tags {
			if s := strings.TrimSpace(t); s != "" {
				seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s})
			}
		}
		return seq
	}
	if src.Kind == yaml.ScalarNode && src.Tag == "!!str" {
		val := replaceVars(src.Value, vars)
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val}
	}
	cp := *src
	if src.Kind == yaml.SequenceNode || src.Kind == yaml.MappingNode {
		cp.Content = make([]*yaml.Node, len(src.Content))
		for i, child := range src.Content {
			cp.Content[i] = renderValueNode(child, vars)
		}
	}
	return &cp
}

func replaceVars(s string, vars Vars) string {
	r := strings.NewReplacer(
		"{{title}}", vars.Title,
		"{{source_path}}", vars.SourcePath,
		"{{source_version}}", vars.SourceVersion,
		"{{target_repo}}", vars.TargetRepo,
		"{{doc_type}}", vars.DocType,
		"{{layer}}", vars.Layer,
		"{{converted_at}}", vars.ConvertedAt,
		"{{converted_by}}", vars.ConvertedBy,
		"{{source_sha256}}", vars.SourceSHA256,
		"{{tags}}", strings.Join(vars.Tags, ","),
	)
	return r.Replace(s)
}

func sortStrings(ss []string) {
	for i := 0; i < len(ss); i++ {
		for j := i + 1; j < len(ss); j++ {
			if ss[j] < ss[i] {
				ss[i], ss[j] = ss[j], ss[i]
			}
		}
	}
}
