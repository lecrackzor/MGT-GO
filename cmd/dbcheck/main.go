// Command dbcheck audits a tree of day folders without writing to it.
//
// For every "<prefix> MM.DD.YYYY" folder it inspects each <T>.db (chart rows)
// and <T>.profiles.db (ladders) and prints one JSON object per file, then a
// summary. A day folder can hold rows from another session and nothing else
// notices; this is the check that finds them. It opens every file read-only and
// never creates a directory or a table.
//
// Exit status is non-zero when any file has a cross-date row or an
// out-of-session row, so the command can gate a release.
package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // Embed IANA timezone database for Windows compatibility

	_ "modernc.org/sqlite"

	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// ladderScanLimit mirrors the loader's widen window. A delta chain longer than
// this cannot be resolved into a full ladder, which is the D-07 failure mode.
const ladderScanLimit = 20000

type fileReport struct {
	File                  string   `json:"file"`
	Folder                string   `json:"folder"`
	Ticker                string   `json:"ticker"`
	Date                  string   `json:"date"`
	Kind                  string   `json:"kind"`
	Rows                  int64    `json:"rows"`
	FirstTS               *float64 `json:"first_ts,omitempty"`
	LastTS                *float64 `json:"last_ts,omitempty"`
	FirstET               string   `json:"first_et,omitempty"`
	LastET                string   `json:"last_et,omitempty"`
	OutOfSession          int64    `json:"out_of_session"`
	DuplicateTS           int64    `json:"duplicate_ts"`
	NonMonotonic          int64    `json:"non_monotonic"`
	CrossDate             bool     `json:"cross_date"`
	CrossDateRows         int64    `json:"cross_date_rows,omitempty"`
	Endpoints             []string `json:"endpoints,omitempty"`
	LadderKeyframeMissing int      `json:"ladder_keyframe_missing,omitempty"`
	Error                 string   `json:"error,omitempty"`
}

func main() {
	dataDir := flag.String("data-dir", "", "parent directory that holds the \"<prefix> MM.DD.YYYY\" folders (required)")
	asJSON := flag.Bool("json", true, "emit one JSON object per file (false prints a table)")
	flag.Parse()

	if strings.TrimSpace(*dataDir) == "" {
		if flag.NArg() > 0 {
			*dataDir = flag.Arg(0)
		}
	}
	if strings.TrimSpace(*dataDir) == "" {
		fmt.Fprintln(os.Stderr, "usage: dbcheck --data-dir <parent of day folders>")
		os.Exit(2)
	}

	folders, err := dayFolders(*dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read data dir:", err)
		os.Exit(2)
	}
	if len(folders) == 0 {
		fmt.Fprintf(os.Stderr, "no day folders under %s\n", *dataDir)
		os.Exit(2)
	}

	var reports []fileReport
	problems := 0
	for _, folder := range folders {
		entries, err := os.ReadDir(folder.path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "skip %s: %v\n", folder.path, err)
			// An unreadable folder is unaudited, not clean; a script must not
			// see exit 0 for a run that skipped it.
			problems++
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			lowerName := strings.ToLower(name)
			full := filepath.Join(folder.path, name)
			var rep fileReport
			switch {
			case strings.HasSuffix(lowerName, ".profiles.db"):
				ticker := name[:len(name)-len(".profiles.db")]
				rep = auditProfiles(full, ticker, folder)
			case strings.HasSuffix(lowerName, ".db"):
				ticker := name[:len(name)-len(".db")]
				rep = auditChart(full, ticker, folder)
			default:
				continue
			}
			if rep.Error != "" || rep.CrossDate || rep.OutOfSession > 0 || rep.LadderKeyframeMissing > 0 {
				problems++
			}
			reports = append(reports, rep)
		}
	}

	sort.Slice(reports, func(i, j int) bool {
		if reports[i].Folder != reports[j].Folder {
			return reports[i].Folder < reports[j].Folder
		}
		if reports[i].Ticker != reports[j].Ticker {
			return reports[i].Ticker < reports[j].Ticker
		}
		return reports[i].Kind < reports[j].Kind
	})

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		for _, rep := range reports {
			if err := enc.Encode(rep); err != nil {
				fmt.Fprintln(os.Stderr, "encode:", err)
				os.Exit(2)
			}
		}
	} else {
		printTable(reports)
	}

	crossDate, outOfSession := 0, 0
	for _, rep := range reports {
		if rep.CrossDate {
			crossDate++
		}
		if rep.OutOfSession > 0 {
			outOfSession++
		}
	}
	fmt.Fprintf(os.Stderr, "checked %d files in %d folders: %d cross-date, %d out-of-session, %d problems\n",
		len(reports), len(folders), crossDate, outOfSession, problems)
	if problems > 0 {
		os.Exit(1)
	}
}

type dayFolder struct {
	path  string
	name  string
	date  time.Time
	dateS string
}

// dayFolders finds the "<prefix> MM.DD.YYYY" folders under root.
func dayFolders(root string) ([]dayFolder, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	loc := utils.GetMarketTimezone()
	var out []dayFolder
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		date, ok := parseDayFolder(entry.Name(), loc)
		if !ok {
			continue
		}
		out = append(out, dayFolder{
			path:  filepath.Join(root, entry.Name()),
			name:  entry.Name(),
			date:  date,
			dateS: date.Format("2006-01-02"),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].date.Before(out[j].date) })
	return out, nil
}

// parseDayFolder reads the trailing "MM.DD.YYYY" from a folder name.
func parseDayFolder(name string, loc *time.Location) (time.Time, bool) {
	if len(name) < 11 || name[len(name)-11] != ' ' {
		return time.Time{}, false
	}
	date, err := time.ParseInLocation("01.02.2006", name[len(name)-10:], loc)
	if err != nil {
		return time.Time{}, false
	}
	return date, true
}

func openReadOnly(path string) (*sql.DB, error) {
	// NewDBConnection refuses a live WAL instead of reading it through
	// immutable=1 and silently undercounting committed rows.
	return database.NewDBConnection(path)
}

func tableExists(db *sql.DB, name string) (bool, error) {
	var got string
	err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&got)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// auditChart reads one <T>.db and reports its rows against the folder's session.
func auditChart(path, ticker string, folder dayFolder) fileReport {
	rep := fileReport{File: path, Folder: folder.name, Ticker: ticker, Date: folder.dateS, Kind: "chart"}
	db, err := openReadOnly(path)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	defer db.Close()

	has, err := tableExists(db, "ticker_data")
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	if !has {
		return rep
	}

	if err := db.QueryRow(`SELECT count(*), min(timestamp), max(timestamp) FROM ticker_data`).
		Scan(&rep.Rows, &rep.FirstTS, &rep.LastTS); err != nil {
		rep.Error = err.Error()
		return rep
	}
	loc := utils.GetMarketTimezone()
	if rep.FirstTS != nil {
		rep.FirstET = time.Unix(int64(*rep.FirstTS), 0).In(loc).Format(time.RFC3339)
	}
	if rep.LastTS != nil {
		rep.LastET = time.Unix(int64(*rep.LastTS), 0).In(loc).Format(time.RFC3339)
	}

	// Out-of-session uses the same 60 s clock-skew slack as ingest.
	openAt, closeAt := utils.SessionBoundsWithSkew(folder.date)
	if err := db.QueryRow(
		`SELECT count(*) FROM ticker_data WHERE timestamp < ? OR timestamp > ?`,
		openAt, closeAt,
	).Scan(&rep.OutOfSession); err != nil {
		rep.Error = err.Error()
		return rep
	}
	if err := db.QueryRow(
		`SELECT count(*) FROM (SELECT timestamp FROM ticker_data GROUP BY timestamp HAVING count(*) > 1)`,
	).Scan(&rep.DuplicateTS); err != nil {
		rep.Error = err.Error()
		return rep
	}

	// Stored order is what detects an unsorted write sequence. A sorted query
	// cannot report non-monotonic rows by construction; WITHOUT ROWID tables
	// are physically ordered by their timestamp key, so only rowid tables can
	// expose insertion order.
	withoutRowID, err := tableWithoutRowID(db, "ticker_data")
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	if !withoutRowID {
		orderRows, err := db.Query(`SELECT timestamp FROM ticker_data ORDER BY rowid`)
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		var prevStored float64
		havePrevStored := false
		for orderRows.Next() {
			var ts float64
			if err := orderRows.Scan(&ts); err != nil {
				orderRows.Close()
				rep.Error = err.Error()
				return rep
			}
			if havePrevStored && ts < prevStored {
				rep.NonMonotonic++
			}
			prevStored, havePrevStored = ts, true
		}
		if err := orderRows.Err(); err != nil {
			orderRows.Close()
			rep.Error = err.Error()
			return rep
		}
		orderRows.Close()
	}

	rows, err := db.Query(`SELECT timestamp FROM ticker_data ORDER BY timestamp ASC`)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	defer rows.Close()
	for rows.Next() {
		var ts float64
		if err := rows.Scan(&ts); err != nil {
			rep.Error = err.Error()
			return rep
		}
		// Cross-date is decided by the market date (the writer's 8:30 ET
		// rollover), not the raw ET calendar date. A 07:59 next-day pre-open
		// row belongs to the same market day as its folder.
		if utils.GetMarketDateForDate(time.Unix(int64(ts), 0).In(loc)).Format("2006-01-02") != folder.dateS {
			rep.CrossDateRows++
		}
	}
	if err := rows.Err(); err != nil {
		rep.Error = err.Error()
		return rep
	}
	rep.CrossDate = rep.CrossDateRows > 0
	return rep
}

// auditProfiles reads one <T>.profiles.db and reports its ladders. A live
// endpoint whose newest rows are all deltas with no full ladder in reach cannot
// be rebuilt; that is ladder_keyframe_missing.
func tableWithoutRowID(db *sql.DB, table string) (bool, error) {
	var ddl sql.NullString
	err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&ddl)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.Contains(strings.ToUpper(ddl.String), "WITHOUT ROWID"), nil
}

func auditProfiles(path, ticker string, folder dayFolder) fileReport {
	rep := fileReport{File: path, Folder: folder.name, Ticker: ticker, Date: folder.dateS, Kind: "profiles"}
	db, err := openReadOnly(path)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	defer db.Close()

	endpoints := map[string]struct{}{}
	live, err := tableExists(db, "endpoint_profile")
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	fill, err := tableExists(db, "endpoint_profile_fill")
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	fill2, err := tableExists(db, "endpoint_profile_fill2")
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	if live {
		reps, err := endpointsOf(db, "endpoint_profile")
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		for _, ep := range reps {
			endpoints[ep] = struct{}{}
		}
	}
	if fill {
		reps, err := endpointsOf(db, "endpoint_profile_fill")
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		for _, ep := range reps {
			endpoints[ep] = struct{}{}
		}
	}
	if fill2 {
		reps, err := endpointsOf(db, "endpoint_profile_fill2")
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		for _, ep := range reps {
			endpoints[ep] = struct{}{}
		}
	}
	if rep.LadderKeyframeMissing, err = missingKeyframes(db, live, fill, fill2); err != nil {
		rep.Error = err.Error()
		return rep
	}
	for ep := range endpoints {
		rep.Endpoints = append(rep.Endpoints, ep)
	}
	sort.Strings(rep.Endpoints)

	for _, table := range []string{"endpoint_profile", "endpoint_profile_fill", "endpoint_profile_fill2"} {
		if !tableIn(table, live, fill, fill2) {
			continue
		}
		var n int64
		if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			rep.Error = err.Error()
			return rep
		}
		rep.Rows += n
	}
	return rep
}

func tableIn(name string, live, fill, fill2 bool) bool {
	switch name {
	case "endpoint_profile":
		return live
	case "endpoint_profile_fill":
		return fill
	default:
		return fill2
	}
}

func endpointsOf(db *sql.DB, table string) ([]string, error) {
	rows, err := db.Query("SELECT DISTINCT endpoint FROM " + table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ep string
		if err := rows.Scan(&ep); err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

// missingKeyframes counts live/fill endpoints and fill2 chains whose delta run
// has no full ladder within the scan window, so the ladder cannot be rebuilt.
func missingKeyframes(db *sql.DB, live, fill, fill2 bool) (int, error) {
	missing := 0
	check := func(table string) error {
		eps, err := endpointsOf(db, table)
		if err != nil {
			return err
		}
		for _, ep := range eps {
			ok, err := hasKeyframe(db, table, ep)
			if err != nil {
				return err
			}
			if !ok {
				missing++
			}
		}
		return nil
	}
	if live {
		if err := check("endpoint_profile"); err != nil {
			return 0, err
		}
	}
	if fill {
		// The v1.3.0 fill table has no chain column; its keyframe is the newest
		// full ladder within the loader's window, exactly like the live table.
		if err := check("endpoint_profile_fill"); err != nil {
			return 0, err
		}
	}
	if fill2 {
		n, err := missingFillKeyframes(db, "endpoint_profile_fill2")
		if err != nil {
			return 0, err
		}
		missing += n
	}
	return missing, nil
}

func hasKeyframe(db *sql.DB, table, endpoint string) (bool, error) {
	limit := ladderScanLimit
	if table == "endpoint_profile_fill" {
		// The legacy fill table has no chain column; the loader's
		// profileFillLegacyAt only looks back ProfileFillLegacyScanRows, so a
		// longer keyframe search here reports chains the loader cannot read.
		limit = database.ProfileFillLegacyScanRows
	}
	rows, err := db.Query(
		fmt.Sprintf(`SELECT payload FROM %s WHERE endpoint = ? ORDER BY timestamp DESC LIMIT ?`, table),
		endpoint, limit,
	)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	scanned := 0
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return false, err
		}
		scanned++
		delta, err := payloadIsDelta(payload)
		if err != nil {
			return false, fmt.Errorf("endpoint %s: %w", endpoint, err)
		}
		if !delta {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	// Every row scanned (up to the limit) is a delta: no keyframe in reach.
	return scanned == 0, nil
}

// missingFillKeyframes counts chains whose oldest row is a delta. A writer
// chunk opens each chain with a full ladder and holds at most 41 rows, inside
// the loader's 42-row window; a chain starting on a delta therefore has no
// reachable keyframe. table is one of the fixed fill table names.
func missingFillKeyframes(db *sql.DB, table string) (int, error) {
	rows, err := db.Query(fmt.Sprintf(`
		SELECT f.endpoint, f.chain, f.payload
		FROM %s f
		JOIN (
			SELECT endpoint, chain, MIN(timestamp) AS first_ts
			FROM %s
			GROUP BY endpoint, chain
		) m ON f.endpoint = m.endpoint AND f.chain = m.chain AND f.timestamp = m.first_ts
	`, table, table))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	missing := 0
	for rows.Next() {
		var endpoint string
		var chain int64
		var payload []byte
		if err := rows.Scan(&endpoint, &chain, &payload); err != nil {
			return 0, err
		}
		delta, err := payloadIsDelta(payload)
		if err != nil {
			return 0, fmt.Errorf("%s %s/%d: %w", table, endpoint, chain, err)
		}
		if delta {
			missing++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return missing, nil
}

// payloadIsDelta decompresses a stored ladder and reports whether it is a delta
// against an earlier row. The payload on disk is gzip-framed; unmarshalling the
// raw blob always failed and made the old check treat every row as a keyframe.
func payloadIsDelta(blob []byte) (bool, error) {
	raw, err := database.DecompressFillPayload(blob)
	if err != nil {
		return false, err
	}
	return isProfileDelta(raw), nil
}

// isProfileDelta reports a stored ladder that is a delta against an earlier row.
func isProfileDelta(raw []byte) bool {
	var probe struct {
		D int `json:"_d"`
	}
	return json.Unmarshal(raw, &probe) == nil && probe.D == 1
}

func printTable(reports []fileReport) {
	fmt.Printf("%-22s %-9s %-8s %8s %6s %6s %10s %10s %5s\n",
		"folder date", "ticker", "kind", "rows", "oos", "dup", "nonmono", "crossdate", "kfmiss")
	for _, rep := range reports {
		fmt.Printf("%-22s %-9s %-8s %8d %6d %6d %10d %10v %5d\n",
			rep.Date, rep.Ticker, rep.Kind, rep.Rows, rep.OutOfSession,
			rep.DuplicateTS, rep.NonMonotonic, rep.CrossDate, rep.LadderKeyframeMissing)
	}
}
