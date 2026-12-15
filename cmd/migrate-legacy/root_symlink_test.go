package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A symlinked directory root must be resolved before filepath.Walk; Walk uses
// Lstat on the root and otherwise walked nothing while exiting 0.
func TestCollectChartFilesResolvesSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(real, "SPX.db")
	if err := os.WriteFile(want, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	files, problems := collectChartFiles([]string{link})
	if problems != 0 {
		t.Fatalf("problems = %d, want 0", problems)
	}
	if len(files) != 1 || files[0] != want {
		t.Fatalf("files = %v, want [%s]", files, want)
	}
}
