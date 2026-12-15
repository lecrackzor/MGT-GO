package utils

import (
	"os"
	"path/filepath"
	"runtime/debug"
)

// InstallCrashOutput writes unrecovered panics/fatal errors to
// logs/crash.log. The scheduled-start unit's exit-status-2 crash left no stack
// in journald; stderr goes nowhere for a desktop service, so capture it
// explicitly. Callers invoke it only when file logging is enabled.
func InstallCrashOutput() {
	dir := "logs"
	// Refuse a symlinked logs directory; MkdirAll would follow it elsewhere.
	if info, err := os.Lstat(dir); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		return
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	crashPath := filepath.Join(dir, "crash.log")
	f, err := openLogFileNoFollow(crashPath, false)
	if err != nil {
		return
	}
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
	_ = f.Close() // SetCrashOutput duplicates the descriptor
}
