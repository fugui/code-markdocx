package nameutil

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Rule defines a configurable regex pattern for stripping version/draft markers from filenames.
type Rule struct {
	Name    string `yaml:"name" json:"name"`
	Pattern string `yaml:"pattern" json:"pattern"`
	Enabled *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

func (r Rule) isEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

type compiledRule struct {
	name string
	re   *regexp.Regexp
}

// Result contains the normalized filename and extracted version tokens.
type Result struct {
	Clean     string   `json:"clean"`
	BaseClean string   `json:"base_clean"`
	Ext       string   `json:"ext"`
	Versions  []string `json:"versions"`
}

// DefaultRules returns the built-in version normalization rules.
// Patterns intentionally avoid stripping formal product/architecture IDs like 4+1, FD1601, SS16, or SFDS2.
func DefaultRules() []Rule {
	return []Rule{
		{Name: "vr_release", Pattern: `V\d+R\d+C\d+(?:B\d+|SPC\d+)?`},
		{Name: "semver", Pattern: `[_\-\s]?[Vv]\d+(?:\.\d+){1,3}`},
		{Name: "date8", Pattern: `[_\-\s]?(?:19|20)\d{6}(?:\d{4,6})?`},
		{Name: "status_suffix", Pattern: `(?i)[_\-\s]+(?:NEW|FINAL|DRAFT|副本|最新)(?:$|[_\-\s])`},
		{Name: "edition_tag", Pattern: `[（(](?:修订版|试行版|草稿|终稿)[）)]`},
	}
}

func compileRules(rules []Rule) []compiledRule {
	if len(rules) == 0 {
		rules = DefaultRules()
	}
	out := make([]compiledRule, 0, len(rules))
	for _, r := range rules {
		if !r.isEnabled() || strings.TrimSpace(r.Pattern) == "" {
			continue
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			continue
		}
		out = append(out, compiledRule{name: r.Name, re: re})
	}
	return out
}

var multiSepRe = regexp.MustCompile(`[_\-]{2,}`)
var multiSpaceRe = regexp.MustCompile(`\s{2,}`)
var sepBeforeParenRe = regexp.MustCompile(`\s+([）)])`)
var sepAfterParenRe = regexp.MustCompile(`([（(])\s+`)

// NormalizeFilename strips version/date/draft markers from a filename (preserving its extension)
// and returns the cleaned name plus extracted unique version tokens in order.
func NormalizeFilename(filename string, rules []Rule) Result {
	norm := strings.ReplaceAll(filename, "\\", "/")
	baseName := filepath.Base(norm)
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)

	compiled := compileRules(rules)
	seen := make(map[string]struct{})
	var versions []string
	cleaned := stem

	for _, cr := range compiled {
		cleaned = cr.re.ReplaceAllStringFunc(cleaned, func(match string) string {
			tok := strings.Trim(match, "_- \t")
			if tok != "" {
				if _, ok := seen[tok]; !ok {
					seen[tok] = struct{}{}
					versions = append(versions, tok)
				}
			}
			// Preserve trailing separator when status_suffix consumes a delimiter.
			if strings.HasSuffix(match, "_") || strings.HasSuffix(match, "-") || strings.HasSuffix(match, " ") {
				if strings.HasPrefix(match, "_") || strings.HasPrefix(match, "-") || strings.HasPrefix(match, " ") {
					return match[len(match)-1:]
				}
			}
			return ""
		})
	}

	cleaned = multiSepRe.ReplaceAllString(cleaned, "_")
	cleaned = multiSpaceRe.ReplaceAllString(cleaned, " ")
	cleaned = sepBeforeParenRe.ReplaceAllString(cleaned, "$1")
	cleaned = sepAfterParenRe.ReplaceAllString(cleaned, "$1")
	cleaned = strings.Trim(cleaned, "_- \t.")
	if cleaned == "" {
		cleaned = strings.Trim(stem, " \t")
	}

	return Result{
		Clean:     cleaned + ext,
		BaseClean: cleaned,
		Ext:       ext,
		Versions:  versions,
	}
}

// DetectVersionResiduals reports any version markers remaining in the base filename of path.
func DetectVersionResiduals(p string, rules []Rule) []string {
	norm := strings.ReplaceAll(p, "\\", "/")
	baseName := filepath.Base(norm)
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)

	compiled := compileRules(rules)
	seen := make(map[string]struct{})
	var found []string
	for _, cr := range compiled {
		for _, m := range cr.re.FindAllString(stem, -1) {
			tok := strings.Trim(m, "_- \t")
			if tok == "" {
				continue
			}
			if _, ok := seen[tok]; !ok {
				seen[tok] = struct{}{}
				found = append(found, tok)
			}
		}
	}
	return found
}
