package config

import (
	"os"
	"path/filepath"
	"testing"
)

func chdirForTest(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
}

// A corrupt duplicate config must not be copied into the canonical path; doing
// so made subsequent saves fail permanently.
func TestCorruptDuplicateConfigIsNotMigrated(t *testing.T) {
	work := t.TempDir()
	canonical := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(filepath.Join(work, ConfigFileName), []byte("api_key: [\nbroken"), 0600); err != nil {
		t.Fatal(err)
	}
	chdirForTest(t, work)

	sm := NewSettingsManager(canonical)
	if _, err := sm.LoadSettings(); err != nil {
		t.Fatalf("LoadSettings with corrupt duplicate: %v", err)
	}
	if _, err := os.Stat(canonical); !os.IsNotExist(err) {
		t.Fatalf("corrupt duplicate was copied to canonical: %v", err)
	}
}

func TestValidDuplicateConfigStillMigrates(t *testing.T) {
	work := t.TempDir()
	canonical := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(filepath.Join(work, ConfigFileName), []byte("api_key: migrated-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	chdirForTest(t, work)

	sm := NewSettingsManager(canonical)
	settings, err := sm.LoadSettings()
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	if settings == nil || settings.APITKey != "migrated-key" {
		t.Fatalf("settings after migration = %+v, want key migrated-key", settings)
	}
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("canonical config was not created: %v", err)
	}
}
