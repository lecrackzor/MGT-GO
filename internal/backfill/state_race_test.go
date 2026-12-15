package backfill

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// save must wait for the cross-process ledger lock; an intraday fill can save
// outside the archive pass lock, so a local-only guard would let two processes
// rename stale snapshots over each other.
func TestSaveWaitsForLedgerLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")
	store := newStateStore(path)
	lock, err := acquireProcessLock(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		store.save()
		close(done)
	}()
	select {
	case <-done:
		lock.Release()
		t.Fatal("save completed while the ledger lock was held")
	case <-time.After(100 * time.Millisecond):
	}
	lock.Release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("save did not finish after the ledger lock was released")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("ledger was not written: %v", err)
	}
}

// Concurrent set() calls must not interleave their marshal/write/rename. Pre-
// fix the write happens outside the lock over one shared path+".tmp", so two
// saves can rename out of order and leave an older, smaller snapshot on disk.
// That is invisible to the race detector (every map access is mutex-guarded);
// it shows up as a ledger that loses entries, so settled tickers are
// re-downloaded. The store must end with all 1600 entries.
func TestStateStoreConcurrentSetDoesNotLoseEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eod-state.json")
	store := newStateStore(path)

	const goroutines = 16
	const perGoroutine = 100

	// A concurrent reader samples the on-disk ledger while the writers save.
	// Under the fix a save holds the lock across marshal, write and rename, so
	// the visible entry count only ever grows. Pre-fix a stale snapshot can be
	// renamed last, so the count goes backwards or the file cannot be parsed.
	var (
		monitorMu  sync.Mutex
		regression string
		maxSeen    int
	)
	note := func(msg string) {
		monitorMu.Lock()
		if regression == "" {
			regression = msg
		}
		monitorMu.Unlock()
	}
	stop := make(chan struct{})
	var monitorWG sync.WaitGroup
	monitorWG.Add(1)
	go func() {
		defer monitorWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if len(raw) == 0 {
				continue
			}
			var loaded stateFile
			if err := json.Unmarshal(raw, &loaded); err != nil {
				note(fmt.Sprintf("torn ledger on disk: %v", err))
				return
			}
			count := 0
			for _, byTicker := range loaded.Dates {
				count += len(byTicker)
			}
			monitorMu.Lock()
			if count > maxSeen {
				maxSeen = count
			} else if count < maxSeen {
				monitorMu.Unlock()
				note(fmt.Sprintf("ledger went backwards: saw %d after %d", count, maxSeen))
				return
			}
			monitorMu.Unlock()
		}
	}()

	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < perGoroutine; i++ {
				ticker := fmt.Sprintf("T%02d-%03d", g, i)
				store.set("2026-11-17", ticker, record{Source: "eod", ArchiveDate: "2026-11-17", At: time.Now()})
			}
		}(g)
	}
	close(start)
	wg.Wait()
	close(stop)
	monitorWG.Wait()

	if regression != "" {
		t.Fatalf("%s", regression)
	}

	reloaded := newStateStore(path)
	entries := 0
	for _, byTicker := range reloaded.data.Dates {
		entries += len(byTicker)
	}
	if entries != goroutines*perGoroutine {
		t.Fatalf("reloaded ledger has %d entries, want %d", entries, goroutines*perGoroutine)
	}
}
