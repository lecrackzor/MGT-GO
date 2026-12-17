package database

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// BackfillRow is one recovered chart sample. Only the scalar columns are here;
// ladders travel separately because they are stored outside the delta chain.
type BackfillRow struct {
	Timestamp float64
	Scalars   map[string]interface{}
}

// SplitBackfillSample separates one decoded history or archive snapshot the
// same way the live collection pipeline does, so a recovered row lands on the
// same columns a live poll would have written.
func SplitBackfillSample(sample map[string]interface{}) (map[string]interface{}, map[string]interface{}) {
	return splitCollectedFields(sample)
}

// BackfillLadderPayload keeps only the ladder arrays of one recovered snapshot.
// A nil result means the snapshot has no ladder for its endpoint.
func BackfillLadderPayload(profiles map[string]interface{}) []byte {
	obj := make(map[string]json.RawMessage, len(profileLadderKeys))
	for _, key := range profileLadderKeys {
		value, ok := profiles[key]
		if !ok {
			continue
		}
		switch raw := value.(type) {
		case json.RawMessage:
			if len(bytes.TrimSpace(raw)) > 0 {
				obj[key] = raw
			}
		default:
			encoded, err := json.Marshal(value)
			if err == nil && len(encoded) > 0 {
				obj[key] = json.RawMessage(encoded)
			}
		}
	}
	if len(obj) == 0 {
		return nil
	}
	payload := normalizeProfile(marshalObject(obj))
	if !hasStrikeLadder(payload) {
		return nil
	}
	return payload
}

// BackfillWriteResult reports what a recovery scalar write changed and how many
// rows it found already on disk with every incoming column present.
type BackfillWriteResult struct {
	Written  int
	Existing int
}

// WriteBackfillScalars inserts only the timestamps a day does not already have.
// An existing row is never updated: ON CONFLICT DO NOTHING, so live data always
// wins over recovered data.
//
// source is the recovery route the rows came from (RowSourceIntraday or
// RowSourceEOD) and is stored in each inserted row's src column (MGT-018).
func (dw *DataWriter) WriteBackfillScalars(ticker string, date time.Time, rows []BackfillRow, source int) (int, error) {
	res, err := dw.WriteBackfillScalarsResult(ticker, date, rows, source)
	return res.Written, err
}

// WriteBackfillScalarsResult is WriteBackfillScalars plus the count of rows
// whose timestamp already held every incoming value. Recovery uses Existing to
// settle a day whose rows were committed just before a crash lost the ledger,
// when the retry's own writes are all no-ops.
func (dw *DataWriter) WriteBackfillScalarsResult(ticker string, date time.Time, rows []BackfillRow, source int) (BackfillWriteResult, error) {
	if len(rows) == 0 {
		return BackfillWriteResult{}, nil
	}
	// Drop placeholder values first, then skip rows that retained no value at
	// all. Stamping src before the drop turned an all-placeholder sample into a
	// timestamp+src hole row that drew as a phantom bar.
	for i := range rows {
		for field, value := range rows[i].Scalars {
			if keep, _ := dropPlaceholderZero(field, value); !keep {
				delete(rows[i].Scalars, field)
				continue
			}
			// Spot is a price, not a level: a non-positive recovered spot is the
			// same pre-open placeholder the live path drops (D6).
			if field == SpotField {
				if f, ok := numericValue(value); ok && spotMissing(f) {
					delete(rows[i].Scalars, field)
				}
			}
		}
	}
	filtered := rows[:0]
	for i := range rows {
		if len(rows[i].Scalars) == 0 {
			continue
		}
		rows[i].Scalars["src"] = source
		filtered = append(filtered, rows[i])
	}
	rows = filtered
	if len(rows) == 0 {
		return BackfillWriteResult{}, nil
	}
	path := dw.getDBPath(ticker, date)
	db, err := dw.pool.GetConnection(path, false)
	if err != nil {
		dw.pool.Discard(path)
		return BackfillWriteResult{}, fmt.Errorf("failed to open database: %w", err)
	}
	defer dw.pool.Release(path, db)
	// A chunked recovery write can outlive the pool's three-minute idle
	// timeout; pin the exact handle for the whole write.
	if err := dw.pinForWrite(path, db); err != nil {
		return BackfillWriteResult{}, err
	}
	defer dw.pool.Unpin(path)

	columns := make([]string, 0)
	seen := map[string]bool{}
	for _, row := range rows {
		for field := range row.Scalars {
			if !seen[field] {
				columns = append(columns, field)
				seen[field] = true
			}
		}
	}
	if err := dw.ensureSchema(db, path, columns); err != nil {
		return BackfillWriteResult{}, fmt.Errorf("failed to ensure schema: %w", err)
	}

	// Short transactions so a long recovery pass never holds the file for the
	// whole download.
	const chunkSize = 5000
	inserted, existing := 0, 0
	for start := 0; start < len(rows); start += chunkSize {
		end := start + chunkSize
		if end > len(rows) {
			end = len(rows)
		}
		written, present, err := dw.insertBackfillChunk(db, rows[start:end])
		inserted += written
		existing += present
		if err != nil {
			dw.pool.Discard(path)
			return BackfillWriteResult{Written: inserted, Existing: existing}, err
		}
	}
	return BackfillWriteResult{Written: inserted, Existing: existing}, nil
}

func (dw *DataWriter) insertBackfillChunk(db *sql.DB, rows []BackfillRow) (int, int, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	groups := make(map[string][]BackfillRow)
	for _, row := range rows {
		if len(row.Scalars) == 0 {
			continue
		}
		signature := strings.Join(sortedKeys(row.Scalars), "\x00")
		groups[signature] = append(groups[signature], row)
	}
	signatures := make([]string, 0, len(groups))
	for signature := range groups {
		signatures = append(signatures, signature)
	}
	sort.Strings(signatures)

	inserted, existing := 0, 0
	for _, signature := range signatures {
		keys := strings.Split(signature, "\x00")
		insertSQL, cleanKeys := insertMissingSQL(keys)
		stmt, err := tx.Prepare(insertSQL)
		if err != nil {
			return 0, 0, fmt.Errorf("failed to prepare backfill statement: %w", err)
		}
		for _, row := range groups[signature] {
			args := make([]interface{}, 0, len(cleanKeys)+1)
			args = append(args, row.Timestamp)
			for _, field := range cleanKeys {
				args = append(args, row.Scalars[field])
			}
			result, err := stmt.Exec(args...)
			if err != nil {
				stmt.Close()
				return 0, 0, fmt.Errorf("failed to insert recovered row at %v: %w", row.Timestamp, err)
			}
			if count, err := result.RowsAffected(); err == nil {
				if count > 0 {
					inserted++
				} else {
					// ON CONFLICT found the timestamp already present with
					// nothing missing: the archive row is already on disk.
					existing++
				}
			}
		}
		stmt.Close()
	}
	if err := tx.Commit(); err != nil {
		// The caller discards the pooled handle on this error; a failed COMMIT
		// can leave the transaction open on it.
		return 0, 0, fmt.Errorf("failed to commit recovered rows: %w", err)
	}
	return inserted, existing, nil
}

// insertMissingSQL inserts only the named columns and leaves an existing
// timestamp untouched.
func insertMissingSQL(fields []string) (string, []string) {
	columns := []string{"timestamp"}
	placeholders := []string{"?"}
	seen := map[string]bool{"timestamp": true, "profiles_blob": true}
	clean := make([]string, 0, len(fields))
	updates := make([]string, 0, len(fields))
	guards := make([]string, 0, len(fields))
	for _, field := range fields {
		sanitized := sanitizeFieldName(field)
		if sanitized == "" || seen[sanitized] {
			continue
		}
		seen[sanitized] = true
		columns = append(columns, sanitized)
		placeholders = append(placeholders, "?")
		clean = append(clean, field)
		if sanitized == "src" {
			// New rows get provenance from the INSERT, but an existing row's
			// src is never relabeled or counted as recovered just for this.
			continue
		}
		switch {
		case IsLevelField(field):
			// Repair NULL and legacy placeholder-zero level cells.
			updates = append(updates, fmt.Sprintf("%s = CASE WHEN ticker_data.%s IS NULL OR ticker_data.%s = 0 THEN excluded.%s ELSE ticker_data.%s END",
				sanitized, sanitized, sanitized, sanitized, sanitized))
			guards = append(guards, fmt.Sprintf("((ticker_data.%s IS NULL OR ticker_data.%s = 0) AND excluded.%s IS NOT NULL AND excluded.%s <> 0)",
				sanitized, sanitized, sanitized, sanitized))
		case field == SpotField:
			updates = append(updates, fmt.Sprintf("%s = CASE WHEN ticker_data.%s IS NULL OR ticker_data.%s <= 0 THEN excluded.%s ELSE ticker_data.%s END",
				sanitized, sanitized, sanitized, sanitized, sanitized))
			guards = append(guards, fmt.Sprintf("((ticker_data.%s IS NULL OR ticker_data.%s <= 0) AND excluded.%s IS NOT NULL AND excluded.%s > 0)",
				sanitized, sanitized, sanitized, sanitized))
		default:
			updates = append(updates, fmt.Sprintf("%s = COALESCE(ticker_data.%s, excluded.%s)", sanitized, sanitized, sanitized))
			// COALESCE changes a row only when the stored value is NULL and the
			// incoming value is not. Without this WHERE guard SQLite reports the
			// no-op conflict as one affected row, inflating recovered counts.
			guards = append(guards, fmt.Sprintf("(ticker_data.%s IS NULL AND excluded.%s IS NOT NULL)", sanitized, sanitized))
		}
	}
	onConflict := "ON CONFLICT(timestamp) DO NOTHING"
	if len(updates) > 0 {
		// A live/intraday row can already exist with this timestamp but lack
		// columns only the archive carries. Preserve every known live value and
		// fill the NULLs; a plain DO NOTHING would leave those gaps permanent.
		onConflict = "ON CONFLICT(timestamp) DO UPDATE SET " + strings.Join(updates, ", ") +
			" WHERE " + strings.Join(guards, " OR ")
	}
	return fmt.Sprintf(
		"INSERT INTO ticker_data (%s) VALUES (%s) %s",
		strings.Join(columns, ", "),
		strings.Join(placeholders, ", "),
		onConflict,
	), clean
}
