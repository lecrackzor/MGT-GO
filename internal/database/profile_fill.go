package database

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"market-terminal/internal/config"
)

// endpoint_profile_fill holds ladders recovered from the intraday history route
// and the end-of-day archive. It is strictly additive: no live row is rewritten.
// Recovered ladders are stored as their own delta chains (a full ladder every
// profileFillKeyframeEvery rows), so a recovered timestamp and a live delta
// never mix chains. The chain is resolved by profileFillAt.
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

// profileFillAt returns the recovered snapshot for an endpoint at or before at
// (nil means the newest one), rebuilt from its delta chain. A file without the
// table answers nil. Each batch opens with a full ladder, so the newest row and
// the keyframe before it are always within this scan.
func profileFillAt(db profileQuery, endpoint string, at *float64) ([]byte, float64, error) {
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

	type fillRow struct {
		ts  float64
		raw []byte
	}
	var items []fillRow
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
		items = append(items, fillRow{ts: rowTS, raw: raw})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(items) == 0 {
		return nil, 0, nil
	}
	// items[0] is the newest row. Walk back to the nearest full ladder and apply
	// each delta forward onto it.
	base := -1
	for i, item := range items {
		if !isProfileDelta(item.raw) {
			base = i
			break
		}
	}
	if base < 0 {
		// Legacy rows written before delta encoding were all full ladders, so a
		// window of deltas with no base means the chain is longer than expected.
		return nil, 0, fmt.Errorf("filled profile %s: no full ladder within %d rows", endpoint, maxScanRows)
	}
	rebuilt := items[base].raw
	for i := base - 1; i >= 0; i-- {
		rebuilt, err = applyProfileDelta(rebuilt, items[i].raw)
		if err != nil {
			return nil, 0, fmt.Errorf("filled profile %s at %v: %w", endpoint, items[i].ts, err)
		}
	}
	return stripProfileMeta(rebuilt), items[0].ts, nil
}

// profileFillEndpoints lists endpoints that only recovered snapshots can serve,
// such as a day the app did not run.
func profileFillEndpoints(db *sql.DB, at *float64) ([]string, error) {
	query := `SELECT DISTINCT endpoint FROM endpoint_profile_fill`
	var args []interface{}
	if at != nil {
		query += ` WHERE timestamp <= ?`
		args = append(args, *at)
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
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
		INSERT INTO endpoint_profile_fill (timestamp, endpoint, payload) VALUES (?, ?, ?)
		ON CONFLICT(timestamp, endpoint) DO NOTHING
	`)
	if err != nil {
		return res, fmt.Errorf("failed to prepare fill insert: %w", err)
	}
	defer stmt.Close()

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
			result, err := stmt.Exec(fill.Timestamp, endpoint, payload)
			if err != nil {
				return res, fmt.Errorf("failed to insert filled ladder %s: %w", endpoint, err)
			}
			if rows, err := result.RowsAffected(); err == nil && rows > 0 {
				res.Written++
				res.Bytes += int64(len(payload))
			}
		}
		if res.CapHit {
			break
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("failed to commit filled ladders: %w", err)
	}
	return res, nil
}
