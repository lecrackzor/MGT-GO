package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Pure Go SQLite driver - full memory visibility
)

// ImmutableDSN builds a strictly read-only SQLite URI that never writes and
// never creates anything.
//
// Two options matter here:
//   - mode=ro refuses to create a file. Without it a missing path becomes a
//     0-byte database, which turns a typo or a race into silent data loss (A4).
//   - immutable=1 skips the lock files and takes no write lock, so the file is
//     safe to open on a read-only volume and every write is refused.
//
// A live WAL is not readable through this DSN: immutable=1 ignores the -wal
// file, so an uncheckpointed session reads short by the rows still in WAL (A4).
// That is documented, not fixed: reading the WAL would require taking a lock on
// a file the audit must never touch. A caller that needs the full live file
// opens it through the write path, which checkpoints.
//
// The path is percent-encoded (% first, so a literal %41 in a filename is not
// decoded into 'A') (A5). A Windows drive-letter path becomes file:///C:/... so
// "C:" is not read as a URI authority.
func sqliteURIPath(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		// C:/dir/x.db -> /C:/dir/x.db so the URI authority is not "C:".
		p = "/" + p
	}
	// Escape characters that would end or change the path inside a URI. % must
	// be escaped first: doing it after the others would double-encode them.
	p = strings.ReplaceAll(p, "%", "%25")
	p = strings.ReplaceAll(p, " ", "%20")
	p = strings.ReplaceAll(p, "?", "%3F")
	p = strings.ReplaceAll(p, "#", "%23")
	return "file://" + p
}

func ImmutableDSN(path string) string {
	return SQLiteURI(path) + "?mode=ro&immutable=1"
}

// ReadOnlyExistingDSN reads a checkpointed database without write access. A
// WAL-mode file needs a writable -shm sidecar when opened mode=ro, so use
// immutable only when there are no live WAL frames to read.
func ReadOnlyExistingDSN(path string) string {
	resolved := resolveDBPath(path)
	if info, err := os.Stat(resolved + "-wal"); err == nil && info.Size() > 0 {
		return ReadOnlyDSN(resolved)
	}
	return ImmutableDSN(resolved)
}

// resolveDBPath follows symlinks before sidecar checks. SQLite creates -wal
// and -shm beside the target file, not beside a symlink pointing at it.
func resolveDBPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

// SQLiteURI returns an absolute percent-encoded SQLite file URI. Every open
// that takes a user-controlled path should use a URI helper so '#', '?' and
// '%' in a directory name are not parsed as URI syntax.
func SQLiteURI(path string) string {
	if !filepath.IsAbs(path) {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	return sqliteURIPath(path)
}

// ReadOnlyDSN opens an existing SQLite file without creating or writing it.
func ReadOnlyDSN(path string) string {
	return SQLiteURI(path) + "?mode=ro"
}

// ReadOnlyBusyDSN is ReadOnlyDSN plus a 10 s busy timeout, for ad-hoc readers
// that bypass the pool and can race a writer's schema change or checkpoint.
func ReadOnlyBusyDSN(path string) string {
	return ReadOnlyDSN(path) + "&_pragma=busy_timeout(10000)"
}

// WritableDSN opens a SQLite file for the app's write path: immediate write
// transactions and a busy handler on every pooled connection.
func WritableDSN(path string) string {
	return SQLiteURI(path) + "?_txlock=immediate&_pragma=busy_timeout(10000)"
}

// NewDBConnection opens path as a strictly read-only, immutable database. Any
// write returns "attempt to write a readonly database". A missing path is an
// error and is never created (A4): the existence check plus mode=ro in the DSN
// means a typo or a race leaves no empty .db behind. Callers close the *sql.DB.
// This is the connection every read-only tool and audit uses.
func NewDBConnection(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open read-only %s: %w", path, err)
	}
	resolved := resolveDBPath(path)
	if info, err := os.Stat(resolved + "-wal"); err == nil && info.Size() > 0 {
		return nil, fmt.Errorf("open read-only %s: live WAL sidecar (%d bytes); checkpoint it or audit a copy", path, info.Size())
	}
	// A hot rollback journal means a crashed writer left uncommitted changes
	// that only SQLite's recovery can undo; immutable=1 would read them raw.
	if info, err := os.Stat(resolved + "-journal"); err == nil && info.Size() > 0 {
		return nil, fmt.Errorf("open read-only %s: hot rollback journal (%d bytes); let SQLite recover it or audit a copy", path, info.Size())
	}
	db, err := sql.Open("sqlite", ImmutableDSN(resolved))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// ConnectionPool manages database connections with idle timeout
type ConnectionPool struct {
	mu              sync.RWMutex
	connections     map[string]*pooledConnection
	maxSize         int
	idleTimeout     time.Duration
	cleanupInterval time.Duration
	cleanupTimer    *time.Timer
	stopCleanup     chan struct{}
	closed          bool
	closeOnce       sync.Once

	// openGates serializes opening one file, so two callers never run
	// configureConnection on the same path at once. Guarded by mu.
	openGates map[string]*openGate
}

// openGate is a per-path mutex with a waiter count, so the gate can be dropped
// from the pool once the last opener finishes and the pool does not accumulate
// one lock per file ever opened.
type openGate struct {
	mu   sync.Mutex
	refs int
}

type pooledConnection struct {
	db       *sql.DB
	lastUsed time.Time
	filepath string
	readOnly bool
	// pins is the number of live holders (a FillLadderSession) that keep the
	// handle across an idle timeout. cleanupIdleConnections skips a pinned
	// entry: the holder never re-enters GetConnection, so lastUsed cannot be
	// refreshed and the reaper would otherwise close a handle still being used.
	pins  int
	loans int
	// discardPending records that an error path asked to discard this handle
	// while it was pinned. Closing it immediately would make the holder's next
	// chunk fail through no fault of its own, so the close happens on the last
	// Unpin instead.
	discardPending bool
}

// NewConnectionPool creates a new connection pool.
// maxSize is stored and not enforced. A pooled handle may still be inside a
// query, and closing it to honor the cap would fail that query. Idle files
// already close after idleTimeout.
func NewConnectionPool(maxSize int, idleTimeout, cleanupInterval time.Duration) *ConnectionPool {
	pool := &ConnectionPool{
		connections:     make(map[string]*pooledConnection),
		maxSize:         maxSize,
		idleTimeout:     idleTimeout,
		cleanupInterval: cleanupInterval,
		stopCleanup:     make(chan struct{}),
		openGates:       make(map[string]*openGate),
	}

	// Start periodic cleanup
	pool.startCleanup()

	return pool
}

// GetConnection gets or creates a database connection.
// The pool lock is not held across Ping or open. One slow file must not
// block every other file. The lock is taken again only to publish the handle.
// GetConnection gets or creates a database connection and leases it to the
// caller. The lease is counted under the same pool lock that hands the handle
// out (getConnection), so a concurrent Discard or replacement can never mark
// the handle broken or swap it between lookup and lease.
func (p *ConnectionPool) GetConnection(filepath string, readOnly bool) (*sql.DB, error) {
	return p.getConnection(filepath, readOnly)
}

// Release ends one borrow of db started by GetConnection. A discarded handle is
// closed only when no borrower or session pin still uses it.
//
// db is the handle the caller borrowed, not just the path: the pool can
// replace the entry at the same path, and decrementing whichever connection
// currently occupies the path would steal another borrower's lease.
func (p *ConnectionPool) Release(filepath string, db *sql.DB) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pc, ok := p.connections[filepath]
	if !ok || pc.db != db {
		return
	}
	if pc.loans > 0 {
		pc.loans--
	}
	pc.lastUsed = time.Now()
	if pc.loans == 0 && pc.pins == 0 && pc.discardPending {
		pc.db.Close()
		delete(p.connections, filepath)
	}
}

func (p *ConnectionPool) getConnection(filepath string, readOnly bool) (*sql.DB, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("database pool is closed")
	}
	if pc, exists := p.connections[filepath]; exists {
		if pc.discardPending {
			// Never hand out a handle whose transaction may be open/broken.
			if pc.pins > 0 || pc.loans > 0 {
				p.mu.Unlock()
				return nil, fmt.Errorf("connection for %s is being discarded", filepath)
			}
			delete(p.connections, filepath)
			p.mu.Unlock()
			pc.db.Close()
		} else if pc.pins > 0 || pc.loans > 0 || time.Since(pc.lastUsed) < 30*time.Second {
			// A connection used in the last 30 seconds, or one another holder
			// is still using, is reused without a ping. Pinging an in-use
			// handle would wait on the single pooled connection and can
			// outlive its holder; Discard removes a broken handle on failure.
			pc.lastUsed = time.Now()
			pc.loans++
			db := pc.db
			p.mu.Unlock()
			return db, nil
		} else {
			db := pc.db
			p.mu.Unlock()

			if err := db.Ping(); err == nil {
				p.mu.Lock()
				if cur, ok := p.connections[filepath]; ok && cur.db == db && !cur.discardPending {
					cur.lastUsed = time.Now()
					cur.loans++
					p.mu.Unlock()
					return db, nil
				}
				p.mu.Unlock()
			} else {
				p.dropFailedPing(filepath, db)
			}
		}
	} else {
		p.mu.Unlock()
	}

	// Serialize the open for this path. Without this gate, two callers that
	// both miss the map above (the handle is published only after opening, so
	// the window between the miss and the publish is wide) open the same file
	// at once and each runs configureConnection's PRAGMA journal_mode=WAL on
	// it. Switching a fresh file to WAL takes a write lock; the second open
	// then fails SQLITE_BUSY. The gate makes "one file never has competing
	// write handles" true for the open itself, which is where the comment
	// below always claimed it held.
	gate := p.acquireOpenGate(filepath)
	defer p.releaseOpenGate(filepath, gate)

	// A concurrent opener may have published the handle while this caller
	// waited for the gate; reuse it instead of opening a second one.
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("database pool is closed")
	}
	if cur, ok := p.connections[filepath]; ok && !cur.discardPending {
		cur.lastUsed = time.Now()
		cur.loans++
		db := cur.db
		p.mu.Unlock()
		return db, nil
	}
	p.mu.Unlock()

	db, err := p.openConnection(filepath, readOnly)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		db.Close()
		return nil, fmt.Errorf("database pool is closed")
	}
	if cur, ok := p.connections[filepath]; ok {
		if cur.discardPending {
			p.mu.Unlock()
			db.Close()
			return nil, fmt.Errorf("connection for %s is being discarded", filepath)
		}
		cur.lastUsed = time.Now()
		cur.loans++
		keep := cur.db
		p.mu.Unlock()
		db.Close()
		return keep, nil
	}
	p.connections[filepath] = &pooledConnection{
		db:       db,
		lastUsed: time.Now(),
		filepath: filepath,
		readOnly: readOnly,
		loans:    1,
	}
	p.mu.Unlock()
	return db, nil
}

// dropFailedPing drops db from the pool after a failed idleness ping. If a
// holder took the handle while the ping was in flight (pins or loans > 0) the
// handle must not be closed underneath them: it is marked discard-pending and
// the last Release/Unpin closes it.
func (p *ConnectionPool) dropFailedPing(filepath string, db *sql.DB) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur, ok := p.connections[filepath]
	if !ok || cur.db != db {
		return
	}
	if cur.pins > 0 || cur.loans > 0 {
		cur.discardPending = true
		return
	}
	delete(p.connections, filepath)
	db.Close()
}

// acquireOpenGate returns the per-path gate held until releaseOpenGate. The
// gate is ref-counted under the pool lock so it is dropped once no opener is
// waiting, and the pool does not keep one mutex per file ever opened.
func (p *ConnectionPool) acquireOpenGate(path string) *openGate {
	p.mu.Lock()
	g := p.openGates[path]
	if g == nil {
		g = &openGate{}
		p.openGates[path] = g
	}
	g.refs++
	p.mu.Unlock()
	g.mu.Lock()
	return g
}

func (p *ConnectionPool) releaseOpenGate(path string, g *openGate) {
	g.mu.Unlock()
	p.mu.Lock()
	g.refs--
	if g.refs == 0 {
		delete(p.openGates, path)
	}
	p.mu.Unlock()
}

// openConnection opens one file outside the pool lock.
func (p *ConnectionPool) openConnection(filepath string, readOnly bool) (*sql.DB, error) {
	var db *sql.DB
	var err error

	if readOnly {
		db, err = sql.Open("sqlite", ReadOnlyDSN(filepath))
	} else {
		// _txlock=immediate takes the write lock at BEGIN. A deferred transaction
		// that reads before it writes cannot use the busy handler on upgrade:
		// SQLite returns SQLITE_BUSY at once because its snapshot is stale. The
		// profile flush reads the last ladder and then inserts, so it hit that
		// path and dropped whole samples while another handle held the lock.
		// _pragma repeats busy_timeout on every physical connection the driver
		// opens, not only the one the settings below happen to land on.
		db, err = sql.Open("sqlite", WritableDSN(filepath))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Single underlying connection per file. This guarantees:
	// 1. PRAGMAs set in configureConnection apply to ALL statements (SQLite
	//    pragmas are per-connection; with multiple pooled conns only the
	//    first one would be configured)
	// 2. One file never has competing write handles (prevents SQLITE_BUSY)
	db.SetMaxOpenConns(1)

	if err := p.configureConnection(db, readOnly); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to configure connection: %w", err)
	}
	return db, nil
}

// configureConnection sets SQLite PRAGMA options
func (p *ConnectionPool) configureConnection(db *sql.DB, readOnly bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// A read-only handle cannot change journal mode and a DELETE-mode archive
	// would fail with "attempt to write a readonly database". Only writers set WAL.
	if !readOnly {
		_, err = conn.ExecContext(ctx, "PRAGMA journal_mode=WAL")
		if err != nil {
			return err
		}
	}

	_, err = conn.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
	if err != nil {
		return err
	}

	// Cache size: -20000 = 20MB (matches Python optimized version)
	// Negative value = KB, so -20000 = 20MB
	_, err = conn.ExecContext(ctx, "PRAGMA cache_size=-20000")
	if err != nil {
		return err
	}

	_, err = conn.ExecContext(ctx, "PRAGMA temp_store=MEMORY")
	if err != nil {
		return err
	}

	// Wait up to 10s for locks instead of failing immediately with SQLITE_BUSY.
	// Applies to both readers and writers - checkpoints and commits from other
	// handles (e.g. loader vs writer pools) briefly lock the same WAL files.
	_, err = conn.ExecContext(ctx, "PRAGMA busy_timeout=10000")
	if err != nil {
		return err
	}

	// Memory-mapped I/O: 256MB (matches Python optimized version from CHANGELOG)
	// This improves performance for large database files
	_, err = conn.ExecContext(ctx, "PRAGMA mmap_size=268435456") // 256MB
	if err != nil {
		// Ignore if not supported
	}

	if readOnly {
		// Read-only specific settings
		_, err = conn.ExecContext(ctx, "PRAGMA query_only=1")
		if err != nil {
			return err
		}
	} else {
		// Write connection settings
		// Page size (only affects new databases)
		_, err = conn.ExecContext(ctx, "PRAGMA page_size=8192")
		if err != nil {
			// Ignore if database already exists
		}
	}

	return nil
}

// startCleanup starts periodic cleanup of idle connections
func (p *ConnectionPool) startCleanup() {
	p.cleanupTimer = time.NewTimer(p.cleanupInterval)
	go func() {
		for {
			select {
			case <-p.cleanupTimer.C:
				p.cleanupIdleConnections()
				p.cleanupTimer.Reset(p.cleanupInterval)
			case <-p.stopCleanup:
				return
			}
		}
	}()
}

// cleanupIdleConnections closes connections that have been idle too long.
// A pinned connection is skipped: a live session holds that handle for its whole
// life and never calls GetConnection again, so its lastUsed would otherwise age
// past the timeout and the reaper would close a handle still in use.
func (p *ConnectionPool) cleanupIdleConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	for filepath, pc := range p.connections {
		if pc.pins > 0 || pc.loans > 0 {
			continue
		}
		if now.Sub(pc.lastUsed) > p.idleTimeout {
			pc.db.Close()
			delete(p.connections, filepath)
		}
	}
}

// Pin marks the connection for path as held for the caller's lifetime, so the
// idle reaper will not close it. It returns the handle. A caller must Unpin when
// it is done. The handle must currently be pooled; a missing entry is a bug in
// the caller (it holds a *sql.DB GetConnection returned) and returns nil, so the
// session fails loudly rather than holding a handle the pool will reap.
func (p *ConnectionPool) Pin(path string) *sql.DB {
	p.mu.Lock()
	defer p.mu.Unlock()
	pc, ok := p.connections[path]
	if !ok || pc.discardPending {
		// Never resurrect a handle an error path already slated for close; the
		// caller sees nil and retries with a fresh checkout.
		return nil
	}
	pc.pins++
	pc.lastUsed = time.Now()
	return pc.db
}

// Unpin releases one Pin on path. The connection becomes reapable again on the
// next cleanup pass; it is not closed here because other holders may still use it.
func (p *ConnectionPool) Unpin(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pc, ok := p.connections[path]; ok && pc.pins > 0 {
		pc.pins--
		pc.lastUsed = time.Now()
		if pc.pins == 0 && pc.loans == 0 && pc.discardPending {
			// A failed COMMIT may have left a transaction open on this handle;
			// close it now that no holder is using it.
			pc.db.Close()
			delete(p.connections, path)
		}
	}
}

// CheckpointWAL runs a TRUNCATE checkpoint and verifies SQLite actually
// finished it. The pragma returns (busy, log, checkpointed) and can report
// busy=0 while a reader still blocks truncation, so an ignored error/result
// would leave committed rows in a sidecar that immutable readers cannot see.
func CheckpointWAL(db *sql.DB) error {
	return CheckpointWALContext(context.Background(), db)
}

// checkpointQuerier is satisfied by both *sql.DB and *sql.Conn.
type checkpointQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

func CheckpointWALContext(ctx context.Context, q checkpointQuerier) error {
	var busy, logFrames, checkpointed int
	if err := q.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("wal checkpoint: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("wal checkpoint busy: %d reader(s) still hold the file", busy)
	}
	if checkpointed != logFrames {
		return fmt.Errorf("wal checkpoint incomplete: %d/%d frames", checkpointed, logFrames)
	}
	return nil
}

// A checkpoint's wait is dominated by the writer that currently holds the
// file, not by the bytes in the WAL. Measured on the research NVMe
// (2026-12-15): TRUNCATE of a 115 MB WAL with no contention takes 0.12 s, while
// one blocked by a writer holding the file for 8 s waits the full 8 s and then
// succeeds. WritableDSN sets busy_timeout(10000), so a shorter context can
// never finish a checkpoint that has to wait out a chunk commit — which is
// exactly the "context deadline exceeded" burst a recovery pass produced.
const (
	// checkpointBusyAllowance matches busy_timeout in WritableDSN.
	checkpointBusyAllowance = 10 * time.Second
	// checkpointBaseTimeout is the busy allowance plus a margin for the commit
	// that is in flight when the wait starts.
	checkpointBaseTimeout = 15 * time.Second
	// checkpointCopyRate prices the WAL copy at a deliberately slow 8 MB/s.
	// The measurement above is ~1 GB/s, so this is only protection against a
	// stalled disk, not the normal path.
	checkpointCopyRate = 8 << 20
	// checkpointMaxTimeout bounds a single file so one pathological checkpoint
	// cannot hold the cycle open indefinitely.
	checkpointMaxTimeout = 60 * time.Second
	// checkpointWorkers is the number of files checkpointed at once. A recovery
	// pass opens one writable handle per ticker (59 on 2026-12-15); running them
	// serially multiplies the per-file wait by that count.
	checkpointWorkers = 4
)

// checkpointTimeout budgets one file's TRUNCATE checkpoint.
func checkpointTimeout(walBytes int64) time.Duration {
	if walBytes < 0 {
		walBytes = 0
	}
	d := checkpointBaseTimeout + time.Duration(walBytes/checkpointCopyRate)*time.Second
	if d > checkpointMaxTimeout {
		d = checkpointMaxTimeout
	}
	return d
}

// walFileBytes reports the size of path's WAL sidecar, or 0 when it is absent.
func walFileBytes(path string) int64 {
	info, err := os.Stat(path + "-wal")
	if err != nil {
		return 0
	}
	return info.Size()
}

// CheckpointAll runs a verified TRUNCATE WAL checkpoint on all open
// connections. Called periodically by the writer's background flusher (and on
// Close) to keep WAL files from growing unbounded.
func (p *ConnectionPool) CheckpointAll() {
	type target struct {
		path string
		db   *sql.DB
	}
	// Snapshot writable handles under lock, checkpoint outside it. A read-only
	// handle cannot checkpoint; asking it to just returns a disk I/O error.
	p.mu.RLock()
	targets := make([]target, 0, len(p.connections))
	for _, pc := range p.connections {
		if !pc.readOnly {
			targets = append(targets, target{path: pc.filepath, db: pc.db})
		}
	}
	p.mu.RUnlock()
	if len(targets) == 0 {
		return
	}

	workers := checkpointWorkers
	if workers > len(targets) {
		workers = len(targets)
	}
	jobs := make(chan target)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				ctx, cancel := context.WithTimeout(context.Background(), checkpointTimeout(walFileBytes(t.path)))
				if err := CheckpointWALContext(ctx, t.db); err != nil {
					log.Printf("[database] WAL checkpoint failed: %v", err)
				}
				cancel()
			}
		}()
	}
	for _, t := range targets {
		jobs <- t
	}
	close(jobs)
	wg.Wait()
}

// Close closes all connections and stops cleanup
// Ensures WAL checkpoint is performed before closing to clean up .db-wal and .db-shm files
func (p *ConnectionPool) Close() error {
	var err error
	p.closeOnce.Do(func() { err = p.closeConnections() })
	return err
}

// closeConnections does the one-time shutdown behind Close.
func (p *ConnectionPool) closeConnections() (errs error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true

	// Stop cleanup goroutine
	close(p.stopCleanup)
	if p.cleanupTimer != nil {
		p.cleanupTimer.Stop()
	}

	// Checkpoint WAL and close all connections
	// This ensures WAL data is merged into main DB and WAL/SHM files are deleted
	for _, pc := range p.connections {
		if !pc.readOnly {
			// Perform WAL checkpoint before closing. This merges WAL data into
			// the main DB and deletes .db-wal and .db-shm files.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			conn, err := pc.db.Conn(ctx)
			if err == nil {
				// optimize refreshes the query planner's statistics before the
				// last checkpoint, so the next session starts with a good plan.
				_, _ = conn.ExecContext(ctx, "PRAGMA optimize")
				if err := CheckpointWALContext(ctx, conn); err != nil {
					// The caller must see the failure: rows can still be stranded
					// in the WAL and invisible to immutable audit tools.
					errs = errors.Join(errs, fmt.Errorf("shutdown WAL checkpoint %s: %w", pc.filepath, err))
				}
				if err := conn.Close(); err != nil {
					errs = errors.Join(errs, fmt.Errorf("close shutdown connection %s: %w", pc.filepath, err))
				}
			} else {
				errs = errors.Join(errs, fmt.Errorf("open shutdown connection %s: %w", pc.filepath, err))
			}
			cancel()
		}
		// Close the database connection
		if err := pc.db.Close(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("close %s: %w", pc.filepath, err))
		}
	}

	// Clear connections map
	p.connections = make(map[string]*pooledConnection)

	return errs
}

// Discard closes and forgets the connection for a file so the next checkout opens a new one.
func (p *ConnectionPool) Discard(filepath string) {
	if p == nil || filepath == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if pc, ok := p.connections[filepath]; ok {
		if pc.pins > 0 || pc.loans > 0 {
			// A live session pinned the handle, or another caller is mid-query.
			// Close it on the last Release/Unpin instead of invalidating it now.
			pc.discardPending = true
			return
		}
		pc.db.Close()
		delete(p.connections, filepath)
	}
}

// Size returns current pool size
func (p *ConnectionPool) Size() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.connections)
}
