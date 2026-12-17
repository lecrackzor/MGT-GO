package database

import (
	"container/list"
	"database/sql"
	"fmt"
	"strings"
	"sync"
)

// MGT-030: a replay cache for the live delta chain. Scrubbing a chart asks for
// profileAt at many nearby instants; each call otherwise re-reads and
// re-decompresses the whole keyframe window and replays every delta. The cache
// keeps the rebuilt body at the last instant served, per (profile file,
// endpoint), and a later request in the same keyframe applies only the newer
// deltas on top. The result goes through the same applyProfileDelta /
// stripProfileMeta path, so it is byte-identical to the uncached rebuild.

const profileCacheCap = 32

type profileCacheKey struct {
	path     string
	endpoint string
}

type profileCoverage struct {
	rows    int64
	bytes   int64
	version int64
	// conn is the pooled *sql.DB whose connection produced version.
	// PRAGMA data_version is connection-local; a reopened handle starts with an
	// unrelated counter that can equal a cached one, so a different handle must
	// force a rebuild.
	conn *sql.DB
}

type profileCacheEntry struct {
	key profileCacheKey
	// ts is the newest ROW timestamp applied to body, not the instant it was
	// requested for. A later request in the same keyframe reads only rows newer
	// than this, so a lagging row that lands inside (ts, at] is still applied.
	ts float64
	// body is the stripped live ladder as of ts.
	body []byte
	// coverage fingerprints endpoint_profile rows for this endpoint with
	// timestamp <= ts at the moment body was built. A late insert or an
	// in-place payload update at or before ts changes it without changing ts,
	// so the entry becomes a stale base and must be rebuilt (D4).
	coverage profileCoverage
	// keyframeTS is the timestamp of the full ladder this body was built from.
	// A request in a different keyframe cannot extend this entry.
	keyframeTS float64
}

type profileCache struct {
	mu  sync.Mutex
	lru *list.List // of *profileCacheEntry, front = most recent
	// byK keeps several snapshots per (file, endpoint) keyed by their row
	// timestamp. Lookbacks ask for successively older instants, so one entry per
	// key thrashed: each older request replaced the newer head and the next
	// lookup rebuilt from scratch. The cap below bounds total entries.
	byK map[profileCacheKey]map[float64]*list.Element
}

func newProfileCache() *profileCache {
	return &profileCache{lru: list.New(), byK: make(map[profileCacheKey]map[float64]*list.Element)}
}

// get returns the newest cached snapshot for key, or nil.
func (c *profileCache) get(key profileCacheKey) *profileCacheEntry {
	return c.getAt(key, nil)
}

// getAt returns the newest cached snapshot for key whose row timestamp is not
// after *at (any snapshot when at is nil). For a lookback at an older instant
// this picks the closest base at or before it instead of the head.
func (c *profileCache) getAt(key profileCacheKey, at *float64) *profileCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	var best *list.Element
	var bestTS float64
	for ts, el := range c.byK[key] {
		if at != nil && ts > *at {
			continue
		}
		if best == nil || ts > bestTS {
			best, bestTS = el, ts
		}
	}
	if best == nil {
		return nil
	}
	c.lru.MoveToFront(best)
	return best.Value.(*profileCacheEntry)
}

func (c *profileCache) put(e *profileCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	inner := c.byK[e.key]
	if inner == nil {
		inner = make(map[float64]*list.Element)
		c.byK[e.key] = inner
	}
	if el, ok := inner[e.ts]; ok {
		el.Value = e
		c.lru.MoveToFront(el)
		return
	}
	el := c.lru.PushFront(e)
	inner[e.ts] = el
	for c.lru.Len() > profileCacheCap {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.lru.Remove(back)
		be := back.Value.(*profileCacheEntry)
		if inn := c.byK[be.key]; inn != nil {
			delete(inn, be.ts)
			if len(inn) == 0 {
				delete(c.byK, be.key)
			}
		}
	}
}

// profileAtCached is profileAt with the MGT-030 replay cache for the live part.
// It mirrors profileAt exactly: the live chain is rebuilt (or extended from the
// cache), then a newer recovered snapshot, if any, wins.
func (dl *DataLoader) profileAtCached(path string, db profileQuery, endpoint string, at *float64) ([]byte, float64, int, error) {
	liveBody, liveTS, chain, err := dl.profileAtLiveCached(path, db, endpoint, at)
	if err != nil {
		return nil, 0, 0, err
	}
	fillBody, fillTS, fillErr := profileFillAt(db, endpoint, at)
	if fillErr != nil {
		return nil, 0, 0, fillErr
	}
	if fillBody != nil && fillTS > liveTS {
		return stripProfileMeta(fillBody), fillTS, 0, nil
	}
	return liveBody, liveTS, chain, nil
}

// profileAtLiveCached extends profileAtLive with the replay cache. When the
// requested instant is at or after a cached instant and lies in the same
// keyframe, only rows in (cachedTS, at] are read and applied; otherwise the
// full (uncached) rebuild runs and its result is cached.
func (dl *DataLoader) profileAtLiveCached(path string, db profileQuery, endpoint string, at *float64) ([]byte, float64, int, error) {
	if dl.profileCache == nil {
		return profileAtLive(db, endpoint, at)
	}
	key := profileCacheKey{path: path, endpoint: endpoint}
	if !isLiveReadAt(at) {
		body, ts, chain, err := profileAtLive(db, endpoint, at)
		return body, ts, chain, err
	}
	if e := dl.profileCache.getAt(key, at); e != nil && *at >= e.ts && *at-e.ts <= profileKeyframeEvery*10 {
		// Try to extend from the cached body by reading only newer rows. The
		// extension is refused when a row landed at or before e.ts since the
		// body was built: a late row would otherwise be skipped and the body
		// would answer with values that never existed (D4).
		fresh, err := dl.entryStillFresh(db, endpoint, e)
		if err != nil {
			return nil, 0, 0, err
		}
		if fresh {
			if body, ts, chain, ok, err := dl.extendLiveFrom(db, endpoint, at, e); err != nil {
				return nil, 0, 0, err
			} else if ok {
				return body, ts, chain, nil
			}
		}
	}
	for attempt := 0; ; attempt++ {
		before, haveBefore := readDataVersion(db)
		body, ts, chain, err := profileAtLive(db, endpoint, at)
		if err != nil {
			return nil, 0, 0, err
		}
		if at != nil && body != nil {
			covered, coverageErr := liveCoverage(db, endpoint, ts)
			if coverageErr != nil {
				covered = profileCoverage{rows: -1} // unknown: force a rebuild next time
			}
			// A writer commit between the ladder query and the coverage query
			// would otherwise store the old body under a fingerprint that
			// already includes the new row/rewrite, poisoning the cache.
			if haveBefore && covered.version >= 0 && covered.version != before {
				if attempt == 0 {
					continue
				}
				covered = profileCoverage{rows: -1, conn: covered.conn}
			}
			dl.cacheLiveRow(key, ts, body, covered)
		}
		return body, ts, chain, nil
	}
}

// entryStillFresh reports whether the cached entry's rowset has not changed at
// or before its ts. A new row beyond e.ts does not disturb the base (the extend
// path reads it); a late insert or in-place payload update at or before e.ts
// does, and forces a rebuild.
//
// SQLite's PRAGMA data_version changes whenever another connection commits to
// the same file, which catches a same-length ladder rewrite. The covered row
// count and payload byte total also catch changes made through the same
// connection (tests) or when data_version is unavailable.
func (dl *DataLoader) entryStillFresh(db profileQuery, endpoint string, e *profileCacheEntry) (bool, error) {
	if e.coverage.rows < 0 {
		return false, nil
	}
	if d, ok := db.(*sql.DB); ok && e.coverage.conn != nil && e.coverage.conn != d {
		return false, nil
	}
	if e.coverage.version >= 0 {
		if version, ok := readDataVersion(db); ok && version != e.coverage.version {
			return false, nil
		}
	}
	var count, bytes int64
	if err := db.QueryRow(`SELECT count(*), COALESCE(SUM(length(payload)), 0) FROM endpoint_profile WHERE endpoint = ? AND timestamp <= ?`, endpoint, e.ts).Scan(&count, &bytes); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return count == e.coverage.rows && bytes == e.coverage.bytes, nil
		}
		return false, err
	}
	return count == e.coverage.rows && bytes == e.coverage.bytes, nil
}

// extendLiveFrom reads rows in (e.ts, at] and applies them on top of e.body. It
// returns ok=false when a new keyframe appeared in that range (so the caller
// must do a full rebuild) or when the read does not line up.
func (dl *DataLoader) extendLiveFrom(db profileQuery, endpoint string, at *float64, e *profileCacheEntry) ([]byte, float64, int, bool, error) {
	if e.ts <= 0 || *at < e.ts {
		return nil, 0, 0, false, nil
	}
	before, haveBefore := readDataVersion(db)
	if haveBefore && e.coverage.version >= 0 && before != e.coverage.version {
		// A commit landed between the freshness check and this read; rebuild.
		return nil, 0, 0, false, nil
	}
	rows, err := db.Query(`SELECT timestamp, payload FROM endpoint_profile WHERE endpoint = ? AND timestamp > ? AND timestamp <= ? ORDER BY timestamp`,
		endpoint, e.ts, *at)
	if err != nil {
		return nil, 0, 0, false, err
	}
	defer rows.Close()
	body := e.body
	lastTS := e.ts
	sawKeyframe := false
	type sample struct {
		ts  float64
		raw []byte
	}
	var items []sample
	for rows.Next() {
		var ts float64
		var payload []byte
		if err := rows.Scan(&ts, &payload); err != nil {
			return nil, 0, 0, false, err
		}
		raw, err := gunzipBytes(payload)
		if err != nil {
			return nil, 0, 0, false, fmt.Errorf("profile %s at %v: %w", endpoint, ts, err)
		}
		items = append(items, sample{ts: ts, raw: raw})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, false, err
	}
	if len(items) == 0 {
		// Nothing newer in the range, but a commit between the version read and
		// this query can have changed rows at or before the cached instant.
		// Re-read the version before serving the cached body.
		if after, ok := readDataVersion(db); haveBefore && ok && after != before {
			return nil, 0, 0, false, nil
		}
		return body, lastTS, 0, true, nil
	}
	for _, item := range items {
		if !isProfileDelta(item.raw) {
			sawKeyframe = true
			break
		}
	}
	if sawKeyframe {
		// A fresh full ladder fell inside the range: the cached body is no longer
		// a valid base. Let the caller rebuild.
		return nil, 0, 0, false, nil
	}
	for _, item := range items {
		next, applyErr := applyProfileDelta(body, item.raw)
		if applyErr != nil {
			return nil, 0, 0, false, fmt.Errorf("profile %s at %v: %w", endpoint, item.ts, applyErr)
		}
		body = next
		lastTS = item.ts
	}
	chain := 0
	if isProfileDelta(items[len(items)-1].raw) {
		chain = profileDeltaChain(items[len(items)-1].raw)
	}
	stripped := stripProfileMeta(body)
	covered, coverageErr := liveCoverage(db, endpoint, lastTS)
	if coverageErr != nil {
		covered = profileCoverage{rows: -1} // unknown: force a rebuild next time
	}
	if haveBefore && covered.version >= 0 && covered.version != before {
		// A commit during the extension means the base/new rows may be
		// inconsistent; let the caller do a full rebuild.
		return nil, 0, 0, false, nil
	}
	dl.cacheLiveRow(profileCacheKey{path: e.key.path, endpoint: endpoint}, lastTS, stripped, covered)
	return stripped, lastTS, chain, true, nil
}

// readDataVersion reads SQLite's connection-local data_version counter.
func readDataVersion(db profileQuery) (int64, bool) {
	var version int64
	if err := db.QueryRow(`PRAGMA data_version`).Scan(&version); err != nil {
		return 0, false
	}
	return version, true
}

// liveCoverage fingerprints the live rows a cached body covers: their count,
// payload byte total, and the connection's data_version.
func liveCoverage(db profileQuery, endpoint string, ts float64) (profileCoverage, error) {
	cov := profileCoverage{rows: -1, version: -1}
	if d, ok := db.(*sql.DB); ok {
		cov.conn = d
	}
	var version int64
	if err := db.QueryRow(`PRAGMA data_version`).Scan(&version); err == nil {
		cov.version = version
	}
	err := db.QueryRow(`SELECT count(*), COALESCE(SUM(length(payload)), 0) FROM endpoint_profile WHERE endpoint = ? AND timestamp <= ?`, endpoint, ts).Scan(&cov.rows, &cov.bytes)
	if err != nil && strings.Contains(err.Error(), "no such table") {
		cov.rows, cov.bytes = 0, 0
		return cov, nil
	}
	if err != nil {
		return profileCoverage{rows: -1, conn: cov.conn}, err
	}
	return cov, nil
}

// cacheLiveRow stores a rebuilt body keyed on the newest row timestamp applied,
// with its coverage fingerprint. A failed fingerprint (rows < 0) is never
// extended, so the error only costs a rebuild.
func (dl *DataLoader) cacheLiveRow(key profileCacheKey, ts float64, body []byte, coverage profileCoverage) {
	if dl.profileCache == nil || body == nil {
		return
	}
	cp := make([]byte, len(body))
	copy(cp, body)
	dl.profileCache.put(&profileCacheEntry{key: key, ts: ts, body: cp, coverage: coverage})
}

// isLiveReadAt is true for a read at a concrete instant (nil means "newest",
// which must always take the live path so it sees new rows).
func isLiveReadAt(at *float64) bool { return at != nil }
