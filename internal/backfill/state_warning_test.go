package backfill

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A ledger that exists but cannot be parsed must not fall back to an empty
// store silently: the warning has to be visible, because the fallback means
// every settled ticker will be downloaded again.
func TestCorruptLedgerLogsWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")
	if err := os.WriteFile(path, []byte(`{"dates": {"2026-11-17": {"SPX": broken`), 0644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(previous)

	store := newStateStore(path)
	if _, ok := store.record("2026-11-17", "SPX"); ok {
		t.Fatal("a corrupt ledger loaded a record")
	}
	out := buf.String()
	if !strings.Contains(out, "could not be parsed") {
		t.Fatalf("no warning logged for a corrupt ledger; log was %q", out)
	}
}

// A missing ledger is the first run, not corruption, and must stay quiet.
func TestMissingLedgerDoesNotWarn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")

	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(previous)

	store := newStateStore(path)
	if _, ok := store.record("2026-11-17", "SPX"); ok {
		t.Fatal("an absent ledger loaded a record")
	}
	if buf.Len() != 0 {
		t.Fatalf("a missing ledger logged %q; first run must be quiet", buf.String())
	}
}
