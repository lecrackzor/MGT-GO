package app

import (
	"path/filepath"
	"testing"

	"market-terminal/internal/config"
)

// R14-12: a missing config file with a documented environment API key is a
// configured deployment, not a first run. CheckFirstRun must let LoadSettings
// merge the environment key before deciding.
func TestCheckFirstRunAcceptsEnvironmentAPIKey(t *testing.T) {
	dir := t.TempDir()
	sm := config.NewSettingsManager(filepath.Join(dir, "config.yaml"))
	t.Setenv(config.APIKeyEnvVar, "env-api-key")
	a := &App{settingsManager: sm}
	if a.CheckFirstRun() {
		t.Fatal("env-only API key was treated as a first run")
	}
}

func TestCheckFirstRunWithoutAnyKey(t *testing.T) {
	dir := t.TempDir()
	sm := config.NewSettingsManager(filepath.Join(dir, "config.yaml"))
	t.Setenv(config.APIKeyEnvVar, "")
	a := &App{settingsManager: sm}
	if !a.CheckFirstRun() {
		t.Fatal("missing API key was not treated as a first run")
	}
}
