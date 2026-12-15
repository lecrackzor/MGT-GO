package utils

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// With file logging disabled, the global logger must stay console-only and
// must never lazily create ./logs on the first Logf call.
func TestInitConsoleLoggerDoesNotCreateLogDir(t *testing.T) {
	globalLogger = nil
	globalLoggerOnce = sync.Once{}
	t.Cleanup(func() {
		if globalLogger != nil {
			_ = globalLogger.Close()
		}
		globalLogger = nil
		globalLoggerOnce = sync.Once{}
	})

	dir := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	InitConsoleLogger()
	Logf("logging disabled %d", 1)
	Log("logging disabled")
	Logln("logging disabled")

	if _, err := os.Stat(filepath.Join(dir, "logs")); !os.IsNotExist(err) {
		t.Fatalf("disabled logging created a logs directory: %v", err)
	}
	if _, _, ok := CurrentLogTail(1000); ok {
		t.Fatal("disabled logger reported an on-disk log file")
	}
}
