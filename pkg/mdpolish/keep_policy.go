package mdpolish

import (
	"regexp"
	"sort"
	"strings"

	"code-markdocx/pkg/vlm"
)

type KeepPolicy string

const (
	KeepPolicyAuto KeepPolicy = "auto"
	KeepPolicyAll  KeepPolicy = "all"
	KeepPolicyNone KeepPolicy = "none"
)

func ParseKeepPolicy(raw string) KeepPolicy {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(KeepPolicyAll):
		return KeepPolicyAll
	case string(KeepPolicyNone):
		return KeepPolicyNone
	default:
		return KeepPolicyAuto
	}
}

// ApplyKeepPolicy decides which prepared raster images should keep their original PNG/JPG
// file and render as `![alt](assets/<file>)`.
// Unsupported vectors (HasImageFile == false) and pre-filtered icons/logos (PreSkipped == true)
// are never marked KeepOriginal, preventing dead links or logo noise.
func ApplyKeepPolicy(states []*ImageState, policy KeepPolicy, noVLM bool) int {
	if policy == "" {
		policy = KeepPolicyAuto
	}
	if policy == KeepPolicyNone {
		return 0
	}
	effective := policy
	if noVLM && policy == KeepPolicyAuto {
		effective = KeepPolicyAll
	}

	kept := 0
	for _, st := range states {
		if st == nil || st.PreSkipped || st.UnsupportedVector || st.Status == StatusUnsupportedVector {
			continue
		}
		if !st.HasImageFile || st.AssetFilename == "" || st.KeepOriginal {
			continue
		}
		shouldKeep := false
		switch effective {
		case KeepPolicyAll:
			shouldKeep = true
		case KeepPolicyAuto:
			hasStructured := (strings.TrimSpace(st.MermaidCode) != "" && strings.TrimSpace(st.MermaidError) == "") ||
				(st.Category == vlm.CategoryTableShot && strings.TrimSpace(st.MarkdownTable) != "") ||
				(st.Category == vlm.CategoryCodeShot && strings.TrimSpace(st.CodeContent) != "")
			switch {
			case st.Status == StatusFailed:
				shouldKeep = true
			case strings.TrimSpace(st.MermaidError) != "" && !hasStructured:
				shouldKeep = true
			case st.Confidence == vlm.ConfidenceLow && !hasStructured:
				shouldKeep = true
			case st.Category == vlm.CategoryUIOrDecorative && strings.TrimSpace(st.Summary) == "":
				shouldKeep = true
			case st.Status == StatusDone && !hasStructured && strings.TrimSpace(st.Summary) == "":
				shouldKeep = true
			}
		}
		if shouldKeep {
			st.KeepOriginal = true
			st.Skipped = false
			st.SkipReason = ""
			st.Error = ""
			st.Status = StatusDone
			kept++
		}
	}
	return kept
}

var mdAssetRefRe = regexp.MustCompile(`!\[[^\]]*\]\((assets/[^)\s]+)\)|\]\((assets/[^)\s]+)\)|src=["'](assets/[^"']+)["']`)

// ReferencedAssets extracts unique, sorted asset filenames referenced as `assets/<name>`
// outside fenced code blocks.
func ReferencedAssets(markdown string) []string {
	seen := make(map[string]struct{})
	lines := strings.Split(markdown, "\n")
	var activeFence fenceMarker
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !activeFence.active {
			if fm, _, ok := parseFenceOpen(trimmed); ok {
				activeFence = fm
				continue
			}
		} else {
			if isFenceClose(trimmed, activeFence) {
				activeFence = fenceMarker{}
			}
			continue
		}
		matches := mdAssetRefRe.FindAllStringSubmatch(line, -1)
		for _, m := range matches {
			for i := 1; i < len(m); i++ {
				if m[i] != "" {
					name := strings.TrimPrefix(m[i], "assets/")
					seen[name] = struct{}{}
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
