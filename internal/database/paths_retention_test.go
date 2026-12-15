package database

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

// R16-1: a trailing separator must not move day folders outside the data root.
func TestDataRootCleansTrailingSeparator(t *testing.T) {
	dir := t.TempDir()
	got := DataRoot(dir + string(os.PathSeparator))
	if got != filepath.Clean(dir) {
		t.Fatalf("DataRoot = %q, want %q", got, filepath.Clean(dir))
	}
	day := MarketDataDir(dir+string(os.PathSeparator), time.Date(2026, 12, 15, 12, 0, 0, 0, utils.GetMarketTimezone()))
	// Day folders are siblings sharing the root as a name prefix, never
	// children of it: a trailing separator must not produce "<dir>/ 12.15.2026".
	if filepath.Dir(day) != filepath.Dir(filepath.Clean(dir)) {
		t.Fatalf("day folder %q is not a sibling of %q", day, dir)
	}
	if !strings.HasPrefix(filepath.Base(day), filepath.Base(dir)+" ") {
		t.Fatalf("day folder %q does not use the cleaned root prefix", day)
	}
}

// R16-2: a relative data root has parent ".", which the old prefix check
// rejected for every candidate and silently disabled retention.
func TestPruneOldDaysRelativeRoot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	old := "Tickers 01.02.2020"
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneOldDays("Tickers", 30, time.Date(2026, 12, 15, 12, 0, 0, 0, utils.GetMarketTimezone()))
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != old {
		t.Fatalf("removed = %v, want the relative day folder", removed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old folder still exists: %v", err)
	}
}

// R16-3: a keyword or all-punctuation vendor key must not produce invalid SQL.
func TestSanitizeFieldNameAvoidsKeywordsAndEmpty(t *testing.T) {
	if got := sanitizeFieldName("---"); got != "" {
		t.Fatalf("all-punctuation key sanitized to %q, want empty", got)
	}
	for _, key := range []string{"order", "group", "select", "table"} {
		if got := sanitizeFieldName(key); got != "_"+key {
			t.Fatalf("%q sanitized to %q, want _%s", key, got, key)
		}
	}
	if got := sanitizeFieldName("9lives"); got != "_9lives" {
		t.Fatalf("leading-digit key sanitized to %q", got)
	}
}

// R18-16/R26-14: Windows paths are case-insensitive; Unix paths are exact, so
// a differently-cased sibling belongs to a different root.
func TestHasPrefixFold(t *testing.T) {
	got := hasPrefixFold("Tickers 12.15.2026", "tickers ")
	want := runtime.GOOS == "windows"
	if got != want {
		t.Fatalf("case-folded prefix match = %v, want %v on %s", got, want, runtime.GOOS)
	}
	if !hasPrefixFold("Tickers 12.15.2026", "Tickers ") {
		t.Fatal("exact prefix did not match")
	}
	if hasPrefixFold("Tickers-backup", "Tickers ") {
		t.Fatal("short non-matching name matched")
	}
}
