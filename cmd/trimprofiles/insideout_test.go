package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A symlinked --out directory whose target lies inside the walked root must
// still be skipped so prior copies are not trimmed as inputs.
func TestInsideOutDirResolvesSymlinkedOut(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	target := filepath.Join(root, "out")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "out-link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	copied := filepath.Join(target, "SPX.profiles.db")
	if err := os.WriteFile(copied, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if !insideOutDir(link, copied) {
		t.Fatal("symlinked --out target inside root was not treated as output")
	}
	notYet := filepath.Join(target, "not-created-yet.profiles.db")
	if !insideOutDir(link, notYet) {
		t.Fatal("non-existent destination under symlinked --out was not treated as output")
	}
	other := filepath.Join(root, "SPX.profiles.db")
	if insideOutDir(link, other) {
		t.Fatal("file outside the output directory was treated as output")
	}
}

// The containment check must not depend on appending a separator to the output
// root: that breaks for the filesystem root ("//") and misreads sibling names
// that merely share a prefix.
func TestInsideOutDirRootTrailingSeparatorAndSiblingPrefix(t *testing.T) {
	base := t.TempDir()
	out := filepath.Join(base, "out")
	if err := os.MkdirAll(out, 0700); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(out, "SPX.profiles.db")
	if !insideOutDir(out, inside) {
		t.Fatal("file inside --out was not treated as output")
	}
	if !insideOutDir(out+string(os.PathSeparator), inside) {
		t.Fatal("--out with a trailing separator was not treated as output")
	}
	sibling := filepath.Join(base, "out2", "SPX.profiles.db")
	if insideOutDir(out, sibling) {
		t.Fatal("sibling directory sharing a prefix was treated as inside --out")
	}
	// The filesystem root contains every absolute path on its drive.
	root := filepath.VolumeName(inside) + string(os.PathSeparator)
	if !insideOutDir(root, inside) {
		t.Fatalf("path under the filesystem root --out %q was not treated as output", root)
	}
}
