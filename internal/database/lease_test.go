package database

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// GetConnection must count the lease under the same pool lock that picks the
// handle; otherwise Discard can mark it broken between the lookup and the
// increment, handing out a handle already slated for close.
func TestGetConnectionCountsLeaseBeforeReturn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lease.db")
	pool := NewConnectionPool(4, time.Minute, time.Hour)
	defer pool.Close()

	db, err := pool.GetConnection(path, false)
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	pool.mu.RLock()
	pc, ok := pool.connections[path]
	loans := 0
	if ok {
		loans = pc.loans
	}
	pool.mu.RUnlock()
	if !ok || loans != 1 {
		t.Fatalf("after GetConnection loans = %d (found=%v), want 1", loans, ok)
	}
	pool.Release(path, db)
	pool.mu.RLock()
	loans = pool.connections[path].loans
	pool.mu.RUnlock()
	if loans != 0 {
		t.Fatalf("after Release loans = %d, want 0", loans)
	}
}

// Release must be bound to the handle the caller borrowed. A pool entry can be
// replaced under the same path; releasing with a handle the pool no longer
// holds must not decrement the current borrower's lease.
func TestReleaseRequiresMatchingHandle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lease.db")
	pool := NewConnectionPool(4, time.Minute, time.Hour)
	defer pool.Close()

	dbA, err := pool.GetConnection(path, false)
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	other, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open decoy: %v", err)
	}
	defer other.Close()

	pool.Release(path, other)
	pool.mu.RLock()
	loans := pool.connections[path].loans
	pool.mu.RUnlock()
	if loans != 1 {
		t.Fatalf("Release with a foreign handle changed loans to %d, want 1", loans)
	}

	pool.Release(path, dbA)
	pool.mu.RLock()
	loans = pool.connections[path].loans
	pool.mu.RUnlock()
	if loans != 0 {
		t.Fatalf("Release with the borrowed handle left loans = %d, want 0", loans)
	}
}

// A failed idleness ping must never close or delete a handle another holder
// still has leased. It is marked discard-pending so the last Release/Unpin
// closes it; an unleased handle is dropped immediately.
func TestPingFailureHonorsActiveLoan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lease.db")
	pool := NewConnectionPool(4, time.Minute, time.Hour)
	defer pool.Close()

	mk := func() *sql.DB {
		db, err := sql.Open("sqlite", filepath.Join(dir, "closed.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		return db
	}

	held := mk()
	pool.mu.Lock()
	pool.connections[path] = &pooledConnection{db: held, filepath: path, loans: 1}
	pool.mu.Unlock()
	pool.dropFailedPing(path, held)

	pool.mu.RLock()
	pc, ok := pool.connections[path]
	pending := ok && pc.discardPending
	pins, loans := 0, 0
	if ok {
		pins, loans = pc.pins, pc.loans
	}
	pool.mu.RUnlock()
	if !ok || !pending {
		t.Fatalf("leased handle was not kept as discard-pending (found=%v pending=%v)", ok, pending)
	}
	if pins != 0 || loans != 1 {
		t.Fatalf("holder counts changed: pins=%d loans=%d, want 0/1", pins, loans)
	}

	idle := mk()
	pool.mu.Lock()
	pool.connections[path] = &pooledConnection{db: idle, filepath: path}
	pool.mu.Unlock()
	pool.dropFailedPing(path, idle)
	pool.mu.RLock()
	_, stillThere := pool.connections[path]
	pool.mu.RUnlock()
	if stillThere {
		t.Fatal("unleased handle survived a failed ping")
	}
}

// A handle marked discard-pending must not be pinned back into use by a caller
// that got its lease just before the discard; the pin fails loudly and the
// caller retries with a fresh checkout.
func TestPinRefusesDiscardPendingHandle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pin.db")
	pool := NewConnectionPool(4, time.Minute, time.Hour)
	defer pool.Close()

	db, err := pool.GetConnection(path, false)
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	pool.Discard(path)
	if pinned := pool.Pin(path); pinned != nil {
		t.Fatal("Pin resurrected a discard-pending handle")
	}
	pool.Release(path, db)
	pool.mu.RLock()
	_, stillThere := pool.connections[path]
	pool.mu.RUnlock()
	if stillThere {
		t.Fatal("discarded handle was not closed on the last release")
	}
}
