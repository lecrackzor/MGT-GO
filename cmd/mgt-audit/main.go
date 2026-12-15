// Command mgt-audit is a read-only audit of the MGT-GO data corpus.
//
// It walks "<prefix> MM.DD.YYYY" day folders and reports, per day and per
// ticker, what the files actually contain: row counts, vendor placeholder-zero
// counts, the largest in-session gap, rows stamped outside the session,
// duplicate and non-monotonic timestamps, cross-date contamination, the
// profile endpoints present, and whether a delta chain has no keyframe in reach.
//
// Every file is opened immutable (`file://…?immutable=1`): the tool cannot
// write to the archive even by mistake, and it never creates a folder or a
// table. Output is one JSON document to --out or stdout.
//
// This is the instrument later fixes are measured against; its numbers are
// meant to be re-runnable, not remembered.
package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Embed IANA timezone database for Windows compatibility

	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// ladderScanLimit mirrors the loader's widest keyframe search. A chain longer
// than this cannot be rebuilt, which is the keyframe_missing condition.
const ladderScanLimit = 20000

// gapWarnMs is the widest in-session hole (or head/tail shortfall) that still
// counts as normal feed jitter. Live samples arrive every few seconds and the
// archive covers the full session; five minutes is 75 missed sample intervals.
const gapWarnMs int64 = 5 * 60 * 1000

// basisPairs are the futures/cash ticker pairs whose daily mean basis the audit
// reports. MGT-027 found that classic_zero carries no contract, expiry or basis
// field, so the basis has to be derived: futures.spot - cash.spot on rows that
// share a timestamp.
var basisPairs = [][2]string{
	{"ES_SPX", "SPX"},
	{"NQ_NDX", "NDX"},
}

// basisRollThreshold is how far the daily mean basis may move from the previous
// day with a basis before the day is flagged possible_roll. A quarterly roll
// steps the ES/NDX basis by tens of points; ordinary day-to-day drift is well
// under a point (ES_SPX was +0.57 from 12-01 to 12-02).
const basisRollThreshold = 5.0

// FileReport is one database file's audit.
type FileReport struct {
	Ticker          string           `json:"ticker"`
	Kind            string           `json:"kind"` // "chart" or "profiles"
	Rows            int64            `json:"rows"`
	RowsPerETHour   float64          `json:"rows_per_et_hour,omitempty"`
	ZeroGammaCount  int64            `json:"zero_gamma_count"`
	MajorZeroCount  int64            `json:"major_zero_count,omitempty"`
	MaxGapMs        int64            `json:"max_gap_ms"`
	HeadGapMs       int64            `json:"head_gap_ms"`
	TailGapMs       int64            `json:"tail_gap_ms"`
	OutOfSession    int64            `json:"out_of_session"`
	Duplicates      int64            `json:"duplicates"`
	NonMonotonic    int64            `json:"non_monotonic"`
	CrossDate       bool             `json:"cross_date"`
	CrossDateRows   int64            `json:"cross_date_rows,omitempty"`
	NullCounts      map[string]int64 `json:"null_counts,omitempty"`
	SourceCounts    map[string]int64 `json:"source_counts,omitempty"`
	Endpoints       []string         `json:"endpoints,omitempty"`
	EndpointRows    map[string]int64 `json:"endpoint_rows,omitempty"`
	EndpointFill    map[string]int64 `json:"endpoint_fill_rows,omitempty"`
	EndpointFill2   map[string]int64 `json:"endpoint_fill2_rows,omitempty"`
	FirstEndpointTS float64          `json:"first_endpoint_ts,omitempty"`
	LastEndpointTS  float64          `json:"last_endpoint_ts,omitempty"`
	KeyframeMissing int              `json:"keyframe_missing,omitempty"`
	AllValuesNull   int64            `json:"all_values_null,omitempty"`
	Error           string           `json:"error,omitempty"`
}

// Summary is the whole-run roll-up: totals per ticker and the days with
// warnings, so the report answers "what is wrong and where" without a scan of
// every day object.
type Summary struct {
	Tickers     []TickerSummary `json:"tickers"`
	DaysWarning []string        `json:"days_with_warnings"`
	FoldersNoDB []string        `json:"folders_with_no_db"`
}

// TickerSummary is one ticker's totals across the run.
type TickerSummary struct {
	Ticker          string `json:"ticker"`
	Files           int    `json:"files"`
	Rows            int64  `json:"rows"`
	ZeroGammaCount  int64  `json:"zero_gamma_count"`
	OutOfSession    int64  `json:"out_of_session"`
	CrossDateFiles  int    `json:"cross_date_files"`
	KeyframeMissing int    `json:"keyframe_missing"`
	ErrorFiles      int    `json:"error_files"`
}

// Report is the whole audit: the per-day objects plus the summary.
type Report struct {
	Summary Summary     `json:"summary"`
	Days    []DayReport `json:"days"`
}

// DayReport groups the files of one day folder.
type DayReport struct {
	Date  string       `json:"date"`
	Files []FileReport `json:"files"`
	// Error records a folder that could not be read. It is a warning, not an
	// empty folder: the day was not audited.
	Error string `json:"error,omitempty"`
	// hasAnyDB records that the folder held a chart or profile database before
	// the --ticker filter. A filtered-out day is not an empty folder.
	hasAnyDB bool
	// Basis is one entry per futures/cash pair whose two files both exist that
	// day. It is only computed when both tickers pass --ticker, so a filtered
	// run does not silently compare a pair it was told to ignore.
	Basis []BasisReport `json:"basis,omitempty"`

	// dir is the folder this day was read from. The folder prefix is not fixed
	// ("Tickers " today, but dayFolders accepts any), so the basis pass uses the
	// real path rather than rebuilding a name from the date.
	dir string
}

// BasisReport is the daily mean of futures.spot - cash.spot for one pair.
type BasisReport struct {
	Futures  string  `json:"futures"`
	Cash     string  `json:"cash"`
	Mean     float64 `json:"mean"`
	Min      float64 `json:"min"`
	Max      float64 `json:"max"`
	Shared   int64   `json:"shared_timestamps"`
	PrevMean float64 `json:"prev_mean,omitempty"`
	Delta    float64 `json:"delta_from_prev,omitempty"`
	// PossibleRoll is set when |delta_from_prev| exceeds basisRollThreshold,
	// which is what a quarterly contract roll looks like in the derived series.
	PossibleRoll bool   `json:"possible_roll,omitempty"`
	Note         string `json:"note,omitempty"`
}

func main() {
	dataDir := flag.String("data", "", "the folder that holds the \"<prefix> MM.DD.YYYY\" day folders (required)")
	tickers := flag.String("ticker", "", "comma-separated tickers to include (default: all)")
	fromStr := flag.String("from", "", "first day to include, YYYY-MM-DD (inclusive)")
	toStr := flag.String("to", "", "last day to include, YYYY-MM-DD (inclusive)")
	out := flag.String("out", "", "write the JSON report here instead of stdout")
	workers := flag.Int("workers", 0, "day folders audited in parallel (default: min(8, NumCPU))")
	flag.Parse()

	if strings.TrimSpace(*dataDir) == "" {
		fmt.Fprintln(os.Stderr, "usage: mgt-audit --data <parent of day folders> [--ticker A,B] [--from YYYY-MM-DD] [--to YYYY-MM-DD] [--out report.json]")
		os.Exit(2)
	}

	from, to, err := parseRange(*fromStr, *toStr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "date range:", err)
		os.Exit(2)
	}

	folders, err := dayFolders(*dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read data dir:", err)
		os.Exit(2)
	}

	want := tickerFilter(*tickers)
	selected := make([]dayFolder, 0, len(folders))
	for _, folder := range folders {
		if !from.IsZero() && folder.date.Before(from) {
			continue
		}
		if !to.IsZero() && folder.date.After(to) {
			continue
		}
		selected = append(selected, folder)
	}

	// Audit day folders in parallel: each folder is independent and every file
	// is opened read-only, so there is no shared state. Results are written to
	// their slot by index, so the report stays in date order.
	reports := make([]DayReport, len(selected))
	n := *workers
	if n <= 0 {
		n = runtime.NumCPU()
		if n > 8 {
			n = 8
		}
	}
	if n > len(selected) && len(selected) > 0 {
		n = len(selected)
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < n; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				reports[i] = auditDay(selected[i], want)
			}
		}()
	}
	for i := range selected {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	// The basis needs both files of a pair, so it is computed here rather than
	// inside the per-folder worker. Reports are in date order, so the previous
	// day's mean for each pair is simply the last one seen.
	fillBasis(reports, want)

	report := Report{Summary: buildSummary(reports), Days: reports}
	blob, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "encode:", err)
		os.Exit(2)
	}
	blob = append(blob, '\n')
	if *out != "" {
		if err := os.WriteFile(*out, blob, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "write report:", err)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "wrote %s: %d day folders, %d tickers, %d days with warnings\n",
			*out, len(reports), len(report.Summary.Tickers), len(report.Summary.DaysWarning))
		return
	}
	os.Stdout.Write(blob)
}

// fillBasis adds a BasisReport for each pair whose both tickers pass the filter
// and whose two files exist that day, then marks a day possible_roll when its
// mean moved more than basisRollThreshold from the previous day that had a
// basis for the same pair.
//
// days must be in ascending date order; the walk relies on that.
func fillBasis(days []DayReport, want func(string) bool) {
	prev := map[string]float64{}    // pair key -> previous mean
	prevDate := map[string]string{} // pair key -> previous date
	for i := range days {
		folder := days[i].dir
		if folder == "" {
			continue
		}
		for _, pair := range basisPairs {
			futures, cash := pair[0], pair[1]
			if !want(futures) || !want(cash) {
				continue
			}
			futPath := filepath.Join(folder, futures+".db")
			cashPath := filepath.Join(folder, cash+".db")
			if !fileExists(futPath) || !fileExists(cashPath) {
				continue
			}
			mean, min, max, shared, err := dailyBasis(futPath, cashPath, days[i].Date)
			if err != nil {
				days[i].Basis = append(days[i].Basis, BasisReport{
					Futures: futures, Cash: cash, Note: "skipped: " + err.Error(),
				})
				continue
			}
			b := BasisReport{
				Futures: futures, Cash: cash,
				Mean: round4(mean), Min: round4(min), Max: round4(max),
				Shared: shared,
			}
			key := futures + "/" + cash
			if pm, ok := prev[key]; ok {
				b.PrevMean = round4(pm)
				b.Delta = round4(mean - pm)
				if math.Abs(mean-pm) > basisRollThreshold {
					b.PossibleRoll = true
					b.Note = fmt.Sprintf("mean basis moved %.2f from %s (threshold %.1f)",
						mean-pm, prevDate[key], basisRollThreshold)
				}
			}
			prev[key] = mean
			prevDate[key] = days[i].Date
			days[i].Basis = append(days[i].Basis, b)
		}
	}
}

// dailyBasis returns the mean, min and max of futures.spot - cash.spot over the
// timestamps the two files share, plus how many rows matched.
//
// Only rows where both spots are present and non-zero count: a zero spot is not
// a price, so including it would tilt the mean by the whole index level. Rows
// are joined on the exact timestamp, which is how the two files are written
// (same poll, same vendor timestamp).
func dailyBasis(futuresPath, cashPath, dateStr string) (mean, min, max float64, shared int64, err error) {
	// Restrict both legs to this date's session (with the loader's skew): a
	// stray out-of-session row on one leg would shift the mean or mask a roll.
	et := utils.GetMarketTimezone()
	day, err := time.ParseInLocation("2006-01-02", dateStr, et)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("invalid basis date %q", dateStr)
	}
	openTime, closeTime := utils.MarketOpenCloseTimes(day)
	openS, closeS := float64(openTime.Unix())-60, float64(closeTime.Unix())+60
	fdb, err := database.NewDBConnection(futuresPath)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer fdb.Close()
	cdb, err := database.NewDBConnection(cashPath)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer cdb.Close()

	cash, err := spotByTimestamp(cdb, openS, closeS)
	if err != nil {
		return 0, 0, 0, 0, err
	}

	rows, err := fdb.Query(`SELECT timestamp, spot FROM ticker_data WHERE spot IS NOT NULL AND timestamp >= ? AND timestamp <= ? ORDER BY timestamp ASC`, openS, closeS)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer rows.Close()

	sum := 0.0
	min, max = math.Inf(1), math.Inf(-1)
	for rows.Next() {
		var ts, spot float64
		if err := rows.Scan(&ts, &spot); err != nil {
			return 0, 0, 0, 0, err
		}
		if spot <= 0 {
			continue
		}
		c, ok := cash[ts]
		if !ok || c <= 0 {
			continue
		}
		d := spot - c
		sum += d
		shared++
		min = math.Min(min, d)
		max = math.Max(max, d)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, 0, 0, err
	}
	if shared == 0 {
		return 0, 0, 0, 0, fmt.Errorf("no shared timestamps with a non-zero spot")
	}
	return sum / float64(shared), min, max, shared, nil
}

// spotByTimestamp reads a chart file's non-null spots keyed by the exact
// vendor timestamp. Truncating to whole seconds collapsed sub-second samples.
func spotByTimestamp(db *sql.DB, openS, closeS float64) (map[float64]float64, error) {
	if ok, err := tableExists(db, "ticker_data"); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("no ticker_data table")
	}
	rows, err := db.Query(`SELECT timestamp, spot FROM ticker_data WHERE spot IS NOT NULL AND timestamp >= ? AND timestamp <= ?`, openS, closeS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[float64]float64)
	for rows.Next() {
		var ts, spot float64
		if err := rows.Scan(&ts, &spot); err != nil {
			return nil, err
		}
		out[ts] = spot
	}
	return out, rows.Err()
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// round4 keeps the JSON readable without losing the sub-point precision that
// separates a real roll from ordinary drift.
func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// buildSummary rolls the day objects up per ticker and lists the days that need
// a second look, plus day folders that hold no database at all.
func buildSummary(days []DayReport) Summary {
	type acc struct {
		files, crossDateFiles, keyframeMissing, errorFiles int
		rows, zeroGamma, outOfSession                      int64
	}
	byTicker := make(map[string]*acc)
	warn := map[string]struct{}{}
	noDB := make([]string, 0)

	for _, day := range days {
		if day.Error == "" && !day.hasAnyDB && len(day.Files) == 0 {
			noDB = append(noDB, day.Date)
			continue
		}
		if day.Error == "" && len(day.Files) == 0 {
			// Every database in this folder was filtered out by --ticker; the
			// folder is not empty.
			continue
		}
		dayWarn := day.Error != ""
		// A basis that jumped is a warning too: it means the futures contract
		// probably rolled and the derived series needs a second look.
		for _, b := range day.Basis {
			if b.PossibleRoll || strings.HasPrefix(b.Note, "skipped:") {
				dayWarn = true
			}
		}
		for _, f := range day.Files {
			if f.Error != "" || f.CrossDate || f.OutOfSession > 0 || f.NonMonotonic > 0 ||
				f.Duplicates > 0 || f.KeyframeMissing > 0 || f.AllValuesNull > 0 {
				dayWarn = true
			}
			// A chart that stopped early or never filled is a warning even
			// when every row it does have is valid; A3 measures head/tail gaps
			// separately from the internal maximum.
			if f.Kind == "chart" && (f.Rows == 0 || f.MaxGapMs > gapWarnMs ||
				f.HeadGapMs > gapWarnMs || f.TailGapMs > gapWarnMs) {
				dayWarn = true
			}
			// A keyframe miss lives only in a profiles file, but it is the
			// ticker's, so accumulate it before the chart-only skip. It used to
			// be skipped with everything else under f.Kind != "chart", leaving
			// the summary count permanently 0 (A1).
			if f.KeyframeMissing > 0 {
				a := byTicker[f.Ticker]
				if a == nil {
					a = &acc{}
					byTicker[f.Ticker] = a
				}
				a.keyframeMissing += f.KeyframeMissing
			}
			// Only chart files are the per-ticker session data. A profiles file
			// shares the ticker name but holds ladders, so counting it here would
			// double the ticker's file total. Its errors still belong to the
			// ticker, so count them before the skip.
			if f.Error != "" {
				a := byTicker[f.Ticker]
				if a == nil {
					a = &acc{}
					byTicker[f.Ticker] = a
				}
				a.errorFiles++
			}
			if f.Kind != "chart" {
				continue
			}
			a := byTicker[f.Ticker]
			if a == nil {
				a = &acc{}
				byTicker[f.Ticker] = a
			}
			a.files++
			a.rows += f.Rows
			a.zeroGamma += f.ZeroGammaCount
			a.outOfSession += f.OutOfSession
			if f.CrossDate {
				a.crossDateFiles++
			}
		}
		if dayWarn {
			warn[day.Date] = struct{}{}
		}
	}

	sum := Summary{FoldersNoDB: noDB}
	for date := range warn {
		sum.DaysWarning = append(sum.DaysWarning, date)
	}
	sort.Strings(sum.DaysWarning)
	for ticker, a := range byTicker {
		sum.Tickers = append(sum.Tickers, TickerSummary{
			Ticker:          ticker,
			Files:           a.files,
			Rows:            a.rows,
			ZeroGammaCount:  a.zeroGamma,
			OutOfSession:    a.outOfSession,
			CrossDateFiles:  a.crossDateFiles,
			KeyframeMissing: a.keyframeMissing,
			ErrorFiles:      a.errorFiles,
		})
	}
	sort.Slice(sum.Tickers, func(i, j int) bool { return sum.Tickers[i].Ticker < sum.Tickers[j].Ticker })
	return sum
}

func parseRange(fromStr, toStr string) (time.Time, time.Time, error) {
	var from, to time.Time
	if strings.TrimSpace(fromStr) != "" {
		t, err := utils.ParseDateInET(fromStr)
		if err != nil {
			return from, to, fmt.Errorf("--from %q: %w", fromStr, err)
		}
		from = t
	}
	if strings.TrimSpace(toStr) != "" {
		t, err := utils.ParseDateInET(toStr)
		if err != nil {
			return from, to, fmt.Errorf("--to %q: %w", toStr, err)
		}
		to = t
	}
	return from, to, nil
}

// tickerFilter returns a predicate. An empty pattern accepts every ticker.
func tickerFilter(patterns string) func(string) bool {
	patterns = strings.TrimSpace(patterns)
	if patterns == "" {
		return func(string) bool { return true }
	}
	// Comma-separated exact names, a bare prefix, or a glob with *.
	parts := strings.Split(patterns, ",")
	return func(ticker string) bool {
		for _, raw := range parts {
			pattern := strings.TrimSpace(raw)
			if pattern == "" {
				continue
			}
			if strings.Contains(pattern, "*") {
				if globMatch(pattern, ticker) {
					return true
				}
				continue
			}
			if ticker == pattern {
				return true
			}
		}
		return false
	}
}

// globMatch is a minimal '*' matcher: '*' matches any run of characters.
func globMatch(pattern, s string) bool {
	// Split on '*' and require each piece in order.
	pieces := strings.Split(pattern, "*")
	if len(pieces) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, pieces[0]) {
		return false
	}
	s = s[len(pieces[0]):]
	for i := 1; i < len(pieces); i++ {
		piece := pieces[i]
		if piece == "" {
			if i == len(pieces)-1 {
				return true
			}
			continue
		}
		idx := strings.Index(s, piece)
		if idx < 0 {
			return false
		}
		s = s[idx+len(piece):]
	}
	// A trailing literal piece must consume the rest of the string; otherwise
	// "*SPX" would match "SPXFOO" and "A*B" would match "AXBYB".
	return s == ""
}

type dayFolder struct {
	path  string
	date  time.Time
	dateS string
}

// auditDay audits one day folder: every <T>.db and <T>.profiles.db that passes
// the ticker filter.
func auditDay(folder dayFolder, want func(string) bool) DayReport {
	day := DayReport{Date: folder.dateS, Files: []FileReport{}, dir: folder.path}
	entries, err := os.ReadDir(folder.path)
	if err != nil {
		day.Error = err.Error()
		return day
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lowerName := strings.ToLower(name)
		full := filepath.Join(folder.path, name)
		switch {
		case strings.HasSuffix(lowerName, ".profiles.db"):
			day.hasAnyDB = true
			ticker := name[:len(name)-len(".profiles.db")]
			if !want(ticker) {
				continue
			}
			day.Files = append(day.Files, auditProfiles(full, ticker))
		case strings.HasSuffix(lowerName, ".db"):
			day.hasAnyDB = true
			ticker := name[:len(name)-len(".db")]
			if !want(ticker) {
				continue
			}
			day.Files = append(day.Files, auditChart(full, ticker, folder))
		}
	}
	sort.Slice(day.Files, func(i, j int) bool { return day.Files[i].Ticker < day.Files[j].Ticker })
	return day
}

// dayFolders finds the "<prefix> MM.DD.YYYY" folders under root. The prefix
// folder itself (e.g. "Tickers") does not match and is skipped.
func dayFolders(root string) ([]dayFolder, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	loc := utils.GetMarketTimezone()
	out := make([]dayFolder, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || !isDayFolderName(entry.Name()) {
			continue
		}
		date, err := time.ParseInLocation("01.02.2006", entry.Name()[len(entry.Name())-10:], loc)
		if err != nil {
			continue
		}
		out = append(out, dayFolder{
			path:  filepath.Join(root, entry.Name()),
			date:  date,
			dateS: date.Format("2006-01-02"),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].date.Before(out[j].date) })
	return out, nil
}

// isDayFolderName reports a trailing " MM.DD.YYYY" suffix.
func isDayFolderName(name string) bool {
	if len(name) < 11 || name[len(name)-11] != ' ' {
		return false
	}
	for _, r := range name[len(name)-10:] {
		if r != '.' && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// sessionBounds returns the 09:30-16:00 ET window (13:00 on an early close) in
// unix seconds for a folder's date.
func sessionBounds(date time.Time) (float64, float64) {
	openAt, closeAt := utils.MarketOpenCloseTimes(date)
	return float64(openAt.Unix()), float64(closeAt.Unix())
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

func columnsOf(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

// auditChart reads one <T>.db and measures it against the folder's session.
func auditChart(path, ticker string, folder dayFolder) FileReport {
	rep := FileReport{Ticker: ticker, Kind: "chart"}
	db, err := database.NewDBConnection(path)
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
	cols, err := columnsOf(db, "ticker_data")
	if err != nil {
		rep.Error = err.Error()
		return rep
	}

	if err := db.QueryRow(`SELECT count(*) FROM ticker_data`).Scan(&rep.Rows); err != nil {
		rep.Error = err.Error()
		return rep
	}

	openAt, closeAt := sessionBounds(folder.date)
	// Out-of-session classification uses the same clock-skew slack as ingest.
	// Gap measures below stay relative to the true session bounds.
	slackOpen, slackClose := utils.SessionBoundsWithSkew(folder.date)
	if err := db.QueryRow(
		`SELECT count(*) FROM ticker_data WHERE timestamp < ? OR timestamp > ?`,
		slackOpen, slackClose,
	).Scan(&rep.OutOfSession); err != nil {
		rep.Error = err.Error()
		return rep
	}

	if cols["zero_gamma"] {
		if err := db.QueryRow(
			`SELECT count(*) FROM ticker_data WHERE timestamp >= ? AND timestamp <= ? AND zero_gamma = 0`,
			openAt, closeAt,
		).Scan(&rep.ZeroGammaCount); err != nil {
			rep.Error = err.Error()
			return rep
		}
	}

	// Rows per ET hour over the session, and how many major_* level fields are
	// a literal 0 (the vendor placeholder, D1 in the review).
	if sessionHours := (closeAt - openAt) / 3600; sessionHours > 0 {
		rep.RowsPerETHour = float64(rep.Rows-rep.OutOfSession) / sessionHours
	}
	majorCols := make([]string, 0, 10)
	for _, name := range []string{
		"major_pos_vol", "major_neg_vol", "major_pos_oi", "major_neg_oi",
		"major_long_gamma", "major_short_gamma", "major_positive", "major_negative",
		"major_call_gamma", "major_put_gamma",
	} {
		if cols[name] {
			majorCols = append(majorCols, name)
		}
	}
	if len(majorCols) > 0 {
		orParts := make([]string, 0, len(majorCols))
		for _, c := range majorCols {
			orParts = append(orParts, c+" = 0")
		}
		q := "SELECT count(*) FROM ticker_data WHERE timestamp >= ? AND timestamp <= ? AND (" +
			strings.Join(orParts, " OR ") + ")"
		if err := db.QueryRow(q, openAt, closeAt).Scan(&rep.MajorZeroCount); err != nil {
			rep.Error = err.Error()
			return rep
		}
	}

	// MGT-018: how many rows came from each source (0 live, 1 intraday, 2 eod).
	// A row written before the column existed has src NULL, reported as "unknown".
	if cols["src"] {
		rep.SourceCounts = map[string]int64{}
		rows, err := db.Query(`SELECT coalesce(src, -1), count(*) FROM ticker_data GROUP BY coalesce(src, -1)`)
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		for rows.Next() {
			var src int64
			var n int64
			if err := rows.Scan(&src, &n); err != nil {
				rows.Close()
				rep.Error = err.Error()
				return rep
			}
			rep.SourceCounts[sourceName(src)] += n
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			rep.Error = err.Error()
			return rep
		}
		rows.Close()
	}

	// NULL counts for the columns a chart and the main window read, and for the
	// two Ninja level columns.
	nullCols := []string{"spot", "zero_gamma", "major_call_gamma", "major_put_gamma"}
	rep.NullCounts = make(map[string]int64, len(nullCols))
	for _, c := range nullCols {
		if !cols[c] {
			continue
		}
		var n int64
		if err := db.QueryRow("SELECT count(*) FROM ticker_data WHERE " + c + " IS NULL").Scan(&n); err != nil {
			rep.Error = err.Error()
			return rep
		}
		rep.NullCounts[c] = n
	}

	// Rows where every value column but the timestamp is NULL: a hole that
	// looks like data on a chart. src is provenance, not a value (MGT-018 runs
	// after the columns existed), so a hole row written by the new ingest — its
	// scalars all dropped, only src=0 — must still count as all-null (A2).
	valueCols := make([]string, 0, len(cols))
	for name := range cols {
		if name == "timestamp" || name == "src" || strings.HasSuffix(name, "_ts") {
			continue
		}
		valueCols = append(valueCols, name)
	}
	if len(valueCols) > 0 {
		conds := make([]string, 0, len(valueCols))
		for _, c := range valueCols {
			conds = append(conds, c+" IS NULL")
		}
		query := "SELECT count(*) FROM ticker_data WHERE " + strings.Join(conds, " AND ")
		if err := db.QueryRow(query).Scan(&rep.AllValuesNull); err != nil {
			rep.Error = err.Error()
			return rep
		}
	} else if err := db.QueryRow("SELECT count(*) FROM ticker_data").Scan(&rep.AllValuesNull); err != nil {
		// A table with only timestamp/src columns has every row all-null.
		rep.Error = err.Error()
		return rep
	}

	if err := db.QueryRow(
		`SELECT COALESCE(SUM(c - 1), 0) FROM (SELECT count(*) AS c FROM ticker_data GROUP BY timestamp HAVING count(*) > 1)`,
	).Scan(&rep.Duplicates); err != nil {
		rep.Error = err.Error()
		return rep
	}
	// Read stored order for the monotonic check. WITHOUT ROWID tables are
	// physically ordered by the timestamp primary key, so only rowid tables
	// can expose unsorted insertion order. The sorted query below would hide
	// that by construction.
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

	loc := utils.GetMarketTimezone()
	var firstInSession, lastInSession float64
	haveInSession := false
	// The folder name is the session date the app wrote into. A row belongs to
	// this session when GetMarketDateForDate(rowET) equals that name; a 07:59
	// next-day pre-open row resolves to this same date and is out_of_session,
	// not misfiled.
	folderMarket := folder.dateS
	foreign := make(map[string]int64) // market date -> rows, for dates != the folder's
	for rows.Next() {
		var ts float64
		if err := rows.Scan(&ts); err != nil {
			rep.Error = err.Error()
			return rep
		}
		et := time.Unix(int64(ts), 0).In(loc)
		if md := utils.GetMarketDateForDate(et).Format("2006-01-02"); md != folderMarket {
			foreign[md]++
		}
		if ts >= openAt && ts <= closeAt {
			if haveInSession {
				if gap := int64((ts - lastInSession) * 1000); gap > rep.MaxGapMs {
					rep.MaxGapMs = gap
				}
			} else {
				firstInSession = ts
			}
			lastInSession, haveInSession = ts, true
		}
	}
	if err := rows.Err(); err != nil {
		rep.Error = err.Error()
		return rep
	}
	// A gap at the head or tail of the session is invisible to the
	// between-rows maximum (A3). A ticker that stopped at 11:00 with no close
	// bar reports a large tail gap here, not just its largest internal gap.
	if haveInSession {
		if head := int64((firstInSession - openAt) * 1000); head > 0 {
			rep.HeadGapMs = head
		}
		if tail := int64((closeAt - lastInSession) * 1000); tail > 0 {
			rep.TailGapMs = tail
		}
	}
	// Any row filed under a different market date is another session's bar.
	for _, n := range foreign {
		rep.CrossDate = true
		rep.CrossDateRows += n
	}
	return rep
}

// Cross-date is decided by the row's market date, not its raw ET date. The
// writer files a sample under GetMarketDateForDate (an 8:30 ET rollover), so a
// 07:59 next-day pre-open snapshot is filed into the same folder on purpose and
// has the folder's market date: it is out_of_session, not cross-date. A row
// whose market date differs from the folder's belongs to another session and is
// cross-date whatever its count — 12.05.2025 holds just the 16:00 close bar and
// one stray from 12-04 and is one of the three cross-date folders in the review.

// auditProfiles reads one <T>.profiles.db: rows per endpoint in the live and
// fill tables, the min/max timestamp in the file, and whether a delta chain has
// no keyframe in reach.
func auditProfiles(path, ticker string) FileReport {
	rep := FileReport{Ticker: ticker, Kind: "profiles"}
	db, err := database.NewDBConnection(path)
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
	rep.EndpointRows = make(map[string]int64)
	rep.EndpointFill = make(map[string]int64)
	rep.EndpointFill2 = make(map[string]int64)
	first, last := 0.0, 0.0
	haveTS := false
	for _, t := range presentTables(live, fill, fill2) {
		counts, err := rowsPerEndpoint(db, t)
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		var n int64
		for ep, cnt := range counts {
			n += cnt
			endpoints[ep] = struct{}{}
			switch t {
			case "endpoint_profile":
				rep.EndpointRows[ep] = cnt
			case "endpoint_profile_fill":
				rep.EndpointFill[ep] = cnt
			default:
				rep.EndpointFill2[ep] = cnt
			}
		}
		rep.Rows += n

		var mn, mx sql.NullFloat64
		if err := db.QueryRow("SELECT min(timestamp), max(timestamp) FROM "+t).Scan(&mn, &mx); err != nil {
			rep.Error = err.Error()
			return rep
		}
		if mn.Valid && mx.Valid {
			if !haveTS {
				first, last, haveTS = mn.Float64, mx.Float64, true
			} else {
				if mn.Float64 < first {
					first = mn.Float64
				}
				if mx.Float64 > last {
					last = mx.Float64
				}
			}
		}
	}
	if haveTS {
		rep.FirstEndpointTS = first
		rep.LastEndpointTS = last
	}
	for ep := range endpoints {
		rep.Endpoints = append(rep.Endpoints, ep)
	}
	sort.Strings(rep.Endpoints)
	if live {
		n, err := missingKeyframes(db, "endpoint_profile")
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		rep.KeyframeMissing += n
	}
	if fill {
		// The legacy fill table has no chain column; use the per-endpoint
		// newest-window check the live table uses.
		n, err := missingKeyframes(db, "endpoint_profile_fill")
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		rep.KeyframeMissing += n
	}
	if fill2 {
		n, err := missingFillKeyframes(db, "endpoint_profile_fill2")
		if err != nil {
			rep.Error = err.Error()
			return rep
		}
		rep.KeyframeMissing += n
	}
	return rep
}

// rowsPerEndpoint returns the row count for each endpoint in table.
func rowsPerEndpoint(db *sql.DB, table string) (map[string]int64, error) {
	rows, err := db.Query(`SELECT endpoint, count(*) FROM ` + table + ` GROUP BY endpoint`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var ep string
		var n int64
		if err := rows.Scan(&ep, &n); err != nil {
			return nil, err
		}
		out[ep] = n
	}
	return out, rows.Err()
}

// sourceName maps a ticker_data.src value to its label for the report.
func sourceName(src int64) string {
	switch src {
	case 0:
		return "live"
	case 1:
		return "intraday"
	case 2:
		return "eod"
	default:
		return "unknown"
	}
}

func presentTables(live, fill, fill2 bool) []string {
	out := make([]string, 0, 3)
	if live {
		out = append(out, "endpoint_profile")
	}
	if fill {
		out = append(out, "endpoint_profile_fill")
	}
	if fill2 {
		out = append(out, "endpoint_profile_fill2")
	}
	return out
}

func endpointNames(db *sql.DB, table string) ([]string, error) {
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

// missingKeyframes counts live endpoints whose newest ladderScanLimit rows are
// all deltas, so the ladder cannot be rebuilt.
func missingKeyframes(db *sql.DB, table string) (int, error) {
	eps, err := endpointNames(db, table)
	if err != nil {
		return 0, err
	}
	missing := 0
	for _, ep := range eps {
		ok, err := hasKeyframe(db, table, ep)
		if err != nil {
			return 0, err
		}
		if !ok {
			missing++
		}
	}
	return missing, nil
}

func hasKeyframe(db *sql.DB, table, endpoint string) (bool, error) {
	limit := ladderScanLimit
	if table == "endpoint_profile_fill" {
		// The loader's profileFillLegacyAt only looks back this many rows, so
		// the legacy fill table must be audited with the same window.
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
	return scanned == 0, nil
}

// missingFill2Keyframes counts fill2 chains whose oldest row is a delta. A
// writer chunk opens each chain with a full ladder and holds at most 41 rows,
// inside the loader's 42-row window; a chain starting on a delta therefore has
// no reachable keyframe.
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
			return 0, fmt.Errorf("fill2 %s/%d: %w", endpoint, chain, err)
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
