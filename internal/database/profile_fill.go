package database

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"market-terminal/internal/config"
)

// endpoint_profile_fill holds the ladders recovered by v1.3.0 as full
// snapshots. It stays readable exactly as that build wrote it, and revamp
// mirrors one full ladder into it per recovered chain so a rollback reads a
// correct (if sparser) ladder instead of a delta it would serve as a full one.
//
// endpoint_profile_fill2 is revamp's own fill store. It keeps the delta chains
// (a full ladder every profileFillKeyframeEvery rows) and tags every row with
// the batch that wrote it, so an intraday fill and an EOD fill of the same day
// never mix their deltas when read back. v1.3.0 does not know this table, so
// after a rollback it sees no fill rather than a corrupt one.

// fillChainRow is one stored fill payload while a chain is rebuilt.
type fillChainRow struct {
	ts  float64
	raw []byte
}

// ensureProfileFillTable creates the v1.3.0-compatible full-snapshot table.
func ensureProfileFillTable(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS endpoint_profile_fill (
			timestamp REAL NOT NULL,
			endpoint TEXT NOT NULL,
			payload BLOB NOT NULL,
			PRIMARY KEY (timestamp, endpoint)
		) WITHOUT ROWID
	`); err != nil {
		return err
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_endpoint_profile_fill_ep_ts ON endpoint_profile_fill(endpoint, timestamp)`)
	return err
}

func ensureProfileFill2Table(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS endpoint_profile_fill2 (
			timestamp REAL NOT NULL,
			endpoint TEXT NOT NULL,
			chain INTEGER NOT NULL,
			payload BLOB NOT NULL,
			PRIMARY KEY (timestamp, endpoint)
		) WITHOUT ROWID
	`); err != nil {
		return err
	}
	// The read path asks for one endpoint + chain, newest first, and also probes
	// the newest timestamp for one endpoint. The primary key starts with
	// timestamp, so both probes would otherwise walk the whole table.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_endpoint_profile_fill2_ep_chain_ts ON endpoint_profile_fill2(endpoint, chain, timestamp)`); err != nil {
		return err
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_endpoint_profile_fill2_ep_ts ON endpoint_profile_fill2(endpoint, timestamp)`)
	return err
}

// profileFillAt returns the recovered snapshot for an endpoint at or before at
// (nil means the newest one), rebuilt from its chain. It reads revamp's tagged
// chains first and falls back to the v1.3.0 full-snapshot table. A file without
// either table answers nil.
func profileFillAt(db profileQuery, endpoint string, at *float64) ([]byte, float64, error) {
	body, ts, found, err := profileFill2At(db, endpoint, at)
	if err == nil && found {
		return body, ts, nil
	}
	// If a tagged chain is corrupt, the legacy mirror still holds full ladders
	// at the chain keyframes. Try that before failing the profile read; if it
	// has nothing, surface the original error instead of hiding it.
	legacyBody, legacyTS, legacyErr := profileFillLegacyAt(db, endpoint, at)
	if legacyErr == nil && legacyBody != nil {
		return legacyBody, legacyTS, nil
	}
	if err != nil {
		return nil, 0, err
	}
	return legacyBody, legacyTS, legacyErr
}

// profileFill2At rebuilds one endpoint from the chain that owns the newest fill
// at or before at. Filtering by chain is what keeps an intraday batch and an EOD
// batch from applying each other's deltas (M4).
func profileFill2At(db profileQuery, endpoint string, at *float64) ([]byte, float64, bool, error) {
	probe := `SELECT timestamp, chain FROM endpoint_profile_fill2 WHERE endpoint = ?`
	probeArgs := []interface{}{endpoint}
	if at != nil {
		probe += ` AND timestamp <= ?`
		probeArgs = append(probeArgs, *at)
	}
	probe += ` ORDER BY timestamp DESC LIMIT 1`

	var newestTS float64
	var chain int64
	err := db.QueryRow(probe, probeArgs...).Scan(&newestTS, &chain)
	if err == sql.ErrNoRows {
		return nil, 0, false, nil
	}
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, 0, false, nil
		}
		return nil, 0, false, err
	}

	const maxScanRows = profileFillKeyframeEvery + 2
	query := `SELECT timestamp, payload FROM endpoint_profile_fill2 WHERE endpoint = ? AND chain = ?`
	args := []interface{}{endpoint, chain}
	if at != nil {
		query += ` AND timestamp <= ?`
		args = append(args, *at)
	}
	query += ` ORDER BY timestamp DESC LIMIT ?`
	args = append(args, maxScanRows)

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()

	var items []fillChainRow
	for rows.Next() {
		var rowTS float64
		var payload []byte
		if err := rows.Scan(&rowTS, &payload); err != nil {
			return nil, 0, false, err
		}
		raw, err := gunzipBytes(payload)
		if err != nil {
			return nil, 0, false, fmt.Errorf("filled profile %s at %v: %w", endpoint, rowTS, err)
		}
		items = append(items, fillChainRow{ts: rowTS, raw: raw})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	if len(items) == 0 {
		return nil, 0, false, nil
	}
	rebuilt, err := rebuildFillChain(endpoint, items)
	if err != nil {
		return nil, 0, false, err
	}
	return stripProfileMeta(rebuilt), items[0].ts, true, nil
}

// profileFillLegacyAt reads the v1.3.0 table. Rows written by v1.3.0 and the
// revamp keyframe mirror are full ladders; the chain walk also tolerates a
// delta run left by an earlier revamp build.
func profileFillLegacyAt(db profileQuery, endpoint string, at *float64) ([]byte, float64, error) {
	const maxScanRows = ProfileFillLegacyScanRows
	query := `SELECT timestamp, payload FROM endpoint_profile_fill WHERE endpoint = ?`
	args := []interface{}{endpoint}
	if at != nil {
		query += ` AND timestamp <= ?`
		args = append(args, *at)
	}
	query += ` ORDER BY timestamp DESC LIMIT ?`
	args = append(args, maxScanRows)

	rows, err := db.Query(query, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer rows.Close()

	var items []fillChainRow
	for rows.Next() {
		var rowTS float64
		var payload []byte
		if err := rows.Scan(&rowTS, &payload); err != nil {
			return nil, 0, err
		}
		raw, err := gunzipBytes(payload)
		if err != nil {
			return nil, 0, fmt.Errorf("filled profile %s at %v: %w", endpoint, rowTS, err)
		}
		items = append(items, fillChainRow{ts: rowTS, raw: raw})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(items) == 0 {
		return nil, 0, nil
	}
	rebuilt, err := rebuildFillChain(endpoint, items)
	if err != nil {
		return nil, 0, err
	}
	return stripProfileMeta(rebuilt), items[0].ts, nil
}

// rebuildFillChain walks back from the newest row to the nearest full ladder
// and applies each delta forward onto it.
func rebuildFillChain(endpoint string, items []fillChainRow) ([]byte, error) {
	base := -1
	for i, item := range items {
		if !isProfileDelta(item.raw) {
			base = i
			break
		}
	}
	if base < 0 {
		// A window of deltas with no base means the chain is longer than expected.
		return nil, fmt.Errorf("filled profile %s: no full ladder within %d rows", endpoint, len(items))
	}
	rebuilt := items[base].raw
	var err error
	for i := base - 1; i >= 0; i-- {
		rebuilt, err = applyProfileDelta(rebuilt, items[i].raw)
		if err != nil {
			return nil, fmt.Errorf("filled profile %s at %v: %w", endpoint, items[i].ts, err)
		}
	}
	return rebuilt, nil
}

// profileFillEndpoints lists endpoints that only recovered snapshots can serve,
// such as a day the app did not run.
func profileFillEndpoints(db *sql.DB, at *float64) ([]string, error) {
	var names []string
	seen := map[string]bool{}
	for _, table := range []string{"endpoint_profile_fill2", "endpoint_profile_fill"} {
		query := `SELECT DISTINCT endpoint FROM ` + table
		var args []interface{}
		if at != nil {
			query += ` WHERE timestamp <= ?`
			args = append(args, *at)
		}
		rows, err := db.Query(query, args...)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			return nil, err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return names, nil
}

// LadderFill is one full ladder snapshot recovered for a timestamp the day does
// not already hold.
type LadderFill struct {
	Timestamp float64
	Endpoint  string
	Payload   []byte
}

// profileFillKeyframeEvery is how many deltas a recovered ladder chain may run
// before the next full ladder, matching the live chain's keyframe cadence.
const profileFillKeyframeEvery = 40

// ProfileFillLegacyScanRows is the row window profileFillLegacyAt reads.
// Audits must use the same window or they report a legacy fill chain healthy
// when the loader cannot find a keyframe in it.
const ProfileFillLegacyScanRows = profileFillKeyframeEvery + 2

// FillLadderBytes reports how many compressed ladder bytes a ticker-day
// already stores in both fill tables. The intraday writer uses it as the
// starting spend for the per-day cap; without it every sweep reset the cap.
func (dw *DataWriter) FillLadderBytes(ticker string, date time.Time) (int64, error) {
	path := ProfileDBPath(dw.getDBPath(ticker, date))
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	db, err := sql.Open("sqlite", ReadOnlyBusyDSN(path))
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var total int64
	for _, table := range []string{"endpoint_profile_fill2", "endpoint_profile_fill"} {
		var part sql.NullInt64
		err := db.QueryRow(`SELECT COALESCE(SUM(LENGTH(payload)), 0) FROM ` + table).Scan(&part)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			return 0, err
		}
		if part.Valid {
			total += part.Int64
		}
	}
	return total, nil
}

// FillWriteResult reports what a ladder fill batch wrote.
type FillWriteResult struct {
	Written int
	// Existing counts ladders whose endpoint+timestamp was already stored, so
	// a retry whose writes are all conflicts can still prove the day is on disk.
	Existing int
	Bytes    int64
	// CapHit is true when the per-day byte cap stopped the batch before every
	// fill was written. The rows already written are kept; the rest are dropped
	// and the caller is told, so a truncated day is not mistaken for a complete one.
	CapHit bool
}

// RecoveredFill is one ladder as it is rebuilt from the stored fill chains: the
// full snapshot at its timestamp, with storage encoding undone. A Batch is the
// chain id it was stored under.
type RecoveredFill struct {
	Timestamp float64
	Endpoint  string
	Batch     int64
	Payload   []byte
}

// ReadRecoveredFills rebuilds every stored fill for a day into full ladders, so
// a caller can compare what two writers stored without depending on how each
// encoded it (keyframe position, chain id, delta window). Rows are returned
// sorted by endpoint then timestamp. It reads endpoint_profile_fill2 only; the
// legacy mirror is a subset of the same ladders.
func ReadRecoveredFills(chartPath string) ([]RecoveredFill, error) {
	db, err := sql.Open("sqlite", ReadOnlyDSN(ProfileDBPath(chartPath)))
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.Query(`SELECT timestamp, endpoint, chain, payload FROM endpoint_profile_fill2 ORDER BY endpoint, timestamp`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()

	byBatch := make(map[string]map[int64][]fillChainRow)
	for rows.Next() {
		var ts float64
		var endpoint string
		var chain int64
		var payload []byte
		if err := rows.Scan(&ts, &endpoint, &chain, &payload); err != nil {
			return nil, err
		}
		raw, err := gunzipBytes(payload)
		if err != nil {
			return nil, fmt.Errorf("filled profile %s at %v: %w", endpoint, ts, err)
		}
		if byBatch[endpoint] == nil {
			byBatch[endpoint] = make(map[int64][]fillChainRow)
		}
		byBatch[endpoint][chain] = append(byBatch[endpoint][chain], fillChainRow{ts: ts, raw: raw})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []RecoveredFill
	for endpoint, chains := range byBatch {
		for chain, items := range chains {
			// Newest first, the order rebuildFillChain walks.
			sort.Slice(items, func(i, j int) bool { return items[i].ts > items[j].ts })
			for _, item := range items {
				rebuilt, err := rebuildFillChain(endpoint, itemsUpTo(items, item.ts))
				if err != nil {
					return nil, err
				}
				out = append(out, RecoveredFill{Timestamp: item.ts, Endpoint: endpoint, Batch: chain, Payload: stripProfileMeta(rebuilt)})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Endpoint != out[j].Endpoint {
			return out[i].Endpoint < out[j].Endpoint
		}
		return out[i].Timestamp < out[j].Timestamp
	})
	return out, nil
}

// itemsUpTo returns the chain rows at or before ts, newest first, capped at the
// window a read would look back through.
func itemsUpTo(items []fillChainRow, ts float64) []fillChainRow {
	out := make([]fillChainRow, 0, len(items))
	for _, item := range items {
		if item.ts <= ts {
			out = append(out, item)
		}
	}
	if len(out) > profileFillKeyframeEvery+2 {
		out = out[:profileFillKeyframeEvery+2]
	}
	return out
}

// fillChainID names one WriteFillLadders batch. It is derived from the endpoint
// and the batch's timestamps, so a retry of the same batch lands on the same
// chain and stays idempotent, while two batches with different cadences get
// different chains.
func fillChainID(endpoint string, list []LadderFill) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(endpoint))
	var buf [8]byte
	for _, fill := range list {
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(fill.Timestamp))
		_, _ = h.Write(buf[:])
	}
	id := int64(h.Sum64() & 0x7fffffffffffffff)
	if id == 0 {
		id = 1
	}
	return id
}

// ProfileFillChunkRows is the most fills one write-through batch may hold. A
// batch opens its own chain with a full ladder, and a read rebuilds at most
// profileFillKeyframeEvery+2 rows of that chain, so a chunk larger than that
// could store a head its tail can no longer reach. The keyframe plus one full
// ladder's worth of deltas fits with room to spare.
const ProfileFillChunkRows = profileFillKeyframeEvery + 1

// WriteFillLadders is the whole-day form: every fill passed in is one chain per
// endpoint, so the result is exactly what a single batch write produces.
// maxBytes caps how much one ticker-day may add; a value <= 0 means the default
// cap, not unlimited, so a misconfigured 0 cannot grow the archive without end.
func (dw *DataWriter) WriteFillLadders(ticker string, date time.Time, fills []LadderFill, maxBytes int) (FillWriteResult, error) {
	return dw.WriteFillLadderChunks(ticker, date, [][]LadderFill{fills}, maxBytes, 0)
}

// WriteFillLadderChunks writes several pre-split chunks of one ticker-day in a
// single transaction. Each chunk is encoded as its own chain, so a write-through
// caller can hand over the chunks it staged while parsing, and they land in one
// commit instead of one commit per chunk. spent is how many bytes earlier
// commits of the same ticker-day already added, so the per-day cap applies
// across the whole day; the result's Bytes counts only this call.
func (dw *DataWriter) WriteFillLadderChunks(ticker string, date time.Time, chunks [][]LadderFill, maxBytes int, spent int64) (FillWriteResult, error) {
	var res FillWriteResult
	if len(chunks) == 0 {
		return res, nil
	}
	if maxBytes <= 0 {
		maxBytes = config.DefaultEODMaxLadderMB
	}
	path := ProfileDBPath(dw.getDBPath(ticker, date))
	db, err := dw.pool.GetConnection(path, false)
	if err != nil {
		dw.pool.Discard(path)
		return res, fmt.Errorf("failed to open profile database: %w", err)
	}
	defer dw.pool.Release(path, db)
	if err := dw.pinForWrite(path, db); err != nil {
		return res, err
	}
	released := false
	release := func(discard bool) {
		if released {
			return
		}
		released = true
		dw.pool.Unpin(path)
		if discard {
			dw.pool.Discard(path)
		}
	}
	defer func() {
		if !released {
			release(true)
		}
	}()
	if err := ensureProfileFillTable(db); err != nil {
		return res, fmt.Errorf("failed to ensure fill table: %w", err)
	}
	if err := ensureProfileFill2Table(db); err != nil {
		return res, fmt.Errorf("failed to ensure fill2 table: %w", err)
	}
	markProfileStoreReady(path)

	// One transaction for the whole call, so a multi-chunk day still commits
	// once. ON CONFLICT stays so a retry cannot duplicate a row.
	tx, err := db.Begin()
	if err != nil {
		return res, fmt.Errorf("failed to begin fill transaction: %w", err)
	}
	defer tx.Rollback()
	stmts, err := prepareFillStatements(tx)
	if err != nil {
		return res, err
	}
	defer stmts.close()

	limit := int64(maxBytes) * 1024 * 1024
	writer := &fillChainWriter{stmts: stmts, res: &res, already: spent, limit: limit}
	for _, chunk := range chunks {
		if len(chunk) == 0 {
			continue
		}
		if err := writer.writeChunk(chunk); err != nil {
			return res, err
		}
		if res.CapHit {
			break
		}
	}
	stmts.close()
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("failed to commit filled ladders: %w", err)
	}
	release(false)
	return res, nil
}

// fillStatements are the two inserts a fill write runs, prepared on one
// connection or transaction.
type fillStatements struct {
	fill         *sql.Stmt
	legacy       *sql.Stmt
	fillExists   *sql.Stmt
	legacyExists *sql.Stmt
}

func prepareFillStatements(q interface {
	Prepare(string) (*sql.Stmt, error)
}) (*fillStatements, error) {
	fill, err := q.Prepare(`
		INSERT INTO endpoint_profile_fill2 (timestamp, endpoint, chain, payload) VALUES (?, ?, ?, ?)
		ON CONFLICT(timestamp, endpoint) DO NOTHING
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare fill insert: %w", err)
	}
	// The v1.3.0 table only ever receives full ladders, so a rollback cannot
	// serve a delta as a complete profile. It is sparser on purpose: one full
	// ladder per chain instead of every recovered instant.
	legacy, err := q.Prepare(`
		INSERT INTO endpoint_profile_fill (timestamp, endpoint, payload) VALUES (?, ?, ?)
		ON CONFLICT(timestamp, endpoint) DO NOTHING
	`)
	if err != nil {
		fill.Close()
		return nil, fmt.Errorf("failed to prepare legacy fill insert: %w", err)
	}
	fillExists, err := q.Prepare(`SELECT 1 FROM endpoint_profile_fill2 WHERE timestamp = ? AND endpoint = ?`)
	if err != nil {
		fill.Close()
		legacy.Close()
		return nil, fmt.Errorf("failed to prepare fill existence probe: %w", err)
	}
	legacyExists, err := q.Prepare(`SELECT 1 FROM endpoint_profile_fill WHERE timestamp = ? AND endpoint = ?`)
	if err != nil {
		fill.Close()
		legacy.Close()
		fillExists.Close()
		return nil, fmt.Errorf("failed to prepare legacy existence probe: %w", err)
	}
	return &fillStatements{fill: fill, legacy: legacy, fillExists: fillExists, legacyExists: legacyExists}, nil
}

func (s *fillStatements) rowExists(stmt *sql.Stmt, ts float64, endpoint string) bool {
	var one int
	return stmt.QueryRow(ts, endpoint).Scan(&one) == nil
}

func (s *fillStatements) close() {
	if s == nil {
		return
	}
	s.fill.Close()
	s.legacy.Close()
	s.fillExists.Close()
	s.legacyExists.Close()
}

// FillLadderSession is one ticker-day's fill store opened for write-through
// during an archive parse. It keeps one transaction open for the whole stream,
// so the day commits once like a single full-day batch, while the caller only
// ever holds one chunk in memory. Rows become visible on Commit.
type FillLadderSession struct {
	ticker  string
	date    time.Time
	pool    *ConnectionPool
	path    string
	db      *sql.DB
	tx      *sql.Tx
	stmts   *fillStatements
	writer  *fillChainWriter
	limit   int64
	res     FillWriteResult
	capHit  bool
	closed  bool
	started bool
	// committedWritten and committedBytes are res as of the last commit.
	// The gap to res is the open transaction that Close would roll back; a
	// failure report must use the committed snapshot, not the uncommitted tail.
	committedWritten  int
	committedBytes    int64
	committedExisting int
}

// OpenFillLadderSession prepares a write-through session for one ticker-day.
// spent is how many bytes the day already holds, so the per-day cap continues
// across a retry. A session must be Closed; Close without Commit discards it.
func (dw *DataWriter) OpenFillLadderSession(ticker string, date time.Time, maxBytes int, spent int64) (*FillLadderSession, error) {
	if maxBytes <= 0 {
		maxBytes = config.DefaultEODMaxLadderMB
	}
	path := ProfileDBPath(dw.getDBPath(ticker, date))
	db, err := dw.pool.GetConnection(path, false)
	if err != nil {
		dw.pool.Discard(path)
		return nil, fmt.Errorf("failed to open profile database: %w", err)
	}
	defer dw.pool.Release(path, db)
	// Pin the handle for the session's lifetime. The session keeps one
	// transaction open across a whole archive parse and never calls
	// GetConnection again, so its lastUsed cannot be refreshed; without the pin
	// the idle reaper would close it mid-parse and the next checkpoint's
	// db.Begin() would fail with "sql: database is closed".
	if err := dw.pinForWrite(path, db); err != nil {
		return nil, fmt.Errorf("fill session: %w", err)
	}
	// Release the pin before discarding on setup failure: Discard deliberately
	// skips pinned connections, so calling it while still pinned leaked the pin
	// forever and the handle was never reaped.
	releaseOnError := func() {
		dw.pool.Unpin(path)
		dw.pool.Discard(path)
	}
	if err := ensureProfileFillTable(db); err != nil {
		releaseOnError()
		return nil, fmt.Errorf("failed to ensure fill table: %w", err)
	}
	if err := ensureProfileFill2Table(db); err != nil {
		releaseOnError()
		return nil, fmt.Errorf("failed to ensure fill2 table: %w", err)
	}
	markProfileStoreReady(path)
	tx, err := db.Begin()
	if err != nil {
		releaseOnError()
		return nil, fmt.Errorf("failed to begin fill transaction: %w", err)
	}
	stmts, err := prepareFillStatements(tx)
	if err != nil {
		tx.Rollback()
		releaseOnError()
		return nil, err
	}
	s := &FillLadderSession{
		ticker: ticker,
		date:   date,
		pool:   dw.pool,
		path:   path,
		db:     db,
		tx:     tx,
		stmts:  stmts,
		limit:  int64(maxBytes) * 1024 * 1024,
	}
	s.writer = &fillChainWriter{stmts: stmts, res: &s.res, already: spent, limit: s.limit}
	return s, nil
}

// WriteChunk stores one chunk as its own chain inside the session's open
// transaction. Written and Bytes accumulate across calls; CapHit stays set once
// the day's byte cap is reached, and WriteChunk then stops inserting.
//
// When the open transaction has grown past fillSessionCommitBytes it is committed
// and reopened, rather than held for the whole parse. One transaction over a
// whole recovered day (tens of MB of WAL) forces SQLite to spill its page cache
// and re-write WAL frames, which measured slower than committing once per few MB.
// Committing here is safe: every chunk is its own chain and ON CONFLICT makes a
// retry idempotent, so a committed prefix is exactly what a single big commit
// would have left.
func (s *FillLadderSession) WriteChunk(chunk []LadderFill) (FillWriteResult, error) {
	if len(chunk) == 0 || s.capHit {
		return s.res, nil
	}
	s.started = true
	if err := s.writer.writeChunk(chunk); err != nil {
		return s.res, err
	}
	if s.res.CapHit {
		s.capHit = true
	}
	if s.res.Bytes-s.committedBytes >= fillSessionCommitBytes.Load() {
		if err := s.checkpoint(); err != nil {
			return s.res, err
		}
	}
	return s.res, nil
}

// fillSessionCommitBytes is how much one fill session writes before it commits
// and reopens its transaction.
const defaultFillSessionCommitBytes int64 = 16 << 20

var fillSessionCommitBytes atomic.Int64

func init() { fillSessionCommitBytes.Store(defaultFillSessionCommitBytes) }

// SetFillSessionCommitBytesForTest lowers the checkpoint threshold so a test
// can exercise the committed-prefix path without generating 16 MB. The
// returned function restores the production value.
func SetFillSessionCommitBytesForTest(n int64) func() {
	if n <= 0 {
		n = defaultFillSessionCommitBytes
	}
	fillSessionCommitBytes.Store(n)
	return func() { fillSessionCommitBytes.Store(defaultFillSessionCommitBytes) }
}

// checkpoint commits the open transaction and starts a fresh one, so the WAL
// never grows to a full day's worth. Already-written chunks stay written.
func (s *FillLadderSession) checkpoint() error {
	s.stmts.close()
	if err := s.tx.Commit(); err != nil {
		s.closed = true
		// Request the discard before releasing the pin: releasePin clears the
		// pool pointer, and the discard is applied when the last pin drops.
		s.pool.Discard(s.path)
		s.releasePin()
		return fmt.Errorf("failed to commit filled ladders: %w", err)
	}
	s.committedWritten = s.res.Written
	s.committedBytes = s.res.Bytes
	s.committedExisting = s.res.Existing
	tx, err := s.db.Begin()
	if err != nil {
		s.closed = true
		s.pool.Discard(s.path)
		s.releasePin()
		return fmt.Errorf("failed to reopen fill transaction: %w", err)
	}
	stmts, err := prepareFillStatements(tx)
	if err != nil {
		tx.Rollback()
		s.closed = true
		s.pool.Discard(s.path)
		s.releasePin()
		return err
	}
	s.tx = tx
	s.stmts = stmts
	// Carry the running totals: the day's cap and its byte count span commits.
	// already stays at the pre-session bytes; res.Bytes is this session's
	// running total, so zeroing already here would drop the earlier spend from
	// the next cap check.
	s.writer.stmts = stmts
	s.writer.res = &s.res
	s.writer.limit = s.limit
	return nil
}

// Result reports the running tally so a ticker can log progress mid-stream.
func (s *FillLadderSession) Result() FillWriteResult { return s.res }

// Commit writes every chunk added so far. After Commit the session is closed
// and must not be used again.
func (s *FillLadderSession) Commit() (FillWriteResult, error) {
	if s.closed {
		return s.res, nil
	}
	s.closed = true
	s.stmts.close()
	// Keep the pool pin until the transaction has committed; releasing it
	// first lets the idle reaper close the handle in the commit window.
	err := s.tx.Commit()
	if err != nil {
		// The connection may still hold the open transaction; request the
		// discard before releasePin clears the pool pointer.
		s.pool.Discard(s.path)
		s.releasePin()
		return s.res, fmt.Errorf("failed to commit filled ladders: %w", err)
	}
	s.releasePin()
	s.committedWritten = s.res.Written
	s.committedBytes = s.res.Bytes
	s.committedExisting = s.res.Existing
	return s.res, nil
}

// CommittedResult is what a failed or cancelled session left on disk. The
// caller reports and records this, not the uncommitted tail that Close rolls
// back.
func (s *FillLadderSession) CommittedResult() FillWriteResult {
	if s == nil {
		return FillWriteResult{}
	}
	return FillWriteResult{Written: s.committedWritten, Existing: s.committedExisting, Bytes: s.committedBytes, CapHit: s.capHit}
}

// Close discards the session, rolling back any chunks not committed. It is safe
// to call after Commit, and it always releases the connection pin even if an
// earlier checkpoint already marked the session closed.
func (s *FillLadderSession) Close() {
	if s == nil {
		return
	}
	if s.closed {
		s.releasePin()
		return
	}
	s.closed = true
	s.stmts.close()
	// Roll back while still pinned: releasePin first could let the reaper or a
	// checkout observe the open transaction before rollback.
	if err := s.tx.Rollback(); err != nil {
		s.pool.Discard(s.path)
	}
	s.releasePin()
}

// releasePin drops the pool pin the session took in OpenFillLadderSession, so
// the idle reaper can close the handle again. Idempotent: it clears pool after
// the first call, so Commit and a later Close do not double-unpin.
func (s *FillLadderSession) releasePin() {
	if s.pool == nil {
		return
	}
	s.pool.Unpin(s.path)
	s.pool = nil
}

// fillChainWriter stores one chunk at a time as a delta chain, exactly as the
// live path does. A full ladder every profileFillKeyframeEvery rows is the
// keyframe; the rows between hold only the strikes that changed. Storing every
// recovered row in full is what made a recovered day 3-5x the live bytes. Each
// chunk opens with a keyframe so it needs no prior state.
type fillChainWriter struct {
	stmts   *fillStatements
	res     *FillWriteResult
	already int64
	limit   int64
}

// writeChunk encodes one chunk and inserts it. already is how many bytes the day
// held before this call and limit the day's byte cap; a hit sets res.CapHit.
func (w *fillChainWriter) writeChunk(chunk []LadderFill) error {
	byEndpoint := make(map[string][]LadderFill)
	for _, fill := range chunk {
		byEndpoint[fill.Endpoint] = append(byEndpoint[fill.Endpoint], fill)
	}
	endpoints := make([]string, 0, len(byEndpoint))
	for endpoint := range byEndpoint {
		endpoints = append(endpoints, endpoint)
	}
	sort.Strings(endpoints)

	for _, endpoint := range endpoints {
		list := byEndpoint[endpoint]
		sort.Slice(list, func(i, j int) bool { return list[i].Timestamp < list[j].Timestamp })
		chainID := fillChainID(endpoint, list)
		var head []byte
		chain := profileFillKeyframeEvery // force a full ladder to open the chunk
		for _, fill := range list {
			next := normalizeProfile(fill.Payload)
			if !hasStrikeLadder(next) {
				continue
			}
			stored, nextChain, skip, err := encodeProfile(head, chain, next)
			if err != nil {
				return fmt.Errorf("encode filled ladder %s: %w", endpoint, err)
			}
			head = next
			chain = nextChain
			if skip {
				continue
			}
			payload, err := gzipJSON(json.RawMessage(stored))
			if err != nil {
				return err
			}
			// A full ladder is mirrored into the legacy table too. Both rows
			// consume the day's byte budget, so the cap check must include the
			// mirror before deciding whether the row fits.
			var legacy []byte
			if !isProfileDelta(stored) {
				legacy, err = gzipJSON(json.RawMessage(stripProfileMeta(stored)))
				if err != nil {
					return err
				}
			}
			needed := int64(len(payload)) + int64(len(legacy))
			if w.already+w.res.Bytes+needed > w.limit {
				// A retry may contain rows already present (ON CONFLICT DO
				// NOTHING): those consume no new bytes and must not trip the
				// cap and drop following new ladders. Only near the cap do we
				// pay for the existence probes.
				actual := int64(0)
				if !w.stmts.rowExists(w.stmts.fillExists, fill.Timestamp, endpoint) {
					actual += int64(len(payload))
				}
				if legacy != nil && !w.stmts.rowExists(w.stmts.legacyExists, fill.Timestamp, endpoint) {
					actual += int64(len(legacy))
				}
				if w.already+w.res.Bytes+actual > w.limit {
					w.res.CapHit = true
					return nil
				}
			}
			result, err := w.stmts.fill.Exec(fill.Timestamp, endpoint, chainID, payload)
			if err != nil {
				return fmt.Errorf("failed to insert filled ladder %s: %w", endpoint, err)
			}
			rows, _ := result.RowsAffected()
			if rows > 0 {
				w.res.Written++
				w.res.Bytes += int64(len(payload))
			} else {
				// ON CONFLICT means this endpoint+timestamp is already stored.
				// Count it as existing; a retry after a crash before the ledger
				// settled is then not mistaken for a recovery of nothing.
				w.res.Existing++
				// A retry or another chain already owns this instant, so the
				// stored chain no longer matches head. Reopen it with a full
				// ladder on the next stored row.
				chain = profileFillKeyframeEvery
			}
			if legacy != nil {
				result, err := w.stmts.legacy.Exec(fill.Timestamp, endpoint, legacy)
				if err != nil {
					return fmt.Errorf("failed to mirror filled ladder %s: %w", endpoint, err)
				}
				if lrows, err := result.RowsAffected(); err == nil && lrows > 0 {
					w.res.Bytes += int64(len(legacy))
				}
			}
		}
	}
	return nil
}
