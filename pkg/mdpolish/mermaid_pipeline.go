package mdpolish

import (
	"context"
	"strings"

	"code-markdocx/pkg/vlm"
)

// DefaultMermaidMaxRepairs is the default number of automatic VLM RepairImage attempts
// executed when a generated Mermaid diagram fails syntax validation.
const DefaultMermaidMaxRepairs = 2

// MermaidRepairOptions configures ValidateAndRepairMermaid.
type MermaidRepairOptions struct {
	VLMClient         *vlm.Client
	Validator         MermaidSyntaxValidator // nil uses built-in ValidateMermaid
	MaxRepairAttempts int                    // 0 disables auto-repair
}

// MermaidRepairOutcome describes the result of validating and optionally repairing a VLM result.
type MermaidRepairOutcome struct {
	Result         *vlm.VLMResult
	Valid          bool
	Error          string
	RepairAttempts int
	Sanitized      bool
	ValidatorUsed  string
}

func cloneVLMResult(r *vlm.VLMResult) *vlm.VLMResult {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

func isMermaidCheckable(r *vlm.VLMResult) bool {
	if r == nil || r.RecommendedSkip {
		return false
	}
	if strings.TrimSpace(r.MermaidCode) == "" {
		return false
	}
	if r.Category == vlm.CategoryTableShot || r.Category == vlm.CategoryCodeShot || r.Category == vlm.CategoryUIOrDecorative {
		return false
	}
	return true
}

func validateWith(ctx context.Context, v MermaidSyntaxValidator, code string) (bool, string, string) {
	if v != nil {
		ok, reason := v.Validate(ctx, code)
		return ok, reason, v.Backend()
	}
	ok, reason := ValidateMermaid(code)
	return ok, reason, MermaidBackendGo
}

// ValidateAndRepairMermaid runs deterministic cleanup (SanitizeMermaid), syntax validation
// (using opts.Validator or built-in ValidateMermaid), and up to opts.MaxRepairAttempts
// automatic VLM RepairImage calls. Only validated results are persisted into the VLM disk cache.
func ValidateAndRepairMermaid(
	ctx context.Context,
	in vlm.ConvertImageInput,
	initial *vlm.VLMResult,
	opts MermaidRepairOptions,
) MermaidRepairOutcome {
	backend := MermaidBackendGo
	if opts.Validator != nil {
		backend = opts.Validator.Backend()
	}
	if !isMermaidCheckable(initial) {
		return MermaidRepairOutcome{
			Result:        cloneVLMResult(initial),
			Valid:         true,
			ValidatorUsed: backend,
		}
	}

	cur := cloneVLMResult(initial)
	cleaned := SanitizeMermaid(cur.MermaidCode)
	sanitized := cleaned != cur.MermaidCode
	cur.MermaidCode = cleaned

	ok, lastErr, used := validateWith(ctx, opts.Validator, cur.MermaidCode)
	if ok {
		if sanitized && opts.VLMClient != nil {
			opts.VLMClient.PutCache(in, cur)
		}
		return MermaidRepairOutcome{
			Result:        cur,
			Valid:         true,
			Sanitized:     sanitized,
			ValidatorUsed: used,
		}
	}

	attempts := 0
	if opts.VLMClient != nil && opts.MaxRepairAttempts > 0 {
		for attempt := 0; attempt < opts.MaxRepairAttempts; attempt++ {
			if ctx.Err() != nil {
				break
			}
			attempts++
			repaired, rerr := opts.VLMClient.RepairImage(ctx, vlm.RepairImageInput{
				ConvertImageInput: in,
				PreviousResult:    cloneVLMResult(cur),
				MermaidError:      lastErr,
			})
			if rerr != nil || repaired == nil {
				break
			}
			cur = cloneVLMResult(repaired)
			if !isMermaidCheckable(cur) {
				opts.VLMClient.PutCache(in, cur)
				return MermaidRepairOutcome{
					Result:         cur,
					Valid:          true,
					RepairAttempts: attempts,
					Sanitized:      sanitized,
					ValidatorUsed:  used,
				}
			}
			cleaned = SanitizeMermaid(cur.MermaidCode)
			if cleaned != cur.MermaidCode {
				sanitized = true
			}
			cur.MermaidCode = cleaned

			ok2, err2, used2 := validateWith(ctx, opts.Validator, cur.MermaidCode)
			used = used2
			if ok2 {
				opts.VLMClient.PutCache(in, cur)
				return MermaidRepairOutcome{
					Result:         cur,
					Valid:          true,
					RepairAttempts: attempts,
					Sanitized:      sanitized,
					ValidatorUsed:  used,
				}
			}
			lastErr = err2
		}
	}

	return MermaidRepairOutcome{
		Result:         cur,
		Valid:          false,
		Error:          lastErr,
		RepairAttempts: attempts,
		Sanitized:      sanitized,
		ValidatorUsed:  used,
	}
}
