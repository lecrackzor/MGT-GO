package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A symlinked directory root was reported as a directory by os.Stat, but
// filepath.Walk used Lstat on it and walked nothing; resolve it before walking.
func TestCollectProfileFilesResolvesSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(real, "SPX.profiles.db")
	if err := os.WriteFile(want, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	files, problems := collectProfileFiles([]string{link}, filepath.Join(base, "out"))
	if problems != 0 {
		t.Fatalf("problems = %d, want 0", problems)
	}
	if len(files) != 1 || files[0] != want {
		t.Fatalf("files = %v, want [%s]", files, want)
	}
}
