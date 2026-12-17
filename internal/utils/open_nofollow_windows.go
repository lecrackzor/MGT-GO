//go:build windows

package utils

import (
	"fmt"
	"os"
	"syscall"
)

// openLogFileNoFollow opens path without following a final-component reparse
// point (symlink/junction) and verifies the opened descriptor is a regular
// file. FILE_FLAG_OPEN_REPARSE_POINT makes the check atomic with the open,
// closing the Lstat/OpenFile swap window.
func openLogFileNoFollow(path string, readWrite bool) (*os.File, error) {
	flags := syscall.O_CREAT | syscall.O_APPEND | syscall.O_WRONLY | syscall.FILE_FLAG_OPEN_REPARSE_POINT
	if readWrite {
		flags = syscall.O_CREAT | syscall.O_APPEND | syscall.O_RDWR | syscall.FILE_FLAG_OPEN_REPARSE_POINT
	}
	fd, err := syscall.Open(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	var raw syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(fd, &raw); err != nil {
		_ = syscall.CloseHandle(fd)
		return nil, fmt.Errorf("%s: inspect log file: %w", path, err)
	}
	if raw.FileAttributes&(syscall.FILE_ATTRIBUTE_REPARSE_POINT|syscall.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = syscall.CloseHandle(fd)
		return nil, fmt.Errorf("%s is a reparse point or directory", path)
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.CloseHandle(fd)
		return nil, fmt.Errorf("failed to wrap log descriptor for %s", path)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return file, nil
}
