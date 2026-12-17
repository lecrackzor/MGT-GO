package database

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// DataLoader handles loading data from SQLite databases
type DataLoader struct {
	pool       *ConnectionPool
	settings   *config.Settings
	debugPrint func(string, string)
	debugOn    func(string) bool

	colMu       sync.RWMutex
	columnCache map[string]map[string]bool
	migrated    map[string]struct{}

	settingsMu sync.RWMutex

	// profileCache is the MGT-030 replay cache for the live delta chain.
	profileCache *profileCache
}

// SetDebugGate skips formatting log lines when the category is disabled.
func (dl *DataLoader) SetDebugGate(fn func(string) bool) {
	dl.debugOn = fn
}

func (dl *DataLoader) logf(category, format string, args ...interface{}) {
	if dl.debugOn != nil && !dl.debugOn(category) {
		return
	}
	if dl.debugPrint == nil {
		return
	}
	dl.debugPrint(fmt.Sprintf(format, args...), category)
}

// NewDataLoader creates a new data loader
func NewDataLoader(settings *config.Settings, debugPrint func(string, string)) *DataLoader {
	pool := NewConnectionPool(
		config.DBConnectionPoolMaxSize,
		time.Duration(config.DBConnectionIdleTimeoutSec)*time.Second,
		time.Duration(config.SQLiteConnectionCleanupIntervalSeconds)*time.Second,
	)

	return &DataLoader{
		pool:         pool,
		settings:     settings,
		debugPrint:   debugPrint,
		profileCache: newProfileCache(),
	}
}

// SetSettings replaces the settings used to resolve the data directory.
// LoadSettings returns a new object, so charts keep the startup folder until this runs.
func (dl *DataLoader) SetSettings(settings *config.Settings) {
	dl.settingsMu.Lock()
	dl.settings = settings
	dl.settingsMu.Unlock()
}

// LoadChartData loads only the columns needed for chart display.
// It is READ-ONLY: opens the database with read-only connection and never writes.
// Chart data requests do not modify the database file.
// CRITICAL: Skips profiles_blob to prevent massive memory usage (28GB+ issue)
// Loads: timestamp, spot, zero_gamma, major_pos_vol, major_neg_vol, major_long_gamma, major_short_gamma,
//
//	major_positive, major_negative, major_pos_oi, major_neg_oi
//
// Does NOT use query cache (chart data changes frequently)
// If since is non-nil, rows with timestamp >= since are returned so an update of the last point is visible.
//
// Rows whose timestamp falls outside the 09:30-16:00 ET session for date are
// excluded and counted. A folder can hold another session's bars, and drawing
// them under this date would chart a different day.
func (dl *DataLoader) LoadChartData(ticker string, date time.Time, maxRows int, since *float64) (map[string]ChartSeries, int, error) {
	dateStr := date.Format("2006-01-02")
	incStr := "full"
	if since != nil {
		incStr = fmt.Sprintf("incremental since=%v", *since)
	}
	dl.logf("loader", "LoadChartData: [START] Loading chart data for %s on %s (maxRows=%d, %s)", ticker, dateStr, maxRows, incStr)
	dbPath := dl.getDBPath(ticker, date)
	dl.logf("loader", "LoadChartData: Checking database path for %s on %s: %s", ticker, dateStr, dbPath)

	// Check if file exists - return empty data if it doesn't
	fileInfo, err := os.Stat(dbPath)
	if os.IsNotExist(err) {
		dl.logf("loader", "LoadChartData: Database file does not exist for %s: %s", ticker, dbPath)
		return emptyChartSeries(), 0, nil
	}
	if err != nil {
		dl.logf("error", "LoadChartData: Error checking file existence for %s: %v", ticker, err)
		return nil, 0, fmt.Errorf("failed to check file existence: %w", err)
	}
	dl.logf("loader", "LoadChartData: Database file exists for %s: %s (size: %d bytes)", ticker, dbPath, fileInfo.Size())

	// Get connection
	db, err := dl.pool.GetConnection(dbPath, true) // Read-only
	if err != nil {
		dl.logf("error", "LoadChartData: Failed to get connection for %s: %v", ticker, err)
		return nil, 0, fmt.Errorf("failed to get connection: %w", err)
	}
	defer dl.pool.Release(dbPath, db)
	dl.logf("loader", "LoadChartData: Got database connection for %s", ticker)

	// Only load columns needed for charts (explicitly exclude profiles_blob)
	requiredColumns := []string{
		"timestamp",
		"src", // MGT-018: row provenance (0 live, 1 intraday, 2 eod)
		"spot",
		"zero_gamma",
		"major_pos_vol",     // Positive gamma
		"major_neg_vol",     // Negative gamma
		"major_long_gamma",  // Long gamma
		"major_short_gamma", // Short gamma
		"major_positive",    // Major positive strike
		"major_negative",    // Major negative strike
		"major_pos_oi",      // Major positive OI
		"major_neg_oi",      // Major negative OI
		// Filled from the Ninja historical majors feed, not from a chain
		// snapshot. Stored so a past session still draws them after the feed
		// has pruned the day.
		"major_call_gamma",
		"major_put_gamma",
		"sum_gex_vol",
		"sum_gex_oi",
		"zgr",
		"ocvr",
		"net_dex",
		"agg_dex",
		"gexoflow",
	}

	// Check which columns actually exist in the table.
	// Once every chart column is present the list is cached for this file.
	existingColumns, err := dl.tableColumnsCached(db, dbPath, requiredColumns)
	if err != nil {
		dl.logf("error", "LoadChartData: Failed to get existing columns for %s: %v", ticker, err)
		dl.pool.Discard(dbPath)
		return nil, 0, fmt.Errorf("failed to get existing columns: %w", err)
	}

	// Filter to only include columns that exist
	existingRequiredColumns := make([]string, 0)
	for _, col := range requiredColumns {
		if existingColumns[col] {
			existingRequiredColumns = append(existingRequiredColumns, col)
		} else {
			dl.logf("loader", "LoadChartData: Column %s does not exist in table for %s, will return empty array", col, ticker)
		}
	}

	// If no columns exist (or only timestamp), return empty data
	if len(existingRequiredColumns) == 0 || (len(existingRequiredColumns) == 1 && existingRequiredColumns[0] == "timestamp") {
		dl.logf("loader", "LoadChartData: No required columns exist in table for %s, returning empty data", ticker)
		return emptyChartSeries(), 0, nil
	}

	// Rows outside the 09:30-16:00 ET session belong to another session, not
	// this folder. Count them so the caller can say so, and exclude them.
	openAt, closeAt := sessionBounds(date)
	outOfSession, err := countOutOfSession(db, openAt, closeAt)
	if err != nil {
		dl.pool.Discard(dbPath)
		dl.logf("error", "LoadChartData: Failed to count out-of-session rows for %s: %v", ticker, err)
		return nil, 0, fmt.Errorf("failed to count out-of-session rows: %w", err)
	}
	if outOfSession > 0 {
		dl.logf("loader", "LoadChartData: %s on %s has %d out-of-session row(s), excluded", ticker, dateStr, outOfSession)
	}

	// Build SELECT statement with only existing required columns
	// NOTE: Embed limit directly in query string (modernc.org/sqlite may not handle LIMIT ? correctly)
	selectCols := strings.Join(existingRequiredColumns, ", ")
	var rows *sql.Rows
	if since != nil {
		lower := openAt
		if *since > lower {
			lower = *since
		}
		query := fmt.Sprintf(
			"SELECT %s FROM (SELECT %s FROM ticker_data WHERE timestamp >= ? AND timestamp <= ? ORDER BY timestamp DESC LIMIT %d) ORDER BY timestamp ASC",
			selectCols, selectCols, maxRows,
		)
		dl.logf("loader", "LoadChartData: Executing incremental query for %s: timestamp >= %v", ticker, lower)
		rows, err = db.Query(query, lower, closeAt)
	} else {
		// The cap keeps the newest rows, then the chart still receives them oldest-first.
		// A plain ASC limit charts the start of a long session.
		query := fmt.Sprintf(
			"SELECT %s FROM (SELECT %s FROM ticker_data WHERE timestamp >= ? AND timestamp <= ? ORDER BY timestamp DESC LIMIT %d) ORDER BY timestamp ASC",
			selectCols, selectCols, maxRows,
		)
		dl.logf("loader", "LoadChartData: Executing query for %s: %s", ticker, query)
		rows, err = db.Query(query, openAt, closeAt)
	}
	if err != nil {
		dl.logf("error", "LoadChartData: Query failed for %s: %v", ticker, err)
		// Check if table exists
		tableCheckQuery := "SELECT name FROM sqlite_master WHERE type='table' AND name='ticker_data'"
		tableRows, tableErr := db.Query(tableCheckQuery)
		if tableErr == nil {
			hasTable := tableRows.Next()
			tableRows.Close()
			dl.pool.Discard(dbPath)
			if !hasTable {
				dl.logf("error", "LoadChartData: Table 'ticker_data' does not exist in database for %s", ticker)
				return nil, 0, fmt.Errorf("table 'ticker_data' does not exist: %w", err)
			}
		}
		dl.pool.Discard(dbPath)
		return nil, 0, fmt.Errorf("failed to query: %w", err)
	}
	defer rows.Close()
	dl.logf("loader", "LoadChartData: Query executed successfully for %s, scanning rows...", ticker)

	// One float slice per column. SQL NULL is stored as NaN and later encoded as JSON null.
	capHint := maxRows
	if capHint <= 0 {
		capHint = 256
	}
	result := make(map[string]ChartSeries, len(requiredColumns))
	for _, col := range requiredColumns {
		if existingColumns[col] {
			result[col] = make(ChartSeries, 0, capHint)
		} else {
			result[col] = ChartSeries{}
		}
	}

	nCols := len(existingRequiredColumns)
	holders := make([]sql.NullFloat64, nCols)
	valuePtrs := make([]interface{}, nCols)
	for i := range holders {
		valuePtrs[i] = &holders[i]
	}

	rowCount := 0
	for rows.Next() {
		if err := rows.Scan(valuePtrs...); err != nil {
			rows.Close()
			dl.pool.Discard(dbPath)
			return nil, 0, fmt.Errorf("failed to scan row: %w", err)
		}
		for i, col := range existingRequiredColumns {
			if holders[i].Valid && !math.IsNaN(holders[i].Float64) && !math.IsInf(holders[i].Float64, 0) {
				// A level field stored as 0 by an older build is the vendor
				// placeholder, not a price: mask it to NaN so the chart shows a
				// gap rather than a level at 0. Spot gets the same treatment for
				// any value <= 0 (D6).
				result[col] = append(result[col], chartValue(col, holders[i].Float64))
			} else {
				result[col] = append(result[col], math.NaN())
			}
		}
		rowCount++
	}

	if err := rows.Err(); err != nil {
		dl.logf("error", "LoadChartData: Error iterating rows for %s: %v", ticker, err)
		dl.pool.Discard(dbPath)
		return nil, 0, fmt.Errorf("error iterating rows: %w", err)
	}

	if rowCount == 0 {
		dl.logf("loader", "LoadChartData: WARNING - Query returned 0 rows for %s on %s (table exists but is empty)", ticker, dateStr)
	} else {
		dl.logf("loader", "LoadChartData: Successfully loaded %d rows for %s on %s (skipped profiles_blob)", rowCount, ticker, dateStr)
		// Log timestamp count for debugging
		if timestamps, ok := result["timestamp"]; ok {
			dl.logf("loader", "LoadChartData: Result contains %d timestamps for %s", len(timestamps), ticker)
		} else {
			dl.logf("error", "LoadChartData: WARNING - Result does not contain 'timestamp' key for %s", ticker)
		}
	}

	dl.logf("loader", "LoadChartData: [END] Returning data for %s with %d timestamps", ticker, len(result["timestamp"]))
	return result, outOfSession, nil
}

// sessionBounds returns the 09:30-16:00 ET window (13:00 on an early close) for
// date as unix seconds, widened by the same clock-skew slack the ingest gate
// accepts. Rows stamped outside it belong to another session.
func sessionBounds(date time.Time) (float64, float64) {
	return utils.SessionBoundsWithSkew(date)
}

// countOutOfSession counts rows whose timestamp falls before the open or after
// the close. A folder can hold another session's bars; this is how many.
func countOutOfSession(db *sql.DB, openAt, closeAt float64) (int, error) {
	var n int
	err := db.QueryRow(
		"SELECT count(*) FROM ticker_data WHERE timestamp < ? OR timestamp > ?",
		openAt, closeAt,
	).Scan(&n)
	return n, err
}

// LoadBarsMissingMajorLevels returns the timestamps whose major call or put
// gamma column is still empty, oldest first. The fill pass writes only these
// bars, so re-running it after an intraday recovery picks up the rows that
// recovery created and leaves every bar it already filled alone.
type missingMajorRow struct {
	ts   float64
	call bool
	put  bool
}

// missingMajorRows returns every in-session row and which major columns are
// still empty. A day whose table lacks either column treats that side as
// missing for every row; the fill pass creates the column and fills it.
func (dl *DataLoader) missingMajorRows(ticker string, date time.Time) ([]missingMajorRow, error) {
	dbPath := dl.getDBPath(ticker, date)
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to check file existence: %w", err)
	}
	db, err := dl.pool.GetConnection(dbPath, true) // Read-only
	if err != nil {
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to get connection: %w", err)
	}
	defer dl.pool.Release(dbPath, db)
	columns, err := dl.tableColumnsCached(db, dbPath, []string{"major_call_gamma", "major_put_gamma"})
	if err != nil {
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to read columns: %w", err)
	}
	callExpr, putExpr := "NULL", "NULL"
	hasCall, hasPut := columns["major_call_gamma"], columns["major_put_gamma"]
	if hasCall {
		callExpr = "major_call_gamma"
	}
	if hasPut {
		putExpr = "major_put_gamma"
	}
	clause := "1=1"
	if hasCall && hasPut {
		clause = "(major_call_gamma IS NULL OR major_call_gamma = 0 OR major_put_gamma IS NULL OR major_put_gamma = 0)"
	}
	openTime, closeTime := utils.MarketOpenCloseTimes(date)
	openAt, closeAt := float64(openTime.Unix()), float64(closeTime.Unix())
	query := fmt.Sprintf("SELECT timestamp, %s, %s FROM ticker_data WHERE timestamp >= ? AND timestamp <= ? AND "+clause+" ORDER BY timestamp ASC", callExpr, putExpr)
	rows, err := db.Query(query, openAt, closeAt)
	if err != nil {
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to query empty major levels: %w", err)
	}
	defer rows.Close()
	var out []missingMajorRow
	for rows.Next() {
		var ts, call, put sql.NullFloat64
		if err := rows.Scan(&ts, &call, &put); err != nil {
			dl.pool.Discard(dbPath)
			return nil, fmt.Errorf("failed to scan timestamp: %w", err)
		}
		if !ts.Valid {
			continue
		}
		row := missingMajorRow{ts: ts.Float64, call: true, put: true}
		if hasCall {
			row.call = !call.Valid || call.Float64 == 0
		}
		if hasPut {
			row.put = !put.Valid || put.Float64 == 0
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to read empty major level timestamps: %w", err)
	}
	return out, nil
}

// LoadBarsMissingMajorLevels returns the timestamps whose major call or put
// gamma column is still empty, oldest first. The fill pass writes only these
// bars, so re-running it after an intraday recovery picks up the rows that
// recovery created and leaves every bar it already filled alone.
func (dl *DataLoader) LoadBarsMissingMajorLevels(ticker string, date time.Time) (ChartSeries, error) {
	rows, err := dl.missingMajorRows(ticker, date)
	if err != nil {
		return nil, err
	}
	out := make(ChartSeries, 0, len(rows))
	for _, row := range rows {
		if row.call || row.put {
			out = append(out, row.ts)
		}
	}
	return out, nil
}

// LoadMissingMajorSides reports which sides of each timestamp still need a
// level, so a dry run can count only rows the write guard will touch.
func (dl *DataLoader) LoadMissingMajorSides(ticker string, date time.Time) (map[float64]bool, map[float64]bool, error) {
	rows, err := dl.missingMajorRows(ticker, date)
	if err != nil {
		return nil, nil, err
	}
	callMissing := make(map[float64]bool)
	putMissing := make(map[float64]bool)
	for _, row := range rows {
		if row.call {
			callMissing[row.ts] = true
		}
		if row.put {
			putMissing[row.ts] = true
		}
	}
	return callMissing, putMissing, nil
}

// LoadTickerData loads only the columns needed for main window ticker table display
// CRITICAL: Skips profiles_blob to prevent massive memory usage
// Loads: timestamp, spot, zero_gamma, major_pos_vol, major_neg_vol
// Does NOT use query cache (ticker data changes frequently)
// Returns only the latest values (last row) for efficient main window display
func (dl *DataLoader) LoadTickerData(ticker string, date time.Time) (map[string]interface{}, error) {
	dateStr := date.Format("2006-01-02")

	dbPath := dl.getDBPath(ticker, date)
	dl.logf("loader", "LoadTickerData: Checking database path for %s on %s: %s", ticker, dateStr, dbPath)

	// Check if file exists - return empty data if it doesn't
	fileInfo, err := os.Stat(dbPath)
	if os.IsNotExist(err) {
		dl.logf("loader", "LoadTickerData: Database file does not exist for %s: %s", ticker, dbPath)
		emptyData := make(map[string]interface{})
		emptyData["timestamp"] = []interface{}{}
		emptyData["spot"] = []interface{}{}
		emptyData["zero_gamma"] = []interface{}{}
		emptyData["major_pos_vol"] = []interface{}{}
		emptyData["major_neg_vol"] = []interface{}{}
		return emptyData, nil
	}
	if err != nil {
		dl.logf("error", "LoadTickerData: Error checking file existence for %s: %v", ticker, err)
		return nil, fmt.Errorf("failed to check file existence: %w", err)
	}
	dl.logf("loader", "LoadTickerData: Database file exists for %s: %s (size: %d bytes)", ticker, dbPath, fileInfo.Size())

	// Get connection
	db, err := dl.pool.GetConnection(dbPath, true) // Read-only
	if err != nil {
		dl.logf("error", "LoadTickerData: Failed to get connection for %s: %v", ticker, err)
		return nil, fmt.Errorf("failed to get connection: %w", err)
	}
	defer dl.pool.Release(dbPath, db)
	dl.logf("loader", "LoadTickerData: Got database connection for %s", ticker)

	// No checkpoint needed here: WAL readers always see committed data
	// (each read starts a fresh snapshot of the latest committed state)

	// Only load columns needed for main window (explicitly exclude profiles_blob)
	requiredColumns := []string{
		"timestamp",
		"spot",
		"zero_gamma",
		"major_pos_vol", // Positive gamma
		"major_neg_vol", // Negative gamma
	}
	// Each scalar's owning-endpoint time, written beside the value (D2 display).
	// A field's age must come from the endpoint that wrote it, not from the
	// newest sample. These are optional: an older file has none, and the row
	// time is used as the fallback.
	scalarColumns := []string{"spot", "zero_gamma", "major_pos_vol", "major_neg_vol"}

	existingColumns, err := dl.tableColumnsCached(db, dbPath, requiredColumns)
	if err != nil {
		dl.logf("error", "LoadTickerData: Failed to get existing columns for %s: %v", ticker, err)
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to get existing columns: %w", err)
	}

	// Filter to only include columns that exist
	existingRequiredColumns := make([]string, 0)
	for _, col := range requiredColumns {
		if existingColumns[col] {
			existingRequiredColumns = append(existingRequiredColumns, col)
		} else {
			dl.logf("loader", "LoadTickerData: Column %s does not exist in table for %s, will return empty array", col, ticker)
		}
	}

	// If no columns exist (or only timestamp), return empty data
	if len(existingRequiredColumns) == 0 || (len(existingRequiredColumns) == 1 && existingRequiredColumns[0] == "timestamp") {
		dl.logf("loader", "LoadTickerData: No required columns exist in table for %s, returning empty data", ticker)
		emptyData := make(map[string]interface{})
		for _, col := range requiredColumns {
			emptyData[col] = []interface{}{}
		}
		return emptyData, nil
	}

	// Each scalar's owner time is optional: a file written before D2 display has
	// no "<field>_ts" column. Add the ones that exist to the projection so the
	// scan stays positional; a missing one leaves that field on the row time.
	tsColumns := make(map[string]int, len(scalarColumns))
	for _, field := range scalarColumns {
		name := field + "_ts"
		if !existingColumns[name] {
			continue
		}
		tsColumns[field] = len(existingRequiredColumns)
		existingRequiredColumns = append(existingRequiredColumns, name)
	}

	// A row outside the session belongs to another date, not this folder. It is
	// not this session's latest value, so count it and leave it out.
	openAt, closeAt := sessionBounds(date)
	outOfSession, err := countOutOfSession(db, openAt, closeAt)
	if err != nil {
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to count out-of-session rows: %w", err)
	}

	// Build SELECT statement with only existing required columns, ordered by timestamp DESC, limit 1
	// This gets the latest in-session row efficiently
	selectCols := strings.Join(existingRequiredColumns, ", ")
	query := fmt.Sprintf("SELECT %s FROM ticker_data WHERE timestamp >= ? AND timestamp <= ? ORDER BY timestamp DESC LIMIT 1", selectCols)
	dl.logf("loader", "LoadTickerData: Executing query for %s: %s", ticker, query)

	// Query only the latest row
	rows, err := db.Query(query, openAt, closeAt)
	if err != nil {
		dl.logf("error", "LoadTickerData: Query failed for %s: %v", ticker, err)
		// Check if table exists
		tableCheckQuery := "SELECT name FROM sqlite_master WHERE type='table' AND name='ticker_data'"
		tableRows, tableErr := db.Query(tableCheckQuery)
		if tableErr == nil {
			hasTable := tableRows.Next()
			tableRows.Close()
			dl.pool.Discard(dbPath)
			if !hasTable {
				dl.logf("error", "LoadTickerData: Table 'ticker_data' does not exist in database for %s", ticker)
				return nil, fmt.Errorf("table 'ticker_data' does not exist: %w", err)
			}
		}
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to query: %w", err)
	}

	// Initialize result map with only required columns
	result := make(map[string]interface{})
	for _, col := range requiredColumns {
		result[col] = []interface{}{}
	}

	// Scan the latest row, then CLOSE rows before any follow-up queries.
	// The connection pool allows one connection per file, so a second query
	// while rows is still open would deadlock waiting for the connection.
	var values []interface{}
	haveRow := rows.Next()
	if haveRow {
		values = make([]interface{}, len(existingRequiredColumns))
		valuePtrs := make([]interface{}, len(existingRequiredColumns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			rows.Close()
			dl.pool.Discard(dbPath)
			dl.logf("error", "LoadTickerData: Failed to scan row for %s: %v", ticker, err)
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}
	}
	iterErr := rows.Err()
	rows.Close()
	if iterErr != nil {
		dl.logf("error", "LoadTickerData: Error iterating rows for %s: %v", ticker, iterErr)
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("error iterating rows: %w", iterErr)
	}

	if !haveRow {
		dl.logf("loader", "LoadTickerData: No rows found for %s on %s", ticker, dateStr)
		result["out_of_session"] = outOfSession
		return result, nil
	}

	// The newest row's own timestamp, used as the as-of time for every field
	// that carries a value from that row.
	var rowTS float64
	if idx := indexOf(existingRequiredColumns, "timestamp"); idx >= 0 {
		if f, ok := values[idx].(float64); ok {
			rowTS = f
		}
	}

	// Add to result - only for columns that exist and were queried. A level
	// field stored as 0 by an older build reads back as NULL, the same "missing"
	// the new ingest path writes, so the main window shows "—" not a fake level.
	// A field's own as-of timestamp is reported in "<field>_asof" so the UI can
	// show its age.
	missing := make([]string, 0, 4)
	for i, col := range existingRequiredColumns {
		if col == "timestamp" {
			result[col] = []interface{}{values[i]}
			continue
		}
		// A "<field>_ts" column is not a value: it is the owner time handled
		// below, so skip it in the value loop.
		if strings.HasSuffix(col, "_ts") {
			continue
		}
		v := values[i]
		if f, ok := v.(float64); ok {
			if lv := chartValue(col, f); math.IsNaN(lv) {
				v = nil
			}
		}
		result[col] = []interface{}{v}
		if v != nil {
			// D2 display: a field's age is its OWN endpoint's time, not the
			// newest sample's. Fall back to the row time only when the file has
			// no per-field time for it.
			asof := rowTS
			if idx, ok := tsColumns[col]; ok {
				if ts, ok := values[idx].(float64); ok && ts > 0 {
					asof = ts
				}
			}
			result[col+"_asof"] = []interface{}{asof}
		} else {
			missing = append(missing, col)
		}
	}

	// For a field that is NULL in the newest row, look back for the last non-null
	// value, but only if it is recent (≤ MainWindowFallbackMaxAge). The value and
	// its OWN timestamp are returned together in "<field>_asof", so the UI shows
	// the real age; a fallback older than the window is dropped and the field
	// stays null rather than pretending a stale number is current.
	for _, col := range missing {
		fieldCol := sanitizeFieldName(col)
		filter := fieldCol + " IS NOT NULL"
		if col == SpotField {
			filter += " AND " + fieldCol + " > 0"
		} else if IsLevelField(col) {
			// Legacy placeholder zeros are not values; skip them in the search
			// instead of returning a masked zero as the newest non-null row.
			filter += " AND " + fieldCol + " <> 0"
		}
		_, hasOwnerTS := tsColumns[col]
		var val, rowValue, ownerValue sql.NullFloat64
		if hasOwnerTS {
			tsCol := sanitizeFieldName(col + "_ts")
			q := fmt.Sprintf("SELECT %s, timestamp, %s FROM ticker_data WHERE %s AND timestamp >= ? AND timestamp <= ? ORDER BY timestamp DESC LIMIT 1",
				fieldCol, tsCol, filter)
			if err := db.QueryRow(q, openAt, closeAt).Scan(&val, &rowValue, &ownerValue); err != nil {
				continue
			}
		} else {
			q := fmt.Sprintf("SELECT %s, timestamp FROM ticker_data WHERE %s AND timestamp >= ? AND timestamp <= ? ORDER BY timestamp DESC LIMIT 1",
				fieldCol, filter)
			if err := db.QueryRow(q, openAt, closeAt).Scan(&val, &rowValue); err != nil {
				continue
			}
		}
		if !val.Valid || !rowValue.Valid {
			continue
		}
		// A stored level 0 is the vendor placeholder, not a value; it cannot be
		// the fallback either. Neither can a non-positive spot (D6).
		if math.IsNaN(chartValue(col, val.Float64)) {
			continue
		}
		// A fallback value's age is its own owner timestamp when present, not
		// the newer row that happened to lack it.
		asof := rowValue.Float64
		if hasOwnerTS && ownerValue.Valid && ownerValue.Float64 > 0 {
			asof = ownerValue.Float64
		}
		if rowTS-asof > MainWindowFallbackMaxAge {
			dl.logf("loader", "LoadTickerData: %s %s fallback is %.0fs old, dropped", ticker, col, rowTS-asof)
			continue
		}
		result[col] = []interface{}{val.Float64}
		result[col+"_asof"] = []interface{}{asof}
	}

	result["out_of_session"] = outOfSession
	if outOfSession > 0 {
		dl.logf("loader", "LoadTickerData: %s on %s has %d out-of-session row(s), excluded", ticker, dateStr, outOfSession)
	}

	dl.logf("loader", "LoadTickerData: Successfully loaded latest row for %s on %s (skipped profiles_blob)", ticker, dateStr)
	return result, nil
}

func chartColumns() []string {
	return []string{
		"timestamp",
		"spot",
		"zero_gamma",
		"major_pos_vol",
		"major_neg_vol",
		"major_long_gamma",
		"major_short_gamma",
		"major_positive",
		"major_negative",
		"major_pos_oi",
		"major_neg_oi",
		// Collected already; exposed so the UI can plot them.
		"sum_gex_vol",
		"sum_gex_oi",
		"major_call_gamma",
		"major_put_gamma",
		// Orderflow series. Stored but not plotted by default.
		"zgr",
		"ocvr",
		"net_dex",
		"agg_dex",
		"gexoflow",
	}
}

func emptyChartSeries() map[string]ChartSeries {
	cols := chartColumns()
	out := make(map[string]ChartSeries, len(cols))
	for _, col := range cols {
		out[col] = ChartSeries{}
	}
	return out
}

// tableColumnsCached returns column names for a database file.
// The list is remembered once it covers every column the caller needs.
func (dl *DataLoader) tableColumnsCached(db *sql.DB, path string, needed []string) (map[string]bool, error) {
	dl.colMu.RLock()
	cols, ok := dl.columnCache[path]
	dl.colMu.RUnlock()
	if ok && columnsCover(cols, needed) {
		return cols, nil
	}

	cols, err := tableColumns(db)
	if err != nil {
		return nil, err
	}
	if columnsCover(cols, needed) {
		dl.colMu.Lock()
		if dl.columnCache == nil {
			dl.columnCache = make(map[string]map[string]bool)
		}
		dl.columnCache[path] = cols
		dl.colMu.Unlock()
	}
	return cols, nil
}

func columnsCover(cols map[string]bool, needed []string) bool {
	for _, name := range needed {
		if !cols[name] {
			return false
		}
	}
	return true
}

// migrateFile drops the redundant timestamp indexes the first time a file is opened.
func (dl *DataLoader) migrateFile(path string) {
	dl.colMu.Lock()
	if dl.migrated == nil {
		dl.migrated = make(map[string]struct{})
	}
	if _, done := dl.migrated[path]; done {
		dl.colMu.Unlock()
		return
	}
	dl.colMu.Unlock()

	db, err := sql.Open("sqlite", SQLiteURI(path))
	if err != nil {
		return
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.ExecContext(ctx, "PRAGMA busy_timeout=10000")
	if _, err = conn.ExecContext(ctx, `DROP INDEX IF EXISTS idx_timestamp_desc`); err != nil {
		return
	}
	if _, err = conn.ExecContext(ctx, `DROP INDEX IF EXISTS idx_timestamp_asc`); err != nil {
		return
	}

	dl.colMu.Lock()
	dl.migrated[path] = struct{}{}
	dl.colMu.Unlock()
}

// ProfileSnapshot is one stored sample. Profiles maps an endpoint name to that
// endpoint's raw JSON. Chart loads do not use this.
type ProfileSnapshot struct {
	Timestamp float64  `json:"timestamp"`
	Spot      *float64 `json:"spot,omitempty"`
	ZeroGamma *float64 `json:"zero_gamma,omitempty"`
	// Level columns copied from the chart row. A recovered ladder payload
	// carries strikes but not the major-level scalars, so a standalone profile
	// of a recovered-only day drew no level marks without these.
	MajorPosVol     *float64                   `json:"major_pos_vol,omitempty"`
	MajorNegVol     *float64                   `json:"major_neg_vol,omitempty"`
	MajorLongGamma  *float64                   `json:"major_long_gamma,omitempty"`
	MajorShortGamma *float64                   `json:"major_short_gamma,omitempty"`
	MajorPositive   *float64                   `json:"major_positive,omitempty"`
	MajorNegative   *float64                   `json:"major_negative,omitempty"`
	MajorPosOI      *float64                   `json:"major_pos_oi,omitempty"`
	MajorNegOI      *float64                   `json:"major_neg_oi,omitempty"`
	Profiles        map[string]json.RawMessage `json:"profiles"`
	Legacy          bool                       `json:"legacy,omitempty"`
	Missing         bool                       `json:"missing,omitempty"`
	// LayerTS is, per endpoint, the timestamp of the row actually served.
	// LayerSeen is, per endpoint, the newest vendor timestamp recorded in
	// endpoint_seen (MGT-010), advanced even when the ladder was unchanged. A
	// layer whose `at` is far past LayerSeen has stopped being collected, not
	// merely stopped changing, and the UI greys it.
	LayerTS   map[string]float64 `json:"layer_ts,omitempty"`
	LayerSeen map[string]float64 `json:"layer_seen,omitempty"`
}

// snapshotLevelColumns are the chart scalars a standalone profile can draw as
// level marks, in a stable select/scan order.
var snapshotLevelColumns = []string{
	SpotField,
	"zero_gamma",
	"major_pos_vol",
	"major_neg_vol",
	"major_long_gamma",
	"major_short_gamma",
	"major_positive",
	"major_negative",
	"major_pos_oi",
	"major_neg_oi",
}

// levelSelectColumns filters the snapshot level columns to those the file has.
func levelSelectColumns(cols map[string]bool) []string {
	out := make([]string, 0, len(snapshotLevelColumns))
	for _, name := range snapshotLevelColumns {
		if cols[name] {
			out = append(out, name)
		}
	}
	return out
}

// setLevel copies one scanned chart column onto the snapshot using the same
// zero/placeholder rules as the chart read path.
func (s *ProfileSnapshot) setLevel(field string, v float64) {
	if field == SpotField {
		if spotMissing(v) {
			return
		}
	} else {
		v = levelValue(field, v)
		if math.IsNaN(v) {
			return
		}
	}
	value := v
	switch field {
	case SpotField:
		s.Spot = &value
	case "zero_gamma":
		s.ZeroGamma = &value
	case "major_pos_vol":
		s.MajorPosVol = &value
	case "major_neg_vol":
		s.MajorNegVol = &value
	case "major_long_gamma":
		s.MajorLongGamma = &value
	case "major_short_gamma":
		s.MajorShortGamma = &value
	case "major_positive":
		s.MajorPositive = &value
	case "major_negative":
		s.MajorNegative = &value
	case "major_pos_oi":
		s.MajorPosOI = &value
	case "major_neg_oi":
		s.MajorNegOI = &value
	}
}

// LoadProfile reads one snapshot. The sibling profile file wins. A namespaced
// profiles_blob is the fallback for rows written before that file existed.
// A ladder stored as deltas is rebuilt from the last full copy, at most
// profileKeyframeEvery rows back.
func (dl *DataLoader) LoadProfile(ticker string, date time.Time, at *float64, endpoints []string) (*ProfileSnapshot, error) {
	empty := &ProfileSnapshot{Profiles: map[string]json.RawMessage{}, Missing: true}
	filteredRequest := len(endpoints) > 0
	endpoints = cleanEndpointNames(endpoints)
	if filteredRequest && len(endpoints) == 0 {
		// A request supplied only invalid endpoint names must not fall back to
		// "no filter" and return every ladder.
		return empty, nil
	}
	dbPath := dl.getDBPath(ticker, date)
	openAt, closeAt := sessionBounds(date)
	profileAt := at
	if profileAt == nil {
		profileAt = &closeAt
	} else if *profileAt > closeAt {
		clamped := closeAt
		profileAt = &clamped
	}
	profilePath := ProfileDBPath(dbPath)
	if info, err := os.Stat(profilePath); err == nil && info.Size() > 0 {
		snap, err := dl.loadProfileFile(profilePath, profileAt, endpoints, openAt)
		if err != nil {
			return nil, err
		}
		if snap != nil {
			dl.attachChartLevels(snap, dbPath)
			return snap, nil
		}
		if len(endpoints) > 0 {
			return &ProfileSnapshot{Profiles: map[string]json.RawMessage{}}, nil
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to check profile file: %w", err)
	}

	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return empty, nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to check file existence: %w", err)
	}

	db, err := dl.pool.GetConnection(dbPath, true)
	if err != nil {
		return nil, fmt.Errorf("failed to get connection: %w", err)
	}
	defer dl.pool.Release(dbPath, db)

	cols, err := tableColumns(db)
	if err != nil {
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to get columns: %w", err)
	}
	if !cols["profiles_blob"] {
		return empty, nil
	}

	selectCols := []string{"timestamp", "profiles_blob"}
	levelCols := levelSelectColumns(cols)
	selectCols = append(selectCols, levelCols...)
	query := "SELECT " + strings.Join(selectCols, ", ") +
		" FROM ticker_data WHERE profiles_blob IS NOT NULL AND length(profiles_blob) > 0" +
		" AND timestamp >= ? AND timestamp <= ?"
	upper := closeAt
	if at != nil && *at < upper {
		upper = *at
	}
	if upper < openAt {
		return empty, nil
	}
	args := []interface{}{openAt, upper}
	query += " ORDER BY timestamp DESC LIMIT 1"

	row := db.QueryRow(query, args...)
	var ts sql.NullFloat64
	var blob []byte
	levelValues := make([]sql.NullFloat64, len(levelCols))
	dest := []interface{}{&ts, &blob}
	for i := range levelValues {
		dest = append(dest, &levelValues[i])
	}
	if err := row.Scan(dest...); err != nil {
		if err == sql.ErrNoRows {
			return empty, nil
		}
		dl.pool.Discard(dbPath)
		return nil, fmt.Errorf("failed to read profile: %w", err)
	}

	zr, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, fmt.Errorf("failed to decompress profile: %w", err)
	}
	defer zr.Close()
	var profiles map[string]json.RawMessage
	if err := json.NewDecoder(zr).Decode(&profiles); err != nil {
		return nil, fmt.Errorf("failed to decode profile: %w", err)
	}
	if profiles == nil {
		profiles = map[string]json.RawMessage{}
	}
	legacy := profilesAreLegacy(profiles)
	if len(endpoints) > 0 && !legacy {
		profiles = pickProfiles(profiles, endpoints)
	}

	snap := &ProfileSnapshot{
		Profiles: profiles,
		Legacy:   legacy,
	}
	if ts.Valid {
		snap.Timestamp = ts.Float64
	}
	for i, name := range levelCols {
		if levelValues[i].Valid {
			snap.setLevel(name, levelValues[i].Float64)
		}
	}
	return snap, nil
}

// loadProfileFile reads each selected endpoint as of at.
// An empty list reads every endpoint in the file.
// Each endpoint keeps its own latest row, then deltas are applied back to the
// last full ladder. A nil snapshot means the file has no rows for the request.
func (dl *DataLoader) loadProfileFile(path string, at *float64, endpoints []string, minTS float64) (*ProfileSnapshot, error) {
	db, err := dl.pool.GetConnection(path, true)
	if err != nil {
		return nil, fmt.Errorf("failed to get profile connection: %w", err)
	}
	defer dl.pool.Release(path, db)
	names := endpoints
	if len(names) == 0 {
		var listErr error
		names, listErr = listProfileEndpoints(db, at)
		if listErr != nil {
			dl.pool.Discard(path)
			return nil, fmt.Errorf("failed to list profile endpoints: %w", listErr)
		}
	}
	profiles := map[string]json.RawMessage{}
	layerTS := map[string]float64{}
	var ts float64
	seen := false
	for _, name := range names {
		if !endpointNameOK(name) {
			continue
		}
		body, rowTS, _, err := dl.profileAtCached(path, db, name, at)
		if err != nil {
			dl.pool.Discard(path)
			return nil, err
		}
		if body == nil || rowTS < minTS {
			continue
		}
		profiles[name] = json.RawMessage(dl.profileWithPriors(path, db, name, rowTS, body))
		layerTS[name] = rowTS
		if !seen || rowTS > ts {
			ts = rowTS
			seen = true
		}
	}
	if len(profiles) == 0 {
		return nil, nil
	}
	layerSeen := readEndpointSeen(db)
	if len(layerSeen) > 0 {
		// Only endpoints served for this request should drive the stale-layer
		// note; a disabled/leftover endpoint in endpoint_seen must not flag it.
		filtered := make(map[string]float64, len(profiles))
		for name := range profiles {
			if v, ok := layerSeen[name]; ok {
				filtered[name] = v
			}
		}
		layerSeen = filtered
	}
	return &ProfileSnapshot{
		Timestamp: ts,
		Profiles:  profiles,
		Legacy:    profilesAreLegacy(profiles),
		LayerTS:   layerTS,
		LayerSeen: layerSeen,
	}, nil
}

// readEndpointSeen returns endpoint -> newest vendor timestamp from the
// endpoint_seen table (MGT-010). A file written before that table has none, and
// the result is empty: the UI then shows the layer's age as unknown.
func readEndpointSeen(db *sql.DB) map[string]float64 {
	rows, err := db.Query(`SELECT endpoint, vendor_ts FROM endpoint_seen`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var ep string
		var v float64
		if err := rows.Scan(&ep, &v); err != nil {
			return out
		}
		out[ep] = v
	}
	return out
}

// Lookbacks the ladder rows carry, newest first, matching the API order.
// Classic strikes carry 1, 5, 10, 15 and 30 minutes. The greek ladders carry
// 5, 15 and 30 minutes.
var (
	profileClassicLookbacks = []int{60, 300, 600, 900, 1800}
	profileGreekLookbacks   = []int{300, 900, 1800}
)

// ladderShape describes how a stored endpoint payload is laid out. valueIndex
// is the value the lookbacks repeat; priorIndex is where the lookbacks sit in
// the row the API returns.
type ladderShape struct {
	key        string
	valueIndex int
	priorIndex int
	lookbacks  []int
	finalWidth int
}

var profileLadderShapes = []ladderShape{
	{key: "mini_contracts", valueIndex: 3, priorIndex: 4, lookbacks: profileGreekLookbacks, finalWidth: 7},
	{key: "strikes", valueIndex: 1, priorIndex: 3, lookbacks: profileClassicLookbacks, finalWidth: 4},
}

// profileWithPriors puts the lookback dots back on a ladder that was stored
// without them. The rows served to a window keep the shape the API returns, so
// the client needs no special case. A legacy payload already has its own
// lookbacks and is returned untouched.
func (dl *DataLoader) profileWithPriors(path string, db profileQuery, endpoint string, rowTS float64, body []byte) []byte {
	// (prior filling unchanged)
	if rowTS <= 0 {
		return body
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return body
	}
	changed := false
	for _, shape := range profileLadderShapes {
		rows, ok := decodeRows(obj[shape.key])
		if !ok || ladderHasPriors(rows, profileLadderValues[shape.key]) {
			continue
		}
		ladders := make([]map[string]float64, 0, len(shape.lookbacks))
		for _, offset := range shape.lookbacks {
			target := rowTS - float64(offset)
			if target <= 0 {
				break
			}
			prev, prevTS, _, err := dl.profileAtCached(path, db, endpoint, &target)
			if err != nil || prev == nil {
				break
			}
			// MGT-017: only use a prior row that is close to the target. After a
			// gap, the nearest row at or before target can be far earlier; drawing
			// it as "5 minutes ago" would be an hour-old dot under a 5-minute
			// label. Accept within offset/2, otherwise stop adding priors.
			if target-prevTS > float64(offset)/2 {
				break
			}
			values, ok := ladderValues(prev, shape.key, shape.valueIndex)
			if !ok {
				break
			}
			ladders = append(ladders, values)
		}
		if len(ladders) == 0 {
			continue
		}
		obj[shape.key] = priorRows(rows, shape, ladders)
		changed = true
	}
	if !changed {
		return body
	}
	return marshalObject(obj)
}

// ladderHasPriors reports whether the rows already carry lookback values. A
// legacy row is wider than the trimmed width.
func ladderHasPriors(rows []json.RawMessage, trimmedWidth int) bool {
	if len(rows) == 0 {
		return false
	}
	var values []json.RawMessage
	if json.Unmarshal(rows[0], &values) != nil {
		return false
	}
	return len(values) > trimmedWidth
}

// ladderValues reads one value per strike out of a stored ladder.
func ladderValues(body []byte, key string, index int) (map[string]float64, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return nil, false
	}
	rows, ok := decodeRows(obj[key])
	if !ok {
		return nil, false
	}
	out := make(map[string]float64, len(rows))
	for _, row := range rows {
		token, ok := strikeToken(row)
		if !ok {
			continue
		}
		var values []json.RawMessage
		if json.Unmarshal(row, &values) != nil || len(values) <= index {
			continue
		}
		value, err := strconv.ParseFloat(string(compact(values[index])), 64)
		if err != nil {
			continue
		}
		out[token] = value
	}
	return out, true
}

// priorRows writes the restored lookbacks into each row, padded to the width
// the API returns so every client index keeps its meaning.
func priorRows(rows []json.RawMessage, shape ladderShape, ladders []map[string]float64) json.RawMessage {
	out := make([]json.RawMessage, len(rows))
	for i, row := range rows {
		out[i] = row
		token, ok := strikeToken(row)
		if !ok {
			continue
		}
		priors := make([]float64, 0, len(ladders))
		for _, values := range ladders {
			value, found := values[token]
			if !found {
				break
			}
			priors = append(priors, value)
		}
		if len(priors) == 0 {
			continue
		}
		var values []json.RawMessage
		if json.Unmarshal(row, &values) != nil {
			continue
		}
		encoded, err := json.Marshal(priors)
		if err != nil {
			continue
		}
		for len(values) < shape.priorIndex {
			values = append(values, json.RawMessage("0"))
		}
		if len(values) == shape.priorIndex {
			values = append(values, json.RawMessage(encoded))
		} else {
			values[shape.priorIndex] = json.RawMessage(encoded)
		}
		for len(values) < shape.finalWidth {
			values = append(values, json.RawMessage("null"))
		}
		out[i] = joinRows(values)
	}
	return joinRows(out)
}

func (dl *DataLoader) attachChartLevels(snap *ProfileSnapshot, chartPath string) {
	if _, err := os.Stat(chartPath); err != nil {
		return
	}
	db, err := dl.pool.GetConnection(chartPath, true)
	if err != nil {
		return
	}
	defer dl.pool.Release(chartPath, db)
	cols, err := tableColumns(db)
	if err != nil || !cols["timestamp"] {
		return
	}
	selectCols := levelSelectColumns(cols)
	if len(selectCols) == 0 {
		return
	}
	values := make([]sql.NullFloat64, len(selectCols))
	dest := make([]interface{}, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	// The ladder timestamp can land between two one-second scalar rows, so
	// take the last row at or before it. The ten second window keeps a ladder
	// from borrowing a spot from hours earlier when the day has a gap.
	err = db.QueryRow(
		"SELECT "+strings.Join(selectCols, ", ")+" FROM ticker_data WHERE timestamp <= ? AND timestamp >= ? ORDER BY timestamp DESC LIMIT 1",
		snap.Timestamp,
		snap.Timestamp-10,
	).Scan(dest...)
	if err != nil {
		return
	}
	for i, name := range selectCols {
		if values[i].Valid {
			snap.setLevel(name, values[i].Float64)
		}
	}
}

func gunzipBytes(blob []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

// DecompressFillPayload returns the JSON bytes behind a stored fill payload.
// It is the exported seam over gunzipBytes for callers outside this package
// (the backfill golden tests): the gzip framing is the storage detail that
// internal/database chose when it wrote the row, so the knowledge of how to undo
// it stays beside the writer instead of being duplicated in a test.
func DecompressFillPayload(blob []byte) ([]byte, error) {
	return gunzipBytes(blob)
}

func cleanEndpointNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] || !endpointNameOK(name) {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func endpointNameOK(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func pickProfiles(profiles map[string]json.RawMessage, endpoints []string) map[string]json.RawMessage {
	keep := map[string]bool{}
	for _, name := range endpoints {
		keep[name] = true
	}
	out := map[string]json.RawMessage{}
	for name, payload := range profiles {
		if keep[name] {
			out[name] = payload
		}
	}
	return out
}

// profilesAreLegacy reports a blob saved before ladders were stored per endpoint.
// Those rows keep one strikes array at the top instead of an object per endpoint.
func profilesAreLegacy(profiles map[string]json.RawMessage) bool {
	if len(profiles) == 0 {
		return false
	}
	for _, raw := range profiles {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			return false
		}
	}
	return true
}

func (dl *DataLoader) getDBPath(ticker string, date time.Time) string {
	dl.settingsMu.RLock()
	dataDir := ""
	if dl.settings != nil {
		dataDir = dl.settings.DataDirectory
	}
	dl.settingsMu.RUnlock()
	return DBPath(dataDir, ticker, date, dl.debugPrint, "loader")
}

// Close closes all connections
// Ensures WAL files are checkpointed and cleaned up
func (dl *DataLoader) Close() error {
	dl.debugPrint("DataLoader: Closing connection pool", "loader")

	// Close connection pool (this will checkpoint WAL and close all connections)
	if err := dl.pool.Close(); err != nil {
		return fmt.Errorf("failed to close connection pool: %w", err)
	}

	dl.debugPrint("DataLoader: Closed successfully", "loader")
	return nil
}
