package database

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

// lateRowDB builds a temp profile file whose classic_zero live chain has a
// full ladder at T and deltas after it, then returns the open handle. store
// inserts one row so a test can drop a "late flush" into an already-served
// range.
func lateRowDB(t *testing.T) (*sql.DB, string, func(ts float64, raw string)) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "SPY.profiles.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE endpoint_profile (
		timestamp REAL, endpoint TEXT, payload BLOB,
		PRIMARY KEY(timestamp, endpoint)) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	store := func(ts float64, raw string) {
		t.Helper()
		payload, err := gzipJSON(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO endpoint_profile VALUES (?, 'classic_zero', ?)`, ts, payload); err != nil {
			t.Fatal(err)
		}
	}
	return db, path, store
}

func delta(i int, extra string) string {
	return `{"_d":1,"n":` + strconv.Itoa(i) + `,"set":{"spot":` + strconv.Itoa(i) + extra + `}}`
}

// MGT-030/D4: a ladder row that lands late, inside an instant already served,
// must not leave a stale cached body. The cache keys on the newest row applied,
// so a request at T+120 replays the late rows in (T+30, T+60] instead of
// extending from the requested instant T+60 and skipping them.
func TestProfileCacheSeesLateRowsAfterServedInstant(t *testing.T) {
	db, path, store := lateRowDB(t)
	dl := NewDataLoader(nil, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	const T = 1000.0
	store(T, `{"spot":0,"strikes":[[100,1,0]]}`)
	store(T+10, delta(10, ""))
	store(T+30, delta(30, ""))

	// Serve T+60: the newest row is T+30, so the entry is keyed on T+30.
	at60 := T + 60
	if _, _, _, err := dl.profileAtCached(path, db, "classic_zero", &at60); err != nil {
		t.Fatalf("serve T+60: %v", err)
	}

	// A lagging flush lands rows in (T+30, T+60] after that instant was served.
	store(T+40, delta(40, `,"min_dte":7`))
	store(T+60, delta(60, ""))

	at120 := T + 120
	cached, _, _, err := dl.profileAtCached(path, db, "classic_zero", &at120)
	if err != nil {
		t.Fatalf("serve T+120: %v", err)
	}
	fresh, _, _, err := profileAt(db, "classic_zero", &at120)
	if err != nil {
		t.Fatalf("uncached T+120: %v", err)
	}
	if !bytes.Equal(cached, fresh) {
		t.Fatalf("cached body at T+120 differs from profileAt (late rows skipped):\n cached=%s\n fresh =%s", cached, fresh)
	}
	if !bytes.Contains(cached, []byte(`"min_dte":7`)) {
		t.Fatalf("cached body at T+120 lost the late row's min_dte: %s", cached)
	}
}

// D4, second clause: a row inserted at or BEFORE the entry's ts changes the
// covered-row count, so the entry is refused and rebuilt instead of extended.
func TestProfileCacheRebuildsWhenRowLandsBeforeEntryTS(t *testing.T) {
	db, path, store := lateRowDB(t)
	dl := NewDataLoader(nil, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	const T = 2000.0
	store(T, `{"spot":0,"strikes":[[100,1,0]]}`)
	store(T+10, delta(10, ""))
	store(T+30, delta(30, "")) // T+20 is a gap for now

	at60 := T + 60
	if _, _, _, err := dl.profileAtCached(path, db, "classic_zero", &at60); err != nil {
		t.Fatalf("serve T+60: %v", err)
	}

	// A late row lands at T+20, before the entry's ts T+30. Only a full rebuild
	// sees it; extending from T+30 would start after it.
	store(T+20, delta(20, `,"min_dte":9`))

	at120 := T + 120
	cached, _, _, err := dl.profileAtCached(path, db, "classic_zero", &at120)
	if err != nil {
		t.Fatalf("serve T+120: %v", err)
	}
	fresh, _, _, err := profileAt(db, "classic_zero", &at120)
	if err != nil {
		t.Fatalf("uncached T+120: %v", err)
	}
	if !bytes.Equal(cached, fresh) {
		t.Fatalf("cached body differs from profileAt after a pre-entry late row (stale base extended):\n cached=%s\n fresh =%s", cached, fresh)
	}
	if !bytes.Contains(cached, []byte(`"min_dte":9`)) {
		t.Fatalf("cached body lost the pre-entry late row's min_dte: %s", cached)
	}
}

// MGT-030: the replay cache must be byte-identical to the uncached rebuild for
// sampled timestamps in the same keyframe. The fixture's profile rows are the
// live chain, so profileAtCached (extends a cached body) and profileAt (full
// rebuild) must return the same bytes.
func TestProfileCacheByteIdentical(t *testing.T) {
	path := testdataPath("es_spx_2026-12-02_profiles.db")
	db, err := NewDBConnection(path)
	if err != nil {
		t.Fatalf("open fixture: %v (run cmd/mgt-fixtures)", err)
	}
	defer db.Close()

	dl := NewDataLoader(nil, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	et := utils.GetMarketTimezone()
	start := time.Date(2026, 12, 2, 15, 50, 0, 0, et).Unix()
	ep := "classic_zero"

	// Walk ascending so each cached call extends the previous one; compare to a
	// fresh uncached rebuild each step.
	extended := 0
	prevCache := map[profileCacheKey]float64{}
	for i := 0; i < 200; i++ {
		at := float64(start + int64(i))
		cached, _, _, err := dl.profileAtCached(path, db, ep, &at)
		if err != nil {
			t.Fatalf("step %d cached: %v", i, err)
		}
		fresh, _, _, err := profileAt(db, ep, &at)
		if err != nil {
			t.Fatalf("step %d fresh: %v", i, err)
		}
		if !bytes.Equal(cached, fresh) {
			t.Fatalf("step %d (at %.0f) cached body differs from uncached:\n cached=%s\n fresh =%s", i, at, cached, fresh)
		}
		// Count positions where the cache entry advanced: proof the extend path
		// ran, not only full rebuilds.
		k := profileCacheKey{path: path, endpoint: ep}
		if e := dl.profileCache.get(k); e != nil && e.ts > prevCache[k] {
			extended++
			prevCache[k] = e.ts
		}
	}
	if extended == 0 {
		t.Fatal("the replay cache was never populated; the extend path did not run")
	}
}

// MGT-030 timing: a replay in the same keyframe from the cache must average well
// under 5 ms for a two-layer load. The committed fixture is small, so this is a
// floor, not the full appendix benchmark (which runs on the archive copy); it
// still catches a cache that never hits and so costs a full rebuild each time.
func TestProfileCacheReplayFast(t *testing.T) {
	path := testdataPath("es_spx_2026-12-02_profiles.db")
	db, err := NewDBConnection(path)
	if err != nil {
		t.Fatalf("open fixture: %v (run cmd/mgt-fixtures)", err)
	}
	defer db.Close()
	dl := NewDataLoader(nil, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	et := utils.GetMarketTimezone()
	start := time.Date(2026, 12, 2, 15, 50, 0, 0, et).Unix()
	// Baseline: the same two-layer read with no cache. Comparing against it
	// keeps the check about the cache hit, not about how loaded the machine is;
	// an absolute 5 ms floor failed under the race detector on a busy host.
	const n = 200
	baselineBegin := time.Now()
	for i := 0; i < n; i++ {
		at := float64(start + int64(i))
		if _, _, _, err := profileAt(db, "classic_zero", &at); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := profileAt(db, "gamma_zero", &at); err != nil {
			t.Fatal(err)
		}
	}
	baseline := time.Since(baselineBegin) / time.Duration(n)

	// Warm the cache.
	at := float64(start)
	dl.profileAtCached(path, db, "classic_zero", &at)
	dl.profileAtCached(path, db, "gamma_zero", &at)

	begin := time.Now()
	for i := 0; i < n; i++ {
		at := float64(start + int64(i))
		if _, _, _, err := dl.profileAtCached(path, db, "classic_zero", &at); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := dl.profileAtCached(path, db, "gamma_zero", &at); err != nil {
			t.Fatal(err)
		}
	}
	perCall := time.Since(begin) / time.Duration(n)
	if perCall*2 > baseline {
		t.Fatalf("cached two-layer replay = %v per step, uncached = %v; want the cache at least 2x faster", perCall, baseline)
	}
	t.Logf("cached two-layer replay: %v per step (uncached %v)", perCall, baseline)
}
