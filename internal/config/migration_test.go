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
}
