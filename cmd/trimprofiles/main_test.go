package main

import (
	"os"
	"path/filepath"
	"testing"

	"market-terminal/internal/database"
)

func TestReportFailedRejectsUnreadableEndpoints(t *testing.T) {
	if reportFailed(&database.TrimReport{IntegrityOK: true}) {
		t.Fatal("clean report marked failed")
	}
	if !reportFailed(&database.TrimReport{
		IntegrityOK: true,
		Endpoints:   []database.TrimEndpoint{{Name: "classic_zero", Unreadable: 1}},
	}) {
		t.Fatal("unreadable rows were not treated as failure; --apply would swap a lossy copy")
	}
}

// An absolute input root must produce a destination relative to that root under
// --out, never an embedded volume/colon (Windows) or a nested absolute tree
// (Unix). A single-file root keeps just the file name.
func TestDestPathForAbsoluteRoots(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "mgt-data", "Tickers 12.16.2026")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "SPX.profiles.db")
	if err := os.WriteFile(src, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(base, "trimmed-out")

	dst := destPathFor(outDir, src, []string{root})
	want := filepath.Join(outDir, "SPX.profiles.db")
	if dst != want {
		t.Fatalf("destPathFor(root) = %q, want %q", dst, want)
	}
	if !insideOutDir(outDir, dst) {
		t.Fatal("destination under absolute root was not treated as inside --out")
	}

	dayParent := filepath.Dir(root)
	nested := destPathFor(outDir, src, []string{dayParent})
	wantNested := filepath.Join(outDir, "Tickers 12.16.2026", "SPX.profiles.db")
	if nested != wantNested {
		t.Fatalf("destPathFor(parent) = %q, want %q", nested, wantNested)
	}

	single := destPathFor(outDir, src, []string{src})
	if single != want {
		t.Fatalf("destPathFor(single file root) = %q, want %q", single, want)
	}
}
