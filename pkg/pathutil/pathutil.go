package pathutil

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// NormalizeSlash converts Windows backslashes into forward slashes.
func NormalizeSlash(p string) string {
	return strings.ReplaceAll(p, "\\", "/")
}

// ToWindowsVerbatim converts an absolute Windows path into its \\?\ verbatim form
// when it exceeds 240 chars or contains a segment with trailing spaces or dots.
// It is exported as a pure helper so tests on non-Windows hosts can verify the rules.
func ToWindowsVerbatim(absPath string) string {
	if absPath == "" {
		return absPath
	}
	if strings.HasPrefix(absPath, `\\?\`) {
		return absPath
	}
	winPath := strings.ReplaceAll(absPath, "/", `\`)
	needsVerbatim := len(winPath) > 240
	if !needsVerbatim {
		for _, seg := range strings.Split(winPath, `\`) {
			if seg == "" || seg == "." || seg == ".." {
				continue
			}
			if strings.HasSuffix(seg, " ") || strings.HasSuffix(seg, ".") {
				needsVerbatim = true
				break
			}
		}
	}
	if !needsVerbatim {
		return winPath
	}
	if strings.HasPrefix(winPath, `\\`) {
		return `\\?\UNC\` + strings.TrimPrefix(winPath, `\\`)
	}
	return `\\?\` + winPath
}

// ValidateSafeRelPath validates a relative path (slash or backslash separated),
// rejecting empty values, NUL bytes, drive prefixes, absolute paths, and parent traversals.
func ValidateSafeRelPath(rel string) (string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("path contains NUL byte")
	}
	if strings.TrimSpace(rel) == "" {
		return "", fmt.Errorf("empty relative path")
	}
	norm := NormalizeSlash(rel)
	if strings.HasPrefix(norm, "/") {
		return "", fmt.Errorf("absolute path not allowed: %s", rel)
	}
	// Reject Windows drive prefix like C: or C:/foo
	if len(norm) >= 2 && isASCIILetter(norm[0]) && norm[1] == ':' {
		return "", fmt.Errorf("drive-qualified path not allowed: %s", rel)
	}
	// Reject segments equal to ".." without trimming trailing spaces on real filenames.
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path traversal not allowed: %s", rel)
		}
	}
	// Collapse redundant "." and "//" while preserving trailing spaces in file names.
	parts := strings.Split(norm, "/")
	cleaned := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		cleaned = append(cleaned, seg)
	}
	if len(cleaned) == 0 {
		return "", fmt.Errorf("relative path resolves to empty: %s", rel)
	}
	return strings.Join(cleaned, "/"), nil
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// WriteFileAtomic writes data to a temp file in the destination directory and renames it atomically.
func WriteFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create parent dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-markdocx-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		// Ignore chmod errors on filesystems that don't support POSIX modes (e.g., Windows).
		if !isChmodIgnorable(err) {
			_ = tmp.Close()
			cleanup()
			return fmt.Errorf("chmod temp file: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := renameAtomic(tmpName, targetPath); err != nil {
		cleanup()
		return fmt.Errorf("rename %s -> %s: %w", tmpName, targetPath, err)
	}
	return nil
}

// ToFileURI formats a local file path (Unix or Windows) as a valid RFC 8089 file:// URI.
// It accepts both Unix paths (/tmp/a b) and Windows paths (C:\dir\a b).
func ToFileURI(p string) string {
	norm := NormalizeSlash(strings.TrimSpace(p))
	// Handle verbatim Windows prefix if present.
	norm = strings.TrimPrefix(norm, "//?/UNC/")
	norm = strings.TrimPrefix(norm, "//?/")

	// Windows drive path: C:/...
	if len(norm) >= 2 && isASCIILetter(norm[0]) && norm[1] == ':' {
		drive := strings.ToUpper(norm[:2])
		rest := norm[2:]
		if !strings.HasPrefix(rest, "/") {
			rest = "/" + rest
		}
		return "file:///" + drive + encodeURIPath(rest)
	}
	// UNC path: //server/share/...
	if strings.HasPrefix(norm, "//") {
		return "file:" + encodeURIPath(norm)
	}
	if !strings.HasPrefix(norm, "/") {
		norm = "/" + norm
	}
	return "file://" + encodeURIPath(norm)
}

func encodeURIPath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}
