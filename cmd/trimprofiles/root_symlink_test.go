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
	if len(files) != 1 {
		t.Fatalf("files = %v, want one entry for %s", files, want)
	}
	// t.TempDir() can carry Windows' 8.3 short name (RUNNER~1) while the walk
	// returns the resolved long path; compare identity, not spelling.
	gotInfo, err := os.Stat(files[0])
	if err != nil {
		t.Fatal(err)
	}
	wantInfo, err := os.Stat(want)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(gotInfo, wantInfo) {
		t.Fatalf("files = %v, want [%s]", files, want)
	}
}
