//go:build windows

package backfill

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// ErrProcessLockBusy means another Market Terminal process is currently
// running the archive recovery pass for this data root.
var ErrProcessLockBusy = errors.New("archive recovery is already running in another process")

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errorLockViolation      = syscall.Errno(33)
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

// processLock is an OS-level byte-range lock. It is released when the process
// exits, so a crash cannot leave a stale lock that blocks the next recovery.
type processLock struct {
	file *os.File
	ov   syscall.Overlapped
}

func acquireProcessLock(path string) (*processLock, error) {
	return openProcessLock(path, lockfileFailImmediately|lockfileExclusiveLock)
}

// acquireProcessLockBlocking waits until the ledger save lock is free.
func acquireProcessLockBlocking(path string) (*processLock, error) {
	return openProcessLock(path, lockfileExclusiveLock)
}

func openProcessLock(path string, flags uint32) (*processLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	l := &processLock{file: f}
	r1, _, callErr := procLockFileEx.Call(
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
			return nil, ErrProcessLockBusy
		}
		if callErr != nil && callErr != syscall.Errno(0) {
			return nil, callErr
		}
		return nil, ErrProcessLockBusy
	}
	return l, nil
}

// Release drops the lock. It is safe to call more than once.
func (l *processLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_, _, _ = procUnlockFileEx.Call(
		uintptr(syscall.Handle(l.file.Fd())),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&l.ov)),
	)
	_ = l.file.Close()
	l.file = nil
}
