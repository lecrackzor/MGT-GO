//go:build windows

package database

import (
	"syscall"
	"unsafe"
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	getDiskFreeSpaceExWProc  = kernel32.NewProc("GetDiskFreeSpaceExW")
)

// freeBytesOnVolume reports the free bytes available to the calling user on the
// volume that holds an existing path.
func freeBytesOnVolume(path string) (int64, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var freeAvailable, total, totalFree uint64
	r, _, callErr := getDiskFreeSpaceExWProc.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeAvailable)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r == 0 {
		return 0, callErr
	}
	return int64(freeAvailable), nil
}
