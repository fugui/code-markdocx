//go:build windows

package pathutil

import (
	"os"
	"path/filepath"
	"strings"
)

func safeOSPath(p string) string {
	if p == "" {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	return ToWindowsVerbatim(abs)
}

func OpenSafe(p string) (*os.File, error) {
	return os.Open(safeOSPath(p))
}

func ReadFileSafe(p string) ([]byte, error) {
	return os.ReadFile(safeOSPath(p))
}

func StatSafe(p string) (os.FileInfo, error) {
	return os.Stat(safeOSPath(p))
}

func renameAtomic(src, dst string) error {
	// os.Rename on Windows already uses MOVEFILE_REPLACE_EXISTING on modern Go versions,
	// but apply safeOSPath in case of long paths or trailing spaces.
	srcSafe := safeOSPath(src)
	dstSafe := safeOSPath(dst)
	err := os.Rename(srcSafe, dstSafe)
	if err != nil && !strings.Contains(err.Error(), "cannot find") {
		_ = os.Remove(dstSafe)
		err = os.Rename(srcSafe, dstSafe)
	}
	return err
}

func isChmodIgnorable(_ error) bool {
	return true
}
