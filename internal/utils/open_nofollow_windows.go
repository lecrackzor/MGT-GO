//go:build windows

package utils

import (
	"fmt"
	"os"
)

// openLogFileNoFollow rejects a symlink at path and verifies the opened
// descriptor is a regular file.
func openLogFileNoFollow(path string, readWrite bool) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symlink", path)
	}
	flags := os.O_CREATE | os.O_APPEND
	if readWrite {
		flags |= os.O_RDWR
	} else {
		flags |= os.O_WRONLY
	}
	file, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return file, nil
}
