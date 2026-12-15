//go:build !windows

package utils

import (
	"fmt"
	"os"
	"syscall"
)

// openLogFileNoFollow opens path with O_NOFOLLOW and verifies the opened
// descriptor is a regular file, closing the Lstat/OpenFile TOCTOU window.
func openLogFileNoFollow(path string, readWrite bool) (*os.File, error) {
	flags := syscall.O_CREAT | syscall.O_APPEND | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	if readWrite {
		flags |= syscall.O_RDWR
	} else {
		flags |= syscall.O_WRONLY
	}
	fd, err := syscall.Open(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("failed to wrap log descriptor for %s", path)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return file, nil
}
