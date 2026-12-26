package gate

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"

	"code-markdocx/pkg/pathutil"
)

// AuditRecord records a single secret redaction event.
type AuditRecord struct {
	File          string `json:"file"`
	Line          int    `json:"line"`
	RuleID        string `json:"rule_id"`
	Severity      string `json:"severity"`
	MaskedSnippet string `json:"masked_snippet"`
}

// Redact replaces non-allowlisted matches of redact-enabled rules with [REDACTED:<rule-id>]
// and returns the redacted content plus audit records.
func Redact(markdown, filePath string, cfg *RuleConfig) (string, []AuditRecord) {
	if cfg == nil {
		cfg = DefaultRuleConfig()
	}
	if len(cfg.compiledRules) == 0 {
		_ = cfg.compile()
	}

	lines := strings.Split(markdown, "\n")
	var records []AuditRecord
	for i, line := range lines {
		lineNo := i + 1
		updated := line
		for _, cr := range cfg.compiledRules {
			if !cr.def.Redact {
				continue
			}
			updated = cr.re.ReplaceAllStringFunc(updated, func(match string) string {
				if cfg.isAllowed(match) {
					return match
				}
				// Avoid double-redacting an already masked marker.
				if strings.Contains(match, "[REDACTED:") {
					return match
				}
				records = append(records, AuditRecord{
					File:          filePath,
					Line:          lineNo,
					RuleID:        cr.def.ID,
					Severity:      cr.def.Severity,
					MaskedSnippet: maskSnippet(match),
				})
				return fmt.Sprintf("[REDACTED:%s]", cr.def.ID)
			})
		}
		lines[i] = updated
	}
	return strings.Join(lines, "\n"), records
}

// WriteAuditCSV writes redaction audit records to disk with a UTF-8 BOM for Excel compatibility.
func WriteAuditCSV(targetPath string, records []AuditRecord) error {
	var buf bytes.Buffer
	// UTF-8 BOM
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(&buf)
	if err := w.Write([]string{"file", "line", "rule_id", "severity", "masked_snippet"}); err != nil {
		return err
	}
	for _, r := range records {
		if err := w.Write([]string{r.File, strconv.Itoa(r.Line), r.RuleID, r.Severity, r.MaskedSnippet}); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return pathutil.WriteFileAtomic(targetPath, buf.Bytes(), 0644)
}
