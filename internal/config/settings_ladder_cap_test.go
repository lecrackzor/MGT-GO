package config

import (
	"os"
	"path/filepath"
	"testing"
)

// MGT-011: eod_max_ladder_mb 0 used to mean "unlimited", which let a recovered
// ticker-day add hundreds of MB. A zero or negative value must load as the
// default cap, while an explicit positive value is kept.
func TestLoadSettingsLadderCapZeroMeansDefault(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want int
	}{
		{name: "explicit zero becomes the default", yaml: "eod_max_ladder_mb: 0\n", want: DefaultEODMaxLadderMB},
		{name: "negative becomes the default", yaml: "eod_max_ladder_mb: -5\n", want: DefaultEODMaxLadderMB},
		{name: "positive is kept", yaml: "eod_max_ladder_mb: 350\n", want: 350},
		{name: "absent is the default", yaml: "enable_debug: true\n", want: DefaultEODMaxLadderMB},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := NewSettingsManager(path).LoadSettings()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if got.EODMaxLadderMB != tc.want {
				t.Fatalf("EODMaxLadderMB = %d, want %d", got.EODMaxLadderMB, tc.want)
			}
		})
	}
}
