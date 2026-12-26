package pathutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToWindowsVerbatim(t *testing.T) {
	short := `C:\docs\normal.docx`
	if got := ToWindowsVerbatim(short); got != short {
		t.Fatalf("short path should remain unchanged, got %q", got)
	}

	trailingSpace := `C:\docs\design (EDS) .docx`
	if got := ToWindowsVerbatim(trailingSpace); got != trailingSpace {
		// Trailing space is inside filename before ext, not at end of segment.
		t.Fatalf("non-trailing segment space should not force verbatim, got %q", got)
	}

	dirTrailingSpace := `C:\docs\folder \file.docx`
	if got := ToWindowsVerbatim(dirTrailingSpace); got != `\\?\C:\docs\folder \file.docx` {
		t.Fatalf("expected verbatim for trailing space segment, got %q", got)
	}

	longPath := `C:\` + strings.Repeat("a", 250) + `\doc.docx`
	if got := ToWindowsVerbatim(longPath); !strings.HasPrefix(got, `\\?\C:\`) {
		t.Fatalf("expected verbatim for long path, got %q", got)
	}

	uncLong := `\\server\share\` + strings.Repeat("b", 250) + `\doc.docx`
	if got := ToWindowsVerbatim(uncLong); !strings.HasPrefix(got, `\\?\UNC\server\share\`) {
		t.Fatalf("expected UNC verbatim path, got %q", got)
	}
}

func TestValidateSafeRelPath(t *testing.T) {
	okCases := []string{
		"docs/arch.md",
		`docs\sub\arch.md`,
		"docs/foo .docx",
	}
	for _, c := range okCases {
		if _, err := ValidateSafeRelPath(c); err != nil {
			t.Fatalf("expected valid path %q, got err: %v", c, err)
		}
	}

	badCases := []string{
		"",
		"   ",
		"/etc/passwd",
		`\windows\system32`,
		"C:/Windows/file.md",
		"../secret.md",
		"docs/../../secret.md",
		"docs/\x00bad.md",
	}
	for _, c := range badCases {
		if _, err := ValidateSafeRelPath(c); err == nil {
			t.Fatalf("expected invalid path %q to return error", c)
		}
	}
}

func TestToFileURI(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`/tmp/lo_profile`, `file:///tmp/lo_profile`},
		{`/tmp/my dir/profile`, `file:///tmp/my%20dir/profile`},
		{`C:\Users\dev\lo profile`, `file:///C:/Users/dev/lo%20profile`},
		{`\\?\c:\temp\p`, `file:///C:/temp/p`},
	}
	for _, tc := range cases {
		if got := ToFileURI(tc.in); got != tc.want {
			t.Fatalf("ToFileURI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestWriteFileAtomicAndReadFileSafe(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sub", "file with space .txt")
	content := []byte("hello world")
	if err := WriteFileAtomic(target, content, 0644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	got, err := ReadFileSafe(target)
	if err != nil {
		t.Fatalf("ReadFileSafe: %v", err)
	}
	if string(got) != string(content) {
		t.Fatalf("got %q, want %q", string(got), string(content))
	}
	if _, err := StatSafe(target); err != nil {
		t.Fatalf("StatSafe: %v", err)
	}
	// Overwrite existing file cleanly.
	if err := WriteFileAtomic(target, []byte("updated"), 0644); err != nil {
		t.Fatalf("overwrite WriteFileAtomic: %v", err)
	}
	got2, err := os.ReadFile(target)
	if err != nil || string(got2) != "updated" {
		t.Fatalf("overwrite failed: %v %q", err, string(got2))
	}
	freeBytes, err := FreeDiskBytes(dir)
	if err != nil || freeBytes == 0 {
		t.Fatalf("expected positive FreeDiskBytes, got %d err=%v", freeBytes, err)
	}
}
