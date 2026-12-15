package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// An empty tier list means Classic in the query planner, so settings must
// normalize it too; otherwise the frontend treats it as "all tiers".
func TestLoadSettingsEmptyTiersMeansClassic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("api_subscription_tiers: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := NewSettingsManager(path).LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.APISubscriptionTiers, []string{"classic"}) {
		t.Fatalf("tiers = %v, want [classic]", got.APISubscriptionTiers)
	}
}
