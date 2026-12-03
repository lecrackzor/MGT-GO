package database

import (
	"os"
	"path/filepath"
	"testing"

	"market-terminal/internal/config"
)

// MGT-013: the watermark is a read-only gate. It reports whether the archive
// pass may start and never removes anything.
func TestDiskWatermarkReportsWithoutDeleting(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "Tickers")
	// A day folder that must survive the check.
	day := filepath.Join(root, "Tickers 11.17.2026")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(day, "SPX.db")
	if err := os.WriteFile(sentinel, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A floor of 0 GB with real free space: the pass may start.
	ok, freeGB, minGB, err := DiskWatermarkStatus(dataDir, 1)
	if err != nil {
		t.Fatal(err)
	}
	if minGB != 1 {
		t.Fatalf("minGB = %d, want 1", minGB)
	}
	if freeGB <= 0 {
		t.Fatalf("freeGB = %f, want a positive figure", freeGB)
	}
	if !ok {
		t.Fatalf("watermark held with %f GB free and a 1 GB floor", freeGB)
	}

	// A floor that no disk can meet must hold the pass.
	ok, _, _, err = DiskWatermarkStatus(dataDir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("watermark allowed the pass with an unreachable floor")
	}

	// Nothing was deleted either way.
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("watermark deleted data: %v", err)
	}
}

// A 0 floor resolves to the default, never to "no floor".
func TestDiskWatermarkZeroUsesDefault(t *testing.T) {
	_, _, minGB, err := DiskWatermarkStatus(filepath.Join(t.TempDir(), "Tickers"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if minGB != config.DefaultMinFreeGB {
		t.Fatalf("minGB = %d, want default %d", minGB, config.DefaultMinFreeGB)
	}
}
