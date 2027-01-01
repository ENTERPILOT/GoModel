//go:build !windows

package storage

import "syscall"

// availableDiskBytes returns the number of bytes available to an unprivileged
// user on the filesystem containing dir.
func availableDiskBytes(dir string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 {
		return 0, nil
	}
	//nolint:gosec // Bsize > 0 checked above; Bavail is unsigned on Linux/Darwin.
	return stat.Bavail * uint64(stat.Bsize), nil
}
