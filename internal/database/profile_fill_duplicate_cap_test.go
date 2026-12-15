package database

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
)

// Retrying an already-stored ladder when the day is at its byte limit must not
// trip CapHit: duplicate rows consume no bytes and the retry should still make
// progress on remaining new rows.
func TestFillCapIgnoresDuplicateRowsAtLimit(t *testing.T) {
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
	next := normalizeProfile([]byte(`{"spot":1,"strikes":[[100,1,0]]}`))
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
	first := &fillChainWriter{stmts: stmts, res: &res, limit: 1 << 30}
	if err := first.writeChunk([]LadderFill{{
		Timestamp: 1000, Endpoint: "classic_zero", Payload: next,
	}}); err != nil {
		t.Fatal(err)
	}
	if res.Written != 1 || res.CapHit {
		t.Fatalf("initial write = %+v", res)
	}
	spent := int64(len(fillPayload) + len(legacyPayload))
	var again FillWriteResult
	retry := &fillChainWriter{
		stmts:   stmts,
		res:     &again,
		already: spent,
		limit:   spent + 1, // no room for any new bytes
	}
	if err := retry.writeChunk([]LadderFill{{
		Timestamp: 1000, Endpoint: "classic_zero", Payload: next,
	}}); err != nil {
		t.Fatal(err)
	}
	if again.CapHit {
		t.Fatalf("duplicate retry tripped CapHit at exact existing spend: %+v", again)
	}
	if again.Written != 0 || again.Bytes != 0 {
		t.Fatalf("duplicate retry counted bytes: %+v", again)
	}
}
