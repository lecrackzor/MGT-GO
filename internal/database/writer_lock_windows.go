//go:build windows

package database

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

type writerLockOverlapped = syscall.Overlapped

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errorLockViolation      = syscall.Errno(33)
)

var (
	writerKernel32         = syscall.NewLazyDLL("kernel32.dll")
	procWriterLockFileEx   = writerKernel32.NewProc("LockFileEx")
	procWriterUnlockFileEx = writerKernel32.NewProc("UnlockFileEx")
)

func openWriterLock(path string, exclusive, nonBlocking bool) (*WriterLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	flags := uint32(0)
	if exclusive {
		flags |= lockfileExclusiveLock
	}
	if nonBlocking {
		flags |= lockfileFailImmediately
	}
	l := &WriterLock{file: f}
	r1, _, callErr := procWriterLockFileEx.Call(
		uintptr(syscall.Handle(f.Fd())),
		uintptr(flags),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&l.ov)),
	)
	if r1 == 0 {
		_ = f.Close()
		if errno, ok := callErr.(syscall.Errno); ok && errno == errorLockViolation {
			return nil, ErrWriterBusy
		}
		if callErr != nil && callErr != syscall.Errno(0) {
			return nil, callErr
		}
		return nil, ErrWriterBusy
	}
	return l, nil
}

func releaseWriterLock(l *WriterLock) {
	_, _, _ = procWriterUnlockFileEx.Call(
		uintptr(syscall.Handle(l.file.Fd())),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&l.ov)),
	)
	_ = l.file.Close()
}
