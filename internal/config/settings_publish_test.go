package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A routine save must not persist an environment/keyring-supplied API key that
// is not already in config.yaml.
func TestSaveSettingsDoesNotPersistEnvOnlyAPIKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	sm := NewSettingsManager(path)
	if err := sm.SaveSettingsWithOptions(getDefaultSettings(), true); err != nil {
		t.Fatal(err)
	}
	// Simulate an environment-provided key held only in memory.
	current := sm.GetSettings()
	withEnv := *current
	withEnv.APITKey = "env-only-key"
	sm.settings = &withEnv
	if err := sm.SaveSettingsWithOptions(&withEnv, false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "env-only-key") {
		t.Fatal("routine save persisted an environment-only API key into config.yaml")
	}
}

// A Ninja key supplied only by the environment must not be written by a
// routine settings save, while a user-typed key still is.
func TestSaveSettingsDoesNotPersistEnvOnlyNinjaKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	t.Setenv(NinjaAPIKeyEnvVar, "env-ninja-only")
	sm := NewSettingsManager(path)
	if err := sm.SaveSettingsWithOptions(getDefaultSettings(), true); err != nil {
		t.Fatal(err)
	}
	current := sm.GetSettings()
	withEnv := *current
	withEnv.NinjaAPIKey = "env-ninja-only"
	sm.settings = &withEnv
	if err := sm.SaveSettingsWithOptions(&withEnv, false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "env-ninja-only") {
		t.Fatal("routine save persisted an environment-only Ninja key")
	}
	if got := sm.GetSettings().NinjaAPIKey; got != "env-ninja-only" {
		t.Fatalf("in-memory Ninja key = %q, want env key", got)
	}

	typed := *current
	typed.NinjaAPIKey = "user-typed-ninja"
	sm.settings = &typed
	if err := sm.SaveSettingsWithOptions(&typed, false); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "user-typed-ninja") {
		t.Fatal("user-typed Ninja key was not persisted")
	}
}

// First-run/API-key saves must not persist an env-only Ninja key either.
func TestSaveSettingsWithAPIKeyDoesNotPersistEnvOnlyNinjaKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	t.Setenv(NinjaAPIKeyEnvVar, "env-ninja-on-setup")
	sm := NewSettingsManager(path)
	settings := getDefaultSettings()
	settings.APITKey = "user-gex-key"
	settings.NinjaAPIKey = "env-ninja-on-setup"
	if err := sm.SaveSettingsWithOptions(settings, true); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "env-ninja-on-setup") {
		t.Fatal("setup save persisted the environment-only Ninja key")
	}
	if !strings.Contains(string(raw), "user-gex-key") {
		t.Fatal("setup save did not persist the user API key")
	}
}

// A failed config write must not replace the in-memory settings.
func TestSaveSettingsDoesNotPublishOnWriteFailure(t *testing.T) {
	dir := t.TempDir()
	// Make the config path a non-empty directory so os.WriteFile fails.
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.MkdirAll(filepath.Join(configPath, "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}
	sm := NewSettingsManager(configPath)
	old := &Settings{APITKey: "old-key", EODMaxLadderMB: 200}
	sm.settings = old
	if err := sm.SaveSettingsWithOptions(&Settings{APITKey: "new-key", EODMaxLadderMB: 50}, true); err == nil {
		t.Fatal("expected write failure against a directory path")
	}
	if got := sm.GetSettings(); got != old || got.APITKey != "old-key" || got.EODMaxLadderMB != 200 {
		t.Fatalf("failed save changed in-memory settings: %+v", got)
	}
}

// Both archive clocks are clamped on save as well as on load, so the file, the
// published settings and the effective schedule agree.
func TestSaveSettingsClampsArchiveClocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	sm := NewSettingsManager(path)
	settings := getDefaultSettings()
	settings.EODBackfillTime = "16:00"
	settings.ArchiveTaskTime = "16:30"
	if err := sm.SaveSettingsWithOptions(settings, true); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{`eod_backfill_time: "17:00"`, `archive_task_time: "17:00"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("saved config missing %q:\n%s", want, text)
		}
	}
	cur := sm.GetSettings()
	if cur.EODBackfillTime != "17:00" || cur.ArchiveTaskTime != "17:00" {
		t.Fatalf("published clocks = %q / %q, want 17:00", cur.EODBackfillTime, cur.ArchiveTaskTime)
	}
}
