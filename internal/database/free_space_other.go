//go:build !windows

package database

import "syscall"

// freeBytesOnVolume reports the free bytes available on the volume that holds
// an existing path.
func freeBytesOnVolume(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}
