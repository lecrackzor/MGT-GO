//go:build !windows

package backfill

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// ErrProcessLockBusy means another Market Terminal process is currently
// running the archive recovery pass for this data root.
var ErrProcessLockBusy = errors.New("archive recovery is already running in another process")

// processLock is an OS-level advisory lock. It is released automatically when
// the process exits, so a crash cannot leave a stale lock file that blocks the
// next recovery forever.
type processLock struct {
	file *os.File
}

func acquireProcessLock(path string) (*processLock, error) {
	return openProcessLock(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

// acquireProcessLockBlocking waits until the ledger save lock is free.
func acquireProcessLockBlocking(path string) (*processLock, error) {
	return openProcessLock(path, syscall.LOCK_EX)
}

func openProcessLock(path string, how int) (*processLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrProcessLockBusy
		}
		return nil, err
	}
	return &processLock{file: f}, nil
}

// Release drops the lock. It is safe to call more than once.
func (l *processLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}
