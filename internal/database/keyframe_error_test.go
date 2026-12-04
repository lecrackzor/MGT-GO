package database

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

// MGT-020: a live delta chain with no full ladder in reach cannot be rebuilt;
// profileAtLive must return an error naming the endpoint instead of a nil body
// that makes the layer vanish.
func TestProfileAtLiveErrorsWhenNoKeyframe(t *testing.T) {
	dir := t.TempDir()
	// Create a profiles file with only delta rows (no full ladder).
	pdb := filepath.Join(dir, "SPX.profiles.db")
	db, err := sql.Open("sqlite", pdb)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE endpoint_profile (timestamp REAL, endpoint TEXT, payload BLOB, PRIMARY KEY(timestamp, endpoint)) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	// A delta payload: has "_d":1 so isProfileDelta is true.
	delta, err := gzipJSON(json.RawMessage(`{"_d":1,"_f":2,"n":1,"set":{"spot":7400}}`))
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := db.Prepare(`INSERT INTO endpoint_profile (timestamp, endpoint, payload) VALUES (?, 'classic_zero', ?)`)
	if err != nil {
		t.Fatal(err)
	}
	// Lower the scan bound so this test is quick; the widen path is the same.
	prevMax := maxScanRows
	maxScanRows = 100
	t.Cleanup(func() { maxScanRows = prevMax })
	base := float64(time.Date(2026, 11, 17, 10, 0, 0, 0, utils.GetMarketTimezone()).Unix())
	for i := 0; i < 102; i++ {
		if _, err := stmt.Exec(base+float64(i), delta); err != nil {
			stmt.Close()
			t.Fatal(err)
		}
	}
	stmt.Close()

	var count int
	if err := db.QueryRow(`SELECT count(*) FROM endpoint_profile`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	t.Logf("rows in endpoint_profile: %d", count)
	body, ts, _, liveErr := profileAtLive(db, "classic_zero", nil)
	t.Logf("profileAtLive: bodyNil=%v ts=%v err=%v", body == nil, ts, liveErr)
	err = liveErr
	if err == nil {
		t.Fatal("profileAtLive returned no error for a chain with no keyframe")
	}
	if !strings.Contains(err.Error(), "classic_zero") || !strings.Contains(err.Error(), "no keyframe") {
		t.Fatalf("error = %q, want it to name the endpoint and the missing keyframe", err)
	}
}
