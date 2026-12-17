package database

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ErrWriterBusy means an active Market Terminal writer holds the shared lock
// for a data root, so an offline trim/migration must refuse to swap files.
var ErrWriterBusy = errors.New("a Market Terminal writer is active for this data root")

// WriterLock is an OS advisory lock held for a writer's lifetime (shared) or
// for a trim/migration swap (exclusive). It is released on Release or process
// exit, so a crash cannot leave a stale lock.
type WriterLock struct {
	file *os.File
	ov   writerLockOverlapped
}

func writerLockPathForDataRoot(root string) string {
	root = strings.TrimRight(root, string(os.PathSeparator))
	if root == "" {
		root = "."
	}
	return filepath.Join(filepath.Dir(root), "."+filepath.Base(root)+".writer.lock")
}

// WriterLockPath returns the lock file for a settings DataDirectory.
func WriterLockPath(dataDirectory string) string {
	return writerLockPathForDataRoot(DataRoot(dataDirectory))
}

// WriterLockPathForTarget resolves the data root containing target (a file or
// directory, possibly inside a "Tickers MM.DD.YYYY" folder) and returns its lock
// file path.
func WriterLockPathForTarget(target string) string {
	abs, err := filepath.Abs(target)
	if err != nil {
		abs = target
	}
	cur := abs
	if info, err := os.Stat(abs); err == nil && !info.IsDir() {
		cur = filepath.Dir(abs)
	}
	start := cur
	for {
		base := filepath.Base(cur)
		// A day folder is "<data-root base> MM.DD.YYYY" (see MarketDataDir), so
		// the data root is its sibling whose name is the folder name without the
		// " MM.DD.YYYY" suffix. Passing filepath.Dir(cur) here produced a lock
		// path for the parent of the data root, which no writer holds.
		if isDayFolderName(base) && len(base) > 11 {
			rootBase := strings.TrimSpace(base[:len(base)-11])
			if rootBase != "" {
				return writerLockPathForDataRoot(filepath.Join(filepath.Dir(cur), rootBase))
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return writerLockPathForDataRoot(start)
}

// AcquireWriterShared waits for the shared writer lock for dataDirectory.
func AcquireWriterShared(dataDirectory string) (*WriterLock, error) {
	return openWriterLock(WriterLockPath(dataDirectory), false, false)
}

// AcquireWriterExclusive refuses immediately when any writer or another
// offline mutation holds the lock.
func AcquireWriterExclusive(path string) (*WriterLock, error) {
	return openWriterLock(path, true, true)
}

// Release drops the lock. It is safe to call more than once.
func (l *WriterLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	releaseWriterLock(l)
	l.file = nil
}
