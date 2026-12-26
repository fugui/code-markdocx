//go:build !windows

package pathutil

import "syscall"

// FreeDiskBytes returns the available bytes for non-privileged callers on the filesystem containing dir.
func FreeDiskBytes(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
