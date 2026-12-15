package database

import (
	"os"
	"path/filepath"
	"testing"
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

// A 0 (or negative) floor disables the check: it never holds, even when no
// free space is reported, and it asks for no floor.
func TestDiskWatermarkZeroDisablesFloor(t *testing.T) {
	for _, floor := range []int{0, -5} {
		ok, _, minGB, err := DiskWatermarkStatus(filepath.Join(t.TempDir(), "Tickers"), floor)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			t.Fatalf("floor %d held the pass; a disabled floor must not hold", floor)
		}
		if minGB != 0 {
			t.Fatalf("floor %d reported minGB = %d, want 0", floor, minGB)
		}
	}
}
