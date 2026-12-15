package database

import (
	"strings"
	"testing"
)

// R13-13: ad-hoc read-only readers bypass the pool, so they need the same busy
// timeout to survive a writer checkpoint or schema change.
func TestReadOnlyBusyDSNAddsTimeout(t *testing.T) {
	dsn := ReadOnlyBusyDSN("/tmp/example.db")
	if !strings.Contains(dsn, "mode=ro") {
		t.Fatalf("DSN %q is not read-only", dsn)
	}
	if !strings.Contains(dsn, "busy_timeout(10000)") {
		t.Fatalf("DSN %q has no busy timeout", dsn)
	}
}
