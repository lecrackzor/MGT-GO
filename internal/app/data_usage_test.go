package app

import (
	"os"
	"path/filepath"
	"testing"

	"market-terminal/internal/config"
)

// MGT-014: GetDataUsage reports per-folder and total sizes by stat-ing files,
// never opening or writing them.
func TestGetDataUsageSumsDayFolders(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "Tickers")
	for _, name := range []string{"Tickers 11.17.2026", "Tickers 11.18.2026"} {
		day := filepath.Join(root, name)
		if err := os.MkdirAll(day, 0o755); err != nil {
			t.Fatal(err)
		}
		// 1 KB and 2 KB files.
		size := 1024
		if name == "Tickers 11.18.2026" {
			size = 2048
		}
		if err := os.WriteFile(filepath.Join(day, "SPX.db"), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A sibling that is not a day folder must not be counted, and neither may a
	// backup directory that merely shares the data-root prefix.
	if err := os.MkdirAll(filepath.Join(root, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(root, "Tickers backup")
	if err := os.MkdirAll(backup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "SPX.db"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	settingsManager := config.NewSettingsManager(filepath.Join(root, "config.yaml"))
	// Point the app at our data directory without a config file on disk.
	settingsManager.SetSettings(&config.Settings{DataDirectory: dataDir})
	app := &App{settingsManager: settingsManager, debugPrint: func(string, string) {}}

	usage := app.GetDataUsage()
	if usage.FolderCount != 2 {
		t.Fatalf("folder count = %d, want 2", usage.FolderCount)
	}
	if usage.TotalBytes != 3*1024 {
		t.Fatalf("total bytes = %d, want %d", usage.TotalBytes, 3*1024)
	}
	if usage.Folders["Tickers 11.18.2026"] != 2048 {
		t.Fatalf("per-folder bytes = %d", usage.Folders["Tickers 11.18.2026"])
	}
}
