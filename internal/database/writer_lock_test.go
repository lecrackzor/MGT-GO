package database

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"market-terminal/internal/config"
)

func TestWriterLockBlocksExclusiveWhileWriterActive(t *testing.T) {
	settings := &config.Settings{DataDirectory: filepath.Join(t.TempDir(), "Tickers")}
	dw := NewDataWriter(settings, func(string, string) {})
	lockPath := WriterLockPath(settings.DataDirectory)
	if _, err := AcquireWriterExclusive(lockPath); !errors.Is(err, ErrWriterBusy) {
		t.Fatalf("exclusive lock while writer active = %v, want ErrWriterBusy", err)
	}
	if err := dw.Close(); err != nil {
		t.Fatal(err)
	}
	lock, err := AcquireWriterExclusive(lockPath)
	if err != nil {
		t.Fatalf("exclusive lock after writer closed: %v", err)
	}
	lock.Release()
}

// An offline tool is usually pointed at a day folder or a file inside it. The
// lock it must take is the one the app holds for the data root, which sits next
// to the day folder (and is named after the data-root base, not always
// "Tickers").
func TestWriterLockPathForTargetMatchesDataRootLock(t *testing.T) {
	for _, base := range []string{"Tickers", "MyMarketData"} {
		root := filepath.Join(t.TempDir(), base)
		day := root + " 12.16.2026"
		if err := os.MkdirAll(day, 0700); err != nil {
			t.Fatal(err)
		}
		want := WriterLockPath(root)
		targets := []string{
			day,
			filepath.Join(day, "SPX.profiles.db"),
			root,
		}
		for _, target := range targets {
			if got := WriterLockPathForTarget(target); got != want {
				t.Errorf("WriterLockPathForTarget(%q) = %q, want %q", target, got, want)
			}
		}
	}
}
