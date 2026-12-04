package app

import (
	"os"
	"path/filepath"
	"testing"

	"market-terminal/internal/config"
)

// MGT-023: GetAvailableDates offers only day folders with a non-empty *.db.
func TestGetAvailableDatesNeedsData(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "Tickers")

	// A real day with data.
	withData := filepath.Join(root, "Tickers 03.06.2026") // a Friday
	if err := os.MkdirAll(withData, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(withData, "SPX.db"), []byte("rows"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An empty day folder.
	empty := filepath.Join(root, "Tickers 03.05.2026")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	// A folder with only orphan -shm/-wal files and a 0-byte .db.
	orphan := filepath.Join(root, "Tickers 03.04.2026")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"SPX.db", "SPX.db-shm", "SPX.db-wal"} {
		if err := os.WriteFile(filepath.Join(orphan, f), []byte{}, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sm := config.NewSettingsManager(filepath.Join(root, "config.yaml"))
	sm.SetSettings(&config.Settings{DataDirectory: dataDir})
	a := &App{settingsManager: sm, debugPrint: func(string, string) {}}

	dates := a.GetAvailableDates()
	// The current session is always offered (GetAvailableDates prepends today
	// even when its folder is empty), so assert exactly that plus the real day.
	want := map[string]bool{"2026-03-06": true}
	today := a.GetCurrentMarketDate()
	want[today] = true
	if len(dates) != len(want) {
		t.Fatalf("available dates = %v, want %v", dates, want)
	}
	for _, d := range dates {
		if !want[d] {
			t.Fatalf("unexpected date %q in %v (empty and orphan folders must be skipped)", d, dates)
		}
	}
	for _, absent := range []string{"2026-03-05", "2026-03-04"} {
		for _, d := range dates {
			if d == absent {
				t.Fatalf("%s (no data) was offered: %v", absent, dates)
			}
		}
	}
}
