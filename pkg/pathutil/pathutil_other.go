//go:build !windows

package pathutil

import "os"

func OpenSafe(p string) (*os.File, error) {
	return os.Open(p)
}

func ReadFileSafe(p string) ([]byte, error) {
	return os.ReadFile(p)
}

func StatSafe(p string) (os.FileInfo, error) {
	return os.Stat(p)
}

func renameAtomic(src, dst string) error {
	return os.Rename(src, dst)
}

func isChmodIgnorable(_ error) bool {
	return false
}
