package database

import (
	"container/list"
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

type profileCacheEntry struct {
	key profileCacheKey
	// ts is the newest ROW timestamp applied to body, not the instant it was
	// requested for. A later request in the same keyframe reads only rows newer
	// than this, so a lagging row that lands inside (ts, at] is still applied.
	ts float64
	// body is the stripped live ladder as of ts.
	body []byte
	// rows is the number of endpoint_profile rows for this endpoint with
	// timestamp <= ts at the moment body was built. A late row inserted at or
	// before ts changes this count without changing ts, so the entry becomes a
	// stale base and must be rebuilt rather than extended (D4).
	rows int64
	// keyframeTS is the timestamp of the full ladder this body was built from.
	// A request in a different keyframe cannot extend this entry.
	keyframeTS float64
}

type profileCache struct {
	mu  sync.Mutex
	lru *list.List // of *profileCacheEntry, front = most recent
	byK map[profileCacheKey]*list.Element
}

func newProfileCache() *profileCache {
	return &profileCache{lru: list.New(), byK: make(map[profileCacheKey]*list.Element)}
}

func (c *profileCache) get(key profileCacheKey) *profileCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.byK[key]; ok {
		c.lru.MoveToFront(el)
		return el.Value.(*profileCacheEntry)
	}
	return nil
}

func (c *profileCache) put(e *profileCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.byK[e.key]; ok {
		el.Value = e
		c.lru.MoveToFront(el)
		return
	}
	el := c.lru.PushFront(e)
	c.byK[e.key] = el
	for c.lru.Len() > profileCacheCap {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.lru.Remove(back)
		delete(c.byK, back.Value.(*profileCacheEntry).key)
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
	if fillErr == nil && fillBody != nil && fillTS > liveTS {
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
	if e := dl.profileCache.get(key); e != nil && *at >= e.ts && *at-e.ts <= profileKeyframeEvery*10 {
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
	body, ts, chain, err := profileAtLive(db, endpoint, at)
	if err != nil {
		return nil, 0, 0, err
	}
	if at != nil && body != nil {
		covered, countErr := countRowsUpTo(db, endpoint, ts)
		if countErr != nil {
			covered = -1 // unknown fingerprint: force a rebuild next time
		}
		dl.cacheLiveRow(key, ts, body, covered)
	}
	return body, ts, chain, nil
}

// entryStillFresh reports whether the cached entry's rowset has not changed at
// or before its ts. A new row beyond e.ts does not disturb the base (the extend
// path reads it); a new row at or before e.ts does, and forces a rebuild.
//
// endpoint_profile is WITHOUT ROWID, so max(rowid) is not available; the row
// count of the covered range is the fingerprint instead. A late insert inside
// the range raises it, and since a live row is never deleted or rewritten at an
// instant the base already covers, the count can only grow.
func (dl *DataLoader) entryStillFresh(db profileQuery, endpoint string, e *profileCacheEntry) (bool, error) {
	if e.rows < 0 {
		return false, nil
	}
	var count int64
	if err := db.QueryRow(`SELECT count(*) FROM endpoint_profile WHERE endpoint = ? AND timestamp <= ?`, endpoint, e.ts).Scan(&count); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return count == e.rows, nil
		}
		return false, err
	}
	return count == e.rows, nil
}

// extendLiveFrom reads rows in (e.ts, at] and applies them on top of e.body. It
// returns ok=false when a new keyframe appeared in that range (so the caller
// must do a full rebuild) or when the read does not line up.
func (dl *DataLoader) extendLiveFrom(db profileQuery, endpoint string, at *float64, e *profileCacheEntry) ([]byte, float64, int, bool, error) {
	if e.ts <= 0 || *at < e.ts {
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
		// Nothing newer; the cached body already answers at.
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
	covered, countErr := countRowsUpTo(db, endpoint, lastTS)
	if countErr != nil {
		covered = -1 // unknown fingerprint: force a rebuild next time
	}
	dl.cacheLiveRow(profileCacheKey{path: e.key.path, endpoint: endpoint}, lastTS, stripped, covered)
	return stripped, lastTS, chain, true, nil
}

// countRowsUpTo is the fingerprint of the live rows a cached body covers.
func countRowsUpTo(db profileQuery, endpoint string, ts float64) (int64, error) {
	var count int64
	err := db.QueryRow(`SELECT count(*) FROM endpoint_profile WHERE endpoint = ? AND timestamp <= ?`, endpoint, ts).Scan(&count)
	if err != nil && strings.Contains(err.Error(), "no such table") {
		return 0, nil
	}
	return count, err
}

// cacheLiveRow stores a rebuilt body keyed on the newest row timestamp applied,
// with the covered-row count as its freshness fingerprint. A nil fingerprint
// (rows < 0) is never extended, so a failed count only costs a rebuild.
func (dl *DataLoader) cacheLiveRow(key profileCacheKey, ts float64, body []byte, rows int64) {
	if dl.profileCache == nil || body == nil {
		return
	}
	cp := make([]byte, len(body))
	copy(cp, body)
	dl.profileCache.put(&profileCacheEntry{key: key, ts: ts, body: cp, rows: rows})
}

// isLiveReadAt is true for a read at a concrete instant (nil means "newest",
// which must always take the live path so it sees new rows).
func isLiveReadAt(at *float64) bool { return at != nil }
