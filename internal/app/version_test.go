package app

import "testing"

// MGT-004: GetVersion must report the build's Version, so the displayed version
// and the release tag cannot drift apart.
func TestGetVersionReportsBuildVersion(t *testing.T) {
	original := Version
	t.Cleanup(func() { Version = original })

	Version = "v9.9.9-test"
	if got := (&App{}).GetVersion(); got != Version {
		t.Fatalf("GetVersion = %q, want %q", got, Version)
	}
	if original != "dev" {
		t.Fatalf("default Version = %q, want dev in a plain build", original)
	}
}
