package api

import (
	"os"
	"strings"
	"testing"
)

// A spool that exceeds the shared budget mid-copy must release every byte it
// already reserved and leave no temp file behind.
func TestSpoolBudgetRejectionReleasesReservation(t *testing.T) {
	start := activeArchiveSpool.Load()
	// Reserve all but a tiny slice of the budget so the copy trips the limit.
	room := maxActiveSpoolBytes - start - 16
	if !reserveSpoolBytes(room) {
		t.Skipf("cannot seed spool budget: %d active", activeArchiveSpool.Load())
	}
	t.Cleanup(func() { releaseSpoolBytes(room) })

	dir := t.TempDir()
	_, _, err := spoolToTempFileBudgeted(dir, strings.NewReader(strings.Repeat("x", 4096)), 1<<20, true)
	if err == nil || !strings.Contains(err.Error(), "spool budget exceeded") {
		t.Fatalf("err = %v, want spool budget rejection", err)
	}
	if got := activeArchiveSpool.Load(); got != start+room {
		t.Fatalf("active spool = %d, want %d (rejected reservation must be released)", got, start+room)
	}
	if entries, _ := osReadDirNames(dir); len(entries) != 0 {
		t.Fatalf("rejected spool left temp file(s): %v", entries)
	}
}

func osReadDirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}
