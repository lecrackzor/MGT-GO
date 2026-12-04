package database

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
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
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS endpoint_profile_fill (
			timestamp REAL NOT NULL,
			endpoint TEXT NOT NULL,
			payload BLOB NOT NULL,
			PRIMARY KEY (timestamp, endpoint)
		) WITHOUT ROWID
	`)
	return err
}

func ensureProfileFill2Table(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS endpoint_profile_fill2 (
			timestamp REAL NOT NULL,
			endpoint TEXT NOT NULL,
			chain INTEGER NOT NULL,
			payload BLOB NOT NULL,
			PRIMARY KEY (timestamp, endpoint)
		) WITHOUT ROWID
	`)
	return err
}

// profileFillAt returns the recovered snapshot for an endpoint at or before at
// (nil means the newest one), rebuilt from its chain. It reads revamp's tagged
// chains first and falls back to the v1.3.0 full-snapshot table. A file without
// either table answers nil.
func profileFillAt(db profileQuery, endpoint string, at *float64) ([]byte, float64, error) {
	body, ts, found, err := profileFill2At(db, endpoint, at)
	if err != nil {
		return nil, 0, err
	}
	if found {
		return body, ts, nil
	}
	return profileFillLegacyAt(db, endpoint, at)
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
	const maxScanRows = profileFillKeyframeEvery + 2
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

// FillWriteResult reports what a ladder fill batch wrote.
type FillWriteResult struct {
	Written int
	Bytes   int64
	// CapHit is true when the per-day byte cap stopped the batch before every
	// fill was written. The rows already written are kept; the rest are dropped
	// and the caller is told, so a truncated day is not mistaken for a complete one.
	CapHit bool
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

// WriteFillLadders writes recovered snapshots into the additive fill table.
// They are normalised to the current storage shape and gzipped like live rows.
// maxBytes caps how much one ticker-day may add; a value <= 0 means the default
// cap, not unlimited, so a misconfigured 0 cannot grow the archive without end.
func (dw *DataWriter) WriteFillLadders(ticker string, date time.Time, fills []LadderFill, maxBytes int) (FillWriteResult, error) {
	var res FillWriteResult
	if len(fills) == 0 {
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
	if err := ensureProfileFillTable(db); err != nil {
		dw.pool.Discard(path)
		return res, fmt.Errorf("failed to ensure fill table: %w", err)
	}
	if err := ensureProfileFill2Table(db); err != nil {
		dw.pool.Discard(path)
		return res, fmt.Errorf("failed to ensure fill2 table: %w", err)
	}
	markProfileStoreReady(path)

	// One transaction for the whole batch. Each insert on its own commit costs
	// an fsync; a recovered ticker-day is ~66k rows, so the batched transaction
	// is the difference between minutes and seconds. ON CONFLICT stays so a
	// retry cannot duplicate a row.
	tx, err := db.Begin()
	if err != nil {
		return res, fmt.Errorf("failed to begin fill transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO endpoint_profile_fill2 (timestamp, endpoint, chain, payload) VALUES (?, ?, ?, ?)
		ON CONFLICT(timestamp, endpoint) DO NOTHING
	`)
	if err != nil {
		return res, fmt.Errorf("failed to prepare fill insert: %w", err)
	}
	defer stmt.Close()

	// The v1.3.0 table only ever receives full ladders, so a rollback cannot
	// serve a delta as a complete profile. It is sparser on purpose: one full
	// ladder per chain instead of every recovered instant.
	legacyStmt, err := tx.Prepare(`
		INSERT INTO endpoint_profile_fill (timestamp, endpoint, payload) VALUES (?, ?, ?)
		ON CONFLICT(timestamp, endpoint) DO NOTHING
	`)
	if err != nil {
		return res, fmt.Errorf("failed to prepare legacy fill insert: %w", err)
	}
	defer legacyStmt.Close()

	// Group by endpoint and store each as a delta chain, exactly as the live
	// path does. A full ladder every profileFillKeyframeEvery rows is the
	// keyframe; the rows between hold only the strikes that changed. Storing
	// every recovered row in full is what made a recovered day 3-5x the live
	// bytes. Each batch starts with a keyframe so it needs no prior state.
	byEndpoint := make(map[string][]LadderFill)
	for _, fill := range fills {
		byEndpoint[fill.Endpoint] = append(byEndpoint[fill.Endpoint], fill)
	}
	endpoints := make([]string, 0, len(byEndpoint))
	for endpoint := range byEndpoint {
		endpoints = append(endpoints, endpoint)
	}
	sort.Strings(endpoints)

	limit := int64(maxBytes) * 1024 * 1024
	for _, endpoint := range endpoints {
		list := byEndpoint[endpoint]
		sort.Slice(list, func(i, j int) bool { return list[i].Timestamp < list[j].Timestamp })
		chainID := fillChainID(endpoint, list)
		var head []byte
		chain := profileFillKeyframeEvery // force a full ladder to open the batch
		for _, fill := range list {
			next := normalizeProfile(fill.Payload)
			if !hasStrikeLadder(next) {
				continue
			}
			stored, nextChain, skip, err := encodeProfile(head, chain, next)
			if err != nil {
				return res, fmt.Errorf("encode filled ladder %s: %w", endpoint, err)
			}
			head = next
			chain = nextChain
			if skip {
				continue
			}
			payload, err := gzipJSON(json.RawMessage(stored))
			if err != nil {
				return res, err
			}
			if res.Bytes+int64(len(payload)) > limit {
				res.CapHit = true
				break
			}
			result, err := stmt.Exec(fill.Timestamp, endpoint, chainID, payload)
			if err != nil {
				return res, fmt.Errorf("failed to insert filled ladder %s: %w", endpoint, err)
			}
			rows, _ := result.RowsAffected()
			if rows > 0 {
				res.Written++
				res.Bytes += int64(len(payload))
			} else {
				// A retry or another chain already owns this instant, so the
				// stored chain no longer matches head. Reopen it with a full
				// ladder on the next stored row.
				chain = profileFillKeyframeEvery
			}
			if !isProfileDelta(stored) {
				legacy, err := gzipJSON(json.RawMessage(stripProfileMeta(stored)))
				if err != nil {
					return res, err
				}
				if _, err := legacyStmt.Exec(fill.Timestamp, endpoint, legacy); err != nil {
					return res, fmt.Errorf("failed to mirror filled ladder %s: %w", endpoint, err)
				}
				if rows > 0 {
					res.Bytes += int64(len(legacy))
				}
			}
		}
		if res.CapHit {
			break
		}
	}
	stmt.Close()
	legacyStmt.Close()
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("failed to commit filled ladders: %w", err)
	}
	return res, nil
}
