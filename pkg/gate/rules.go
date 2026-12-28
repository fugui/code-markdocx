package gate

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/nameutil"
	"gopkg.in/yaml.v3"
)

const (
	SeverityError = "error"
	SeverityWarn  = "warn"
)

// RuleDef configures a regex security or quality rule.
type RuleDef struct {
	ID          string `yaml:"id" json:"id"`
	Severity    string `yaml:"severity" json:"severity"` // error | warn
	Pattern     string `yaml:"pattern" json:"pattern"`
	Description string `yaml:"description" json:"description"`
	Critical    bool   `yaml:"critical" json:"critical"`
	Redact      bool   `yaml:"redact" json:"redact"`
}

// RuleConfig holds gate verification and redaction rules loaded from rules.yaml (or defaults).
type RuleConfig struct {
	Allowlist              []string                        `yaml:"allowlist"`
	BinaryExtensions       []string                        `yaml:"binary_extensions"`
	RequiredFrontmatter    []string                        `yaml:"required_frontmatter"`
	AllowedStatuses        []string                        `yaml:"allowed_statuses"`
	FailOnRedactedCritical bool                            `yaml:"fail_on_redacted_critical"`
	RequireFrontmatter     *bool                           `yaml:"require_frontmatter"`
	CheckEmptySections     *bool                           `yaml:"check_empty_sections"`
	MaxBytes               int64                           `yaml:"max_bytes"`
	MaxBytesExplicit       bool                            `yaml:"-"`
	MaxHTMLTableLineBytes  int                             `yaml:"max_html_table_line_bytes"`
	LowConfidenceRatioWarn float64                         `yaml:"low_confidence_ratio_warn"`
	VersionRules           []nameutil.Rule                 `yaml:"version_rules,omitempty"`
	Rules                  []RuleDef                       `yaml:"rules"`
	MermaidValidator       mdpolish.MermaidSyntaxValidator `yaml:"-"`

	compiledRules     []compiledRule
	compiledAllowlist []*regexp.Regexp
	binaryExtSet      map[string]bool
	allowedStatusSet  map[string]bool
}

func boolPtr(v bool) *bool { return &v }

// IsRequireFrontmatter reports whether missing YAML frontmatter triggers V-FM-MISSING (default true).
func (c *RuleConfig) IsRequireFrontmatter() bool {
	if c == nil || c.RequireFrontmatter == nil {
		return true
	}
	return *c.RequireFrontmatter
}

// IsCheckEmptySections reports whether empty heading section warnings are enabled (default false).
func (c *RuleConfig) IsCheckEmptySections() bool {
	if c == nil || c.CheckEmptySections == nil {
		return false
	}
	return *c.CheckEmptySections
}

type compiledRule struct {
	def RuleDef
	re  *regexp.Regexp
}

// DefaultRuleConfig returns the built-in baseline ruleset aligned with preflight.go.
func DefaultRuleConfig() *RuleConfig {
	cfg := &RuleConfig{
		Allowlist: []string{},
		BinaryExtensions: []string{
			".docx", ".doc", ".xlsx", ".xls", ".pptx", ".ppt", ".zip", ".7z", ".rar", ".tar", ".gz", ".emmx", ".chm",
		},
		RequiredFrontmatter:    []string{"title", "status"},
		AllowedStatuses:        []string{"draft", "imported", "active"},
		RequireFrontmatter:     boolPtr(true),
		CheckEmptySections:     boolPtr(false),
		FailOnRedactedCritical: false,
		MaxBytes:               524288,
		MaxHTMLTableLineBytes:  4096,
		LowConfidenceRatioWarn: 0.3,
		Rules:                  builtInSecretRules(),
	}
	_ = cfg.compile()
	return cfg
}

func builtInSecretRules() []RuleDef {
	return []RuleDef{
		{
			ID:          "pem_private_key",
			Severity:    SeverityError,
			Pattern:     `-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`,
			Description: "检测到私钥 PEM 头",
			Critical:    true,
			Redact:      true,
		},
		{
			ID:          "token_prefix",
			Severity:    SeverityError,
			Pattern:     `\b(sk-[A-Za-z0-9_-]{16,}|ghp_[A-Za-z0-9]{20,}|glpat-[A-Za-z0-9_-]{16,}|AKIA[0-9A-Z]{16})\b`,
			Description: "检测到疑似 API Token / AccessKey",
			Critical:    true,
			Redact:      true,
		},
		{
			ID:          "url_credential",
			Severity:    SeverityError,
			Pattern:     `[a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@]+:[^\s/@]+@[^\s]+`,
			Description: "检测到包含明文账号密码的 URL",
			Critical:    true,
			Redact:      true,
		},
		{
			ID:          "key_assignment",
			Severity:    SeverityError,
			Pattern:     `(?i)\b(password|passwd|secret|api_key|access_token)\s*[:=]\s*["']?[^\s"']{6,}`,
			Description: "检测到疑似明文密钥或密码赋值",
			Critical:    false,
			Redact:      true,
		},
		{
			ID:          "inline_base64",
			Severity:    SeverityError,
			Pattern:     `data:image/[a-zA-Z0-9+.-]+;base64,[A-Za-z0-9+/=]{100,}`,
			Description: "检测到内嵌 Base64 图片",
			Critical:    false,
			Redact:      false,
		},
	}
}

// LoadRuleConfig loads a rules.yaml file and merges it on top of the built-in secret rules.
// If path is empty, DefaultRuleConfig is returned.
func LoadRuleConfig(path string) (*RuleConfig, error) {
	cfg := DefaultRuleConfig()
	if strings.TrimSpace(path) == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read rules file %s: %w", path, err)
	}
	var user RuleConfig
	if err := yaml.Unmarshal(data, &user); err != nil {
		return nil, fmt.Errorf("parse rules file %s: %w", path, err)
	}
	if len(user.Allowlist) > 0 {
		cfg.Allowlist = append(cfg.Allowlist, user.Allowlist...)
	}
	if len(user.BinaryExtensions) > 0 {
		cfg.BinaryExtensions = user.BinaryExtensions
	}
	if len(user.RequiredFrontmatter) > 0 {
		cfg.RequiredFrontmatter = user.RequiredFrontmatter
	}
	if len(user.AllowedStatuses) > 0 {
		cfg.AllowedStatuses = user.AllowedStatuses
	}
	if user.RequireFrontmatter != nil {
		cfg.RequireFrontmatter = boolPtr(*user.RequireFrontmatter)
	}
	if user.CheckEmptySections != nil {
		cfg.CheckEmptySections = boolPtr(*user.CheckEmptySections)
	}
	if user.FailOnRedactedCritical {
		cfg.FailOnRedactedCritical = true
	}
	if user.MaxBytes > 0 {
		cfg.MaxBytes = user.MaxBytes
		cfg.MaxBytesExplicit = true
	}
	if user.MaxHTMLTableLineBytes > 0 {
		cfg.MaxHTMLTableLineBytes = user.MaxHTMLTableLineBytes
	}
	if user.LowConfidenceRatioWarn > 0 {
		cfg.LowConfidenceRatioWarn = user.LowConfidenceRatioWarn
	}
	if len(user.VersionRules) > 0 {
		cfg.VersionRules = user.VersionRules
	}
	// Merge custom rules, overriding built-ins when IDs match.
	byID := make(map[string]int, len(cfg.Rules))
	for i, r := range cfg.Rules {
		byID[r.ID] = i
	}
	for _, r := range user.Rules {
		if idx, exists := byID[r.ID]; exists {
			cfg.Rules[idx] = r
		} else {
			byID[r.ID] = len(cfg.Rules)
			cfg.Rules = append(cfg.Rules, r)
		}
	}
	if err := cfg.compile(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *RuleConfig) compile() error {
	c.compiledRules = nil
	for _, r := range c.Rules {
		if strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Pattern) == "" {
			continue
		}
		if r.Severity == "" {
			r.Severity = SeverityError
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return fmt.Errorf("compile rule %q: %w", r.ID, err)
		}
		c.compiledRules = append(c.compiledRules, compiledRule{def: r, re: re})
	}
	c.compiledAllowlist = nil
	for _, p := range c.Allowlist {
		if strings.TrimSpace(p) == "" {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return fmt.Errorf("compile allowlist %q: %w", p, err)
		}
		c.compiledAllowlist = append(c.compiledAllowlist, re)
	}
	c.binaryExtSet = make(map[string]bool, len(c.BinaryExtensions))
	for _, ext := range c.BinaryExtensions {
		e := strings.ToLower(strings.TrimSpace(ext))
		if e != "" {
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			c.binaryExtSet[e] = true
		}
	}
	c.allowedStatusSet = make(map[string]bool, len(c.AllowedStatuses))
	for _, st := range c.AllowedStatuses {
		if s := strings.TrimSpace(st); s != "" {
			c.allowedStatusSet[s] = true
		}
	}
	return nil
}

func (c *RuleConfig) isAllowed(match string) bool {
	for _, re := range c.compiledAllowlist {
		if re.MatchString(match) {
			return true
		}
	}
	return false
}

func maskSnippet(s string) string {
	r := []rune(s)
	if len(r) <= 8 {
		return "****"
	}
	return string(r[:4]) + "****" + string(r[len(r)-4:])
}
