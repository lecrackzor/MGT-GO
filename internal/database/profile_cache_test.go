package database

import (
	"bytes"
	"testing"
	"time"

	"market-terminal/internal/utils"
)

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
	// Warm the cache.
	at := float64(start)
	dl.profileAtCached(path, db, "classic_zero", &at)
	dl.profileAtCached(path, db, "gamma_zero", &at)

	const n = 200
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
	if perCall > 5*time.Millisecond {
		t.Fatalf("cached two-layer replay = %v per step, want <= 5ms", perCall)
	}
	t.Logf("cached two-layer replay: %v per step", perCall)
}
