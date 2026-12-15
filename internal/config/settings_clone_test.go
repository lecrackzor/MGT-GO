package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestCloneSettingsDoesNotShareProfileMaps(t *testing.T) {
	live := &Settings{
		ProfileSettings: map[string]interface{}{
			"enabled": true,
			"layers": map[string]interface{}{
				"classic": true,
				"state":   false,
			},
		},
	}
	snapshot, err := CloneSettings(live)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			next, err := CloneSettings(live)
			if err != nil {
				t.Error(err)
				return
			}
			if next.ProfileSettings == nil {
				next.ProfileSettings = map[string]interface{}{}
			}
			next.ProfileSettings["layers"] = map[string]interface{}{
				"classic": i%2 == 0,
				"gamma":   true,
			}
			_ = ProfileLayers(next)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = ProfileLayers(snapshot)
		}
	}()
	wg.Wait()

	got := ProfileLayers(snapshot)
	if !got["classic"] || got["gamma"] {
		t.Fatalf("writer snapshot changed: %#v", got)
	}
}

func TestRedactedSettingsOmitsAPIKey(t *testing.T) {
	redacted := RedactedSettings(&Settings{APITKey: "secret-value", NinjaAPIKey: "ninja-secret", EnableDebug: true})
	if !redacted.HasAPIKey {
		t.Fatal("HasAPIKey should be true")
	}
	if !redacted.HasNinjaAPIKey {
		t.Fatal("HasNinjaAPIKey should be true")
	}
	if redacted.APITKey != "" || redacted.NinjaAPIKey != "" {
		t.Fatal("redacted copy still holds a key")
	}
	data, err := json.Marshal(redacted)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, `"APITKey"`) || strings.Contains(text, "api_key") || strings.Contains(text, "secret-value") || strings.Contains(text, "ninja-secret") || strings.Contains(text, `"NinjaAPIKey"`) {
		t.Fatalf("key leaked into JSON: %s", text)
	}
	if !strings.Contains(text, `"HasAPIKey":true`) || !strings.Contains(text, `"HasNinjaAPIKey":true`) {
		t.Fatalf("key flags missing: %s", text)
	}

	empty := RedactedSettings(&Settings{})
	if empty.HasAPIKey {
		t.Fatal("empty key reported as present")
	}
}

// SaveWindowDimensions must publish a fresh settings object, not mutate the
// pointer readers already hold from GetSettings.
func TestSaveWindowDimensionsPublishesCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	sm := NewSettingsManager(path)
	if err := sm.SaveSettingsWithOptions(getDefaultSettings(), true); err != nil {
		t.Fatal(err)
	}
	old := sm.GetSettings()
	if old.WindowWidth == 900 {
		t.Fatal("test needs a width different from 900")
	}
	if err := sm.SaveWindowDimensions(900, 700); err != nil {
		t.Fatal(err)
	}
	if old.WindowWidth != 0 || old.WindowHeight != 0 {
		t.Fatalf("old settings object mutated in place: %dx%d", old.WindowWidth, old.WindowHeight)
	}
	cur := sm.GetSettings()
	if cur.WindowWidth != 900 || cur.WindowHeight != 700 {
		t.Fatalf("published dimensions = %dx%d, want 900x700", cur.WindowWidth, cur.WindowHeight)
	}
}

// Creating a fresh config file from a resize must not persist keys that were
// only ever held in memory (for example from the environment).
func TestSaveWindowDimensionsDoesNotPersistEnvOnlyKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	sm := NewSettingsManager(path)
	base := getDefaultSettings()
	base.APITKey = "env-only-gex-key"
	base.NinjaAPIKey = "env-only-ninja-key"
	sm.settings = base
	if err := sm.SaveWindowDimensions(800, 600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "env-only-gex-key") || strings.Contains(string(raw), "env-only-ninja-key") {
		t.Fatalf("new config persisted in-memory API keys: %s", raw)
	}
	cur := sm.GetSettings()
	if cur.APITKey != "env-only-gex-key" || cur.NinjaAPIKey != "env-only-ninja-key" {
		t.Fatalf("published settings lost in-memory keys: %+v", cur)
	}
	if cur.WindowWidth != 800 || cur.WindowHeight != 600 {
		t.Fatalf("published dimensions = %dx%d, want 800x600", cur.WindowWidth, cur.WindowHeight)
	}
}
