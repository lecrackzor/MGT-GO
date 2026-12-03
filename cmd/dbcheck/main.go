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

	_ "modernc.org/sqlite"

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
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			full := filepath.Join(folder.path, name)
			var rep fileReport
			switch {
			case strings.HasSuffix(name, ".profiles.db"):
				ticker := strings.TrimSuffix(name, ".profiles.db")
				rep = auditProfiles(full, ticker, folder)
			case strings.HasSuffix(name, ".db"):
				ticker := strings.TrimSuffix(name, ".db")
				rep = auditChart(full, ticker, folder)
			default:
				continue
			}
			if rep.Error != "" || rep.CrossDate || rep.OutOfSession > 0 {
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

// sessionBounds returns the 09:30-16:00 ET window (13:00 on an early close) as
// unix seconds. A row outside it belongs to another session.
func sessionBounds(date time.Time) (float64, float64) {
	openAt, closeAt := utils.MarketOpenCloseTimes(date)
	return float64(openAt.Unix()), float64(closeAt.Unix())
}

func openReadOnly(path string) (*sql.DB, error) {
	return sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro", path))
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

	openAt, closeAt := sessionBounds(folder.date)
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

	rows, err := db.Query(`SELECT timestamp FROM ticker_data ORDER BY timestamp ASC`)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	defer rows.Close()
	var prev float64
	havePrev := false
	for rows.Next() {
		var ts float64
		if err := rows.Scan(&ts); err != nil {
			rep.Error = err.Error()
			return rep
		}
		if havePrev && ts <= prev {
			rep.NonMonotonic++
		}
		prev, havePrev = ts, true
		if time.Unix(int64(ts), 0).In(loc).Format("2006-01-02") != folder.dateS {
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
	if live {
		reps, err := endpointsOf(db, "endpoint_profile")
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		for _, ep := range reps {
			endpoints[ep] = struct{}{}
		}
		if rep.LadderKeyframeMissing, err = missingKeyframes(db); err != nil {
			rep.Error = err.Error()
			return rep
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
	for ep := range endpoints {
		rep.Endpoints = append(rep.Endpoints, ep)
	}
	sort.Strings(rep.Endpoints)

	for _, table := range []string{"endpoint_profile", "endpoint_profile_fill"} {
		if !tableIn(table, live, fill) {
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

func tableIn(name string, live, fill bool) bool {
	if name == "endpoint_profile" {
		return live
	}
	return fill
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

// missingKeyframes counts live endpoints whose delta chain has no full ladder
// within the scan window, so the ladder cannot be rebuilt.
func missingKeyframes(db *sql.DB) (int, error) {
	eps, err := endpointsOf(db, "endpoint_profile")
	if err != nil {
		return 0, err
	}
	missing := 0
	for _, ep := range eps {
		ok, err := hasKeyframe(db, ep)
		if err != nil {
			return 0, err
		}
		if !ok {
			missing++
		}
	}
	return missing, nil
}

func hasKeyframe(db *sql.DB, endpoint string) (bool, error) {
	rows, err := db.Query(
		`SELECT payload FROM endpoint_profile WHERE endpoint = ? ORDER BY timestamp DESC LIMIT ?`,
		endpoint, ladderScanLimit,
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
		if !isProfileDelta(payload) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	// Every row scanned (up to the limit) is a delta: no keyframe in reach.
	return scanned == 0, nil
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
