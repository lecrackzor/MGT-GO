package database

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"testing"
)

// A same-timestamp ladder rewrite leaves the row count unchanged. The cached
// read path must notice (via data_version/bytes) and rebuild instead of serving
// the old payload forever.
func TestProfileCacheDetectsInPlacePayloadRewrite(t *testing.T) {
	db, path, store := lateRowDB(t)
	const T = 1000.0
	store(T, `{"spot":1,"strikes":[[100,1,0]]}`)
	dl := NewDataLoader(nil, func(string, string) {})
	defer dl.Close()

	at := T + 60
	first, _, _, err := dl.profileAtCached(path, db, "classic_zero", &at)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if !bytes.Contains(first, []byte(`"spot":1`)) {
		t.Fatalf("first body = %s", first)
	}

	// Rewrite through a separate connection, like the live writer does.
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	payload, err := gzipJSON(json.RawMessage(`{"spot":2,"strikes":[[100,2,0]]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(`UPDATE endpoint_profile SET payload = ? WHERE timestamp = ? AND endpoint = 'classic_zero'`, payload, T); err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	second, _, _, err := dl.profileAtCached(path, db, "classic_zero", &at)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if !bytes.Contains(second, []byte(`"spot":2`)) {
		t.Fatalf("cached body kept the rewritten payload: %s", second)
	}
}

// PRAGMA data_version is per-connection. Reopening a pooled handle after its
// idle reaper closed it must not let an old cache entry match the new
// connection's counter and serve a stale same-length rewritten payload.
func TestProfileCacheRebuildsAcrossConnectionReopen(t *testing.T) {
	db1, path, store := lateRowDB(t)
	const T = 1000.0
	store(T, `{"spot":1,"strikes":[[100,1,0]]}`)
	dl := NewDataLoader(nil, func(string, string) {})
	defer dl.Close()

	at := T + 60
	first, _, _, err := dl.profileAtCached(path, db1, "classic_zero", &at)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if !bytes.Contains(first, []byte(`"spot":1`)) {
		t.Fatalf("first body = %s", first)
	}
	// Simulate the loader pool reaping/closing its handle.
	if err := db1.Close(); err != nil {
		t.Fatal(err)
	}
	// External writer rewrites the same-length payload while no loader handle
	// is open.
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := gzipJSON(json.RawMessage(`{"spot":2,"strikes":[[100,2,0]]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(`UPDATE endpoint_profile SET payload = ? WHERE timestamp = ? AND endpoint = 'classic_zero'`, payload, T); err != nil {
		t.Fatal(err)
	}
	writer.Close()

	// A new handle (new *sql.DB) starts with a fresh data_version.
	db2, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	second, _, _, err := dl.profileAtCached(path, db2, "classic_zero", &at)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if !bytes.Contains(second, []byte(`"spot":2`)) {
		t.Fatalf("reopened connection served stale cached body: %s", second)
	}
}
