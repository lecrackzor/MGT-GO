package database

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
)

// The legacy mirror is part of the day's byte budget. A full ladder that fits
// only before adding the mirror must hit the cap and insert nothing.
func TestFillCapIncludesLegacyMirrorBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SPY.profiles.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := ensureProfileFillTable(db); err != nil {
		t.Fatal(err)
	}
	if err := ensureProfileFill2Table(db); err != nil {
		t.Fatal(err)
	}

	next := normalizeProfile([]byte(`{"spot":1,"strikes":[[100,1,0],[200,2,0]]}`))
	stored, _, _, err := encodeProfile(nil, profileFillKeyframeEvery, next)
	if err != nil {
		t.Fatal(err)
	}
	fillPayload, err := gzipJSON(json.RawMessage(stored))
	if err != nil {
		t.Fatal(err)
	}
	legacyPayload, err := gzipJSON(json.RawMessage(stripProfileMeta(stored)))
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyPayload) == 0 {
		t.Fatal("empty legacy payload")
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmts, err := prepareFillStatements(tx)
	if err != nil {
		t.Fatal(err)
	}
	defer stmts.close()
	var res FillWriteResult
	limit := int64(len(fillPayload) + len(legacyPayload) - 1)
	writer := &fillChainWriter{stmts: stmts, res: &res, limit: limit}
	if err := writer.writeChunk([]LadderFill{{
		Timestamp: 1000,
		Endpoint:  "classic_zero",
		Payload:   next,
	}}); err != nil {
		t.Fatal(err)
	}
	if !res.CapHit {
		t.Fatalf("CapHit false with limit %d (fill=%d legacy=%d)", limit, len(fillPayload), len(legacyPayload))
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM endpoint_profile_fill2`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("fill2 rows = %d, want 0: cap check must include mirror before insert", n)
	}
	if err := tx.QueryRow(`SELECT count(*) FROM endpoint_profile_fill`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("legacy rows = %d, want 0", n)
	}
}
