package database

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// MGT-022 acceptance: LoadChartData on a date with no folder must not create
// one. (DBPath is pure; only the writer calls EnsureDBDir.)
func TestLoadChartDataCreatesNoFolder(t *testing.T) {
	root := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(root, "Tickers")}
	dl := NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	day := time.Date(2030, 1, 2, 0, 0, 0, 0, utils.GetMarketTimezone())
	// Record what is in the parent before and after.
	before, _ := os.ReadDir(root)
	if _, _, err := dl.LoadChartData("SPX", day, 100, nil); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadDir(root)
	if len(after) != len(before) {
		t.Fatalf("LoadChartData created a folder: %d entries before, %d after", len(before), len(after))
	}
	expected := filepath.Join(root, "Tickers "+day.Format("01.02.2006"))
	if _, err := os.Stat(expected); !os.IsNotExist(err) {
		t.Fatalf("day folder %s was created by a read", expected)
	}
}
