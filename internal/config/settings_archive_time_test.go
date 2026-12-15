package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestArchiveTaskTimeClampsBeforePublication(t *testing.T) {
	cases := map[string]string{
		"16:00":    "17:00",
		" 9:05 ":   "17:00",
		"17:00":    "17:00",
		"17:30":    "17:30",
		"23:59":    "23:59",
		"nonsense": "17:15",
		"17:15abc": "17:15",
		"17:15:30": "17:15",
		"17:30:99": "17:15",
		"":         "17:15",
	}
	for in, want := range cases {
		for _, field := range []string{"archive_task_time", "eod_backfill_time"} {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(field+": \""+in+"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			sm := NewSettingsManager(path)
			got, err := sm.LoadSettings()
			if err != nil {
				t.Fatalf("%s %q load: %v", field, in, err)
			}
			actual := got.ArchiveTaskTime
			if field == "eod_backfill_time" {
				actual = got.EODBackfillTime
			}
			if actual != want {
				t.Fatalf("%s %q loaded as %q, want %q", field, in, actual, want)
			}
		}
	}
}
