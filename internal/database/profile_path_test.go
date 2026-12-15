package database

import (
	"path/filepath"
	"testing"
)

// R19-5: an invalid ticker produces an empty chart path; deriving
// ".profiles.db" from it would create a file in the process working directory.
func TestProfileDBPathRejectsEmptyChartPath(t *testing.T) {
	if got := ProfileDBPath(""); got != "" {
		t.Fatalf("ProfileDBPath(\"\") = %q, want empty", got)
	}
	got := ProfileDBPath(filepath.Join("data", "SPX.db"))
	if got != filepath.Join("data", "SPX.profiles.db") {
		t.Fatalf("ProfileDBPath = %q", got)
	}
}
