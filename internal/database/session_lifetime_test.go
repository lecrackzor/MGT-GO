package database

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// fillSessionFixture opens a DataWriter and an SPX fill session for one day,
// returning the session and the pool path its handle is stored under. The
// reaper tests below need to reach that pooled entry to age it.
func fillSessionFixture(t *testing.T) (*DataWriter, *FillLadderSession, string, float64) {
	t.Helper()
	settings := &config.Settings{DataDirectory: filepath.Join(t.TempDir(), "Tickers"), CollectAllEndpoints: true}
	dw := NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })

	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 10, 0, 0, 0, et)
	base := float64(time.Date(2026, 11, 17, 9, 30, 0, 0, et).Unix())

	session, err := dw.OpenFillLadderSession("SPX", date, 200, 0)
	if err != nil {
		t.Fatalf("open fill session: %v", err)
	}
	path := ProfileDBPath(dw.getDBPath("SPX", date))
	return dw, session, path, base
}

// staleAndRunReaper ages the pooled handle for path past the idle timeout and
// runs the pool's real cleanup pass, which is what the 5 s cleanup goroutine
// calls. This is the seam that stands in for a 180 s sleep: it drives the exact
// production reaper against a handle the session still holds.
func staleAndRunReaper(t *testing.T, dw *DataWriter, path string) {
	t.Helper()
	dw.pool.mu.Lock()
	pc := dw.pool.connections[path]
	if pc == nil {
		dw.pool.mu.Unlock()
		t.Fatalf("session handle for %s is not in the pool", path)
	}
	pc.lastUsed = time.Now().Add(-2 * time.Duration(config.DBConnectionIdleTimeoutSec) * time.Second)
	dw.pool.mu.Unlock()
	dw.pool.cleanupIdleConnections()
}

// A fill session holds its pooled *sql.DB for the whole archive parse. If the
// idle reaper closes that handle while the parse is still running (a slow day),
// the next checkpoint — which commits and reopens the transaction — hits
// "sql: database is closed" and the whole ticker-day is lost. This is the exact
// failure recorded from the 16-ticker benchmark (C_after1).
func TestFillSessionSurvivesIdleCleanup(t *testing.T) {
	dw, session, path, base := fillSessionFixture(t)

	if _, err := session.WriteChunk([]LadderFill{{
		Timestamp: base,
		Endpoint:  "classic_zero",
		Payload:   []byte(`{"strikes":[[6000,1,0,[1,2,3,4,5]]]}`),
	}}); err != nil {
		t.Fatalf("first chunk: %v", err)
	}

	staleAndRunReaper(t, dw, path)

	if err := session.checkpoint(); err != nil {
		t.Fatalf("checkpoint after the idle reaper ran on the held handle: %v", err)
	}
	if _, err := session.Commit(); err != nil {
		t.Fatalf("commit after idle cleanup: %v", err)
	}

	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open for read: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM endpoint_profile_fill2`).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != 1 {
		t.Fatalf("rows after recovery = %d, want 1", n)
	}
}

// Closing a session must release whatever it pinned on the pool, so the handle
// is reapable again and the pool does not leak a permanently-pinned entry.
// Rolled back (Close) and committed sessions both release, and a second Close
// after Commit must not double-unpin (which would underflow the count).
func TestFillSessionReleasesPin(t *testing.T) {
	newChunk := func(base float64) []LadderFill {
		return []LadderFill{{
			Timestamp: base,
			Endpoint:  "classic_zero",
			Payload:   []byte(`{"strikes":[[6000,1,0,[1,2,3,4,5]]]}`),
		}}
	}
	pinsFor := func(dw *DataWriter, path string) int {
		dw.pool.mu.RLock()
		defer dw.pool.mu.RUnlock()
		if pc := dw.pool.connections[path]; pc != nil {
			return pc.pins
		}
		return -1
	}

	t.Run("rollback", func(t *testing.T) {
		dw, session, path, base := fillSessionFixture(t)
		if _, err := session.WriteChunk(newChunk(base)); err != nil {
			t.Fatalf("chunk: %v", err)
		}
		if got := pinsFor(dw, path); got != 1 {
			t.Fatalf("pins while open = %d, want 1", got)
		}
		session.Close()
		if got := pinsFor(dw, path); got != 0 {
			t.Fatalf("pins after rollback = %d, want 0", got)
		}
	})

	t.Run("commit", func(t *testing.T) {
		dw, session, path, base := fillSessionFixture(t)
		if _, err := session.WriteChunk(newChunk(base)); err != nil {
			t.Fatalf("chunk: %v", err)
		}
		if _, err := session.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		if got := pinsFor(dw, path); got != 0 {
			t.Fatalf("pins after commit = %d, want 0", got)
		}
		// A deferred Close after a successful Commit is the manager's pattern;
		// it must be a no-op, not a second Unpin that drives pins negative.
		session.Close()
		if got := pinsFor(dw, path); got != 0 {
			t.Fatalf("pins after double release = %d, want 0", got)
		}
	})
}
