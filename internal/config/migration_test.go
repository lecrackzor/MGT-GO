package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Migrating an old JSON config must carry its API key into the new YAML file;
// the routine save path preserves only a key already on disk, which does not
// exist during the first migration.
func TestMigrateOldSettingsKeepsAPIKey(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "settings.json")
	newPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(oldPath, []byte(`{"api_key":"migrated-secret-key","enable_debug":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ok, err := MigrateOldSettings(oldPath, newPath)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if !ok {
		t.Fatal("migration reported no old file")
	}
	raw, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "api_key: migrated-secret-key") {
		t.Fatalf("migrated config lost API key:\n%s", raw)
	}
	// Keys the old file never carried must migrate as their defaults, not as
	// Go zero values that disable logging or 24-hour chart times.
	for _, want := range []string{"enable_logging: true", "use_24_hour_time: true", "assumed_limit_per_min: 600", "max_sample_age_seconds: 120"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("migrated config is missing default %q:\n%s", want, raw)
		}
	}
}
