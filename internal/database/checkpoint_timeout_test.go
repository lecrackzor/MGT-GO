package database

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestCheckpointTimeoutBounds(t *testing.T) {
	cases := []struct {
		name string
		wal  int64
		want time.Duration
	}{
		{"absent WAL", 0, checkpointBaseTimeout},
		{"negative treated as absent", -1, checkpointBaseTimeout},
		{"115 MB WAL adds copy time", 115 << 20, checkpointBaseTimeout + 14*time.Second},
		{"huge WAL capped", 64 << 30, checkpointMaxTimeout},
	}
	for _, tc := range cases {
		if got := checkpointTimeout(tc.wal); got != tc.want {
			t.Errorf("%s: checkpointTimeout(%d) = %v, want %v", tc.name, tc.wal, got, tc.want)
		}
	}
	if checkpointBaseTimeout <= checkpointBusyAllowance {
		t.Fatalf("base timeout %v must exceed busy allowance %v", checkpointBaseTimeout, checkpointBusyAllowance)
	}
}

// A TRUNCATE checkpoint on the writer's own handle waits for the single pooled
// connection to be free when a chunk transaction is in flight. The old fixed 5 s
// context cancelled the wait before a commit that took longer could finish; the
// scaled timeout must survive a hold longer than 5 s and then truncate the WAL.
func TestCheckpointSurvivesWriterHoldingFilePastOldTimeout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hold.db")
	pool := NewConnectionPool(4, time.Minute, time.Hour)
	defer pool.Close()

	db, err := pool.GetConnection(path, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer pool.Release(path, db)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO t (v) VALUES (1)`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO t (v) VALUES (2)`); err != nil {
		tx.Rollback()
		t.Fatalf("insert in tx: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), checkpointTimeout(walFileBytes(path)))
		defer cancel()
		done <- CheckpointWALContext(ctx, db)
	}()

	const hold = 6 * time.Second
	time.Sleep(hold)
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("checkpoint failed after a %v hold: %v", hold, err)
		}
	case <-time.After(checkpointMaxTimeout):
		t.Fatal("checkpoint did not return")
	}
	if size := walFileBytes(path); size != 0 {
		t.Fatalf("WAL still holds %d bytes after checkpoint", size)
	}
}

// CheckpointAll walks every writable handle in the pool (one per ticker during
// a recovery pass) through the bounded worker pool and truncates each WAL.
func TestCheckpointAllTruncatesEveryHandle(t *testing.T) {
	dir := t.TempDir()
	pool := NewConnectionPool(4, time.Minute, time.Hour)
	defer pool.Close()

	for _, name := range []string{"a.db", "b.db", "c.db"} {
		path := filepath.Join(dir, name)
		db, err := pool.GetConnection(path, false)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER)`); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := db.Exec(`INSERT INTO t (v) VALUES (1)`); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	// Every file still has its WAL until the checkpoint runs.
	pool.CheckpointAll()
	for _, name := range []string{"a.db", "b.db", "c.db"} {
		if size := walFileBytes(filepath.Join(dir, name)); size != 0 {
			t.Errorf("%s WAL still holds %d bytes after CheckpointAll", name, size)
		}
	}
}
