package config

import (
	"os"
	"path/filepath"
	"testing"
)

// R15-3/4: a config file that omits a key must keep that key's default, and a
// first run must apply the same environment keys as a file-backed load.
func TestLoadSettingsKeepsDefaultsForMissingKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("api_key: file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(NinjaAPIKeyEnvVar, "env-ninja")
	sm := NewSettingsManager(path)
	settings, err := sm.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !settings.EnableLogging {
		t.Fatal("EnableLogging defaulted to false for a file without the key")
	}
	if !settings.Use24HourTime {
		t.Fatal("Use24HourTime defaulted to false for a file without the key")
	}
	if settings.ChartZoomFilterPercent != 1.0 {
		t.Fatalf("ChartZoomFilterPercent = %v, want the default 1.0", settings.ChartZoomFilterPercent)
	}
	if settings.AssumedLimitPerMin != DefaultAssumedLimitPerMin {
		t.Fatalf("AssumedLimitPerMin = %d, want %d", settings.AssumedLimitPerMin, DefaultAssumedLimitPerMin)
	}
	if settings.MaxSampleAgeSeconds != DefaultMaxSampleAgeSeconds {
		t.Fatalf("MaxSampleAgeSeconds = %d, want %d", settings.MaxSampleAgeSeconds, DefaultMaxSampleAgeSeconds)
	}
	if settings.NinjaAPIKey != "env-ninja" {
		t.Fatalf("NinjaAPIKey = %q, want the environment key", settings.NinjaAPIKey)
	}
	if settings.APITKey != "file-key" {
		t.Fatalf("APITKey = %q, want file-key", settings.APITKey)
	}
}

func TestLoadSettingsNoFileUsesDefaultsAndNinjaEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml") // deliberately absent
	t.Setenv(NinjaAPIKeyEnvVar, "env-ninja")
	sm := NewSettingsManager(path)
	settings, err := sm.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if settings.NinjaAPIKey != "env-ninja" {
		t.Fatalf("NinjaAPIKey = %q, want the environment key on a first run", settings.NinjaAPIKey)
	}
	if settings.AssumedLimitPerMin != DefaultAssumedLimitPerMin {
		t.Fatalf("AssumedLimitPerMin = %d, want %d", settings.AssumedLimitPerMin, DefaultAssumedLimitPerMin)
	}
	if settings.MaxSampleAgeSeconds != DefaultMaxSampleAgeSeconds {
		t.Fatalf("MaxSampleAgeSeconds = %d, want %d", settings.MaxSampleAgeSeconds, DefaultMaxSampleAgeSeconds)
	}
}
