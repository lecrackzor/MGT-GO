package database

import "testing"

// Lookbacks ask for successively older instants; the cache must keep more than
// one snapshot per (file, endpoint) and answer each request with the closest
// snapshot at or before it, instead of replacing the head over and over.
func TestProfileCacheKeepsMultipleSnapshotsPerKey(t *testing.T) {
	c := newProfileCache()
	key := profileCacheKey{path: "p", endpoint: "ep"}
	c.put(&profileCacheEntry{key: key, ts: 100})
	c.put(&profileCacheEntry{key: key, ts: 50})
	c.put(&profileCacheEntry{key: key, ts: 75})

	at60 := 60.0
	if e := c.getAt(key, &at60); e == nil || e.ts != 50 {
		t.Fatalf("getAt(60) = %+v, want snapshot ts 50", e)
	}
	at90 := 90.0
	if e := c.getAt(key, &at90); e == nil || e.ts != 75 {
		t.Fatalf("getAt(90) = %+v, want snapshot ts 75", e)
	}
	at200 := 200.0
	if e := c.getAt(key, &at200); e == nil || e.ts != 100 {
		t.Fatalf("getAt(200) = %+v, want newest snapshot ts 100", e)
	}
	if e := c.get(key); e == nil || e.ts != 100 {
		t.Fatalf("get() = %+v, want newest ts 100", e)
	}
}
