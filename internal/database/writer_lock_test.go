package database

import (
	"errors"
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
