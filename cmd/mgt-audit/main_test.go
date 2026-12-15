package main

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// seedChart creates a chart file with the given rows (timestamp, zero_gamma).
func gzipAuditLadder(t *testing.T, raw string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Stored ladders are gzip-framed. The keyframe check must decompress them and
// must cover endpoint_profile_fill2, or a recovered-only day is never audited.
func TestAuditProfilesChecksCompressedKeyframesAndFill2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SPX.profiles.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE endpoint_profile (timestamp REAL, endpoint TEXT, payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE endpoint_profile_fill2 (timestamp REAL, endpoint TEXT, chain INTEGER, payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	delta := gzipAuditLadder(t, `{"_d":1,"_f":2,"n":1}`)
	keyframe := gzipAuditLadder(t, `{"_f":2,"strikes":[]}`)
	for _, ts := range []float64{200, 201} {
		if _, err := db.Exec(`INSERT INTO endpoint_profile VALUES (?, 'classic_zero', ?)`, ts, delta); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill2 VALUES (300, 'classic_zero', 1, ?)`, delta); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill2 VALUES (400, 'classic_zero', 2, ?)`, keyframe); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO endpoint_profile_fill2 VALUES (401, 'classic_zero', 2, ?)`, delta); err != nil {
		t.Fatal(err)
	}
	db.Close()

	rep := auditProfiles(path, "SPX")
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if rep.KeyframeMissing != 2 {
		t.Fatalf("keyframe_missing = %d, want 2 (live chain + fill2 chain 1)", rep.KeyframeMissing)
	}
	if rep.Rows != 5 {
		t.Fatalf("rows = %d, want 5 across live and fill2 tables", rep.Rows)
	}
	if rep.EndpointFill2["classic_zero"] != 3 {
		t.Fatalf("fill2 rows = %d, want 3", rep.EndpointFill2["classic_zero"])
	}
}

func seedChart(t *testing.T, path string, rows []struct{ ts, zg float64 }) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE ticker_data (timestamp REAL PRIMARY KEY, spot REAL, zero_gamma REAL)`); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, zero_gamma) VALUES (?, 7400, ?)`, r.ts, r.zg); err != nil {
			t.Fatal(err)
		}
	}
}

// MGT-001 core: a folder that holds two ET dates is flagged cross_date; rows
// outside the session, placeholder zeros and a gap are all counted; and the
// immutable connection refuses a write.
func TestAuditChartCounts(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	day := time.Date(2026, 1, 23, 0, 0, 0, 0, loc)
	dir := filepath.Join(root, "Tickers "+day.Format("01.02.2006"))

	at := func(h, m, s int) float64 { return float64(time.Date(2026, 1, 23, h, m, s, 0, loc).Unix()) }
	monday := float64(time.Date(2026, 1, 26, 9, 30, 0, 0, loc).Unix())
	// A real second session: Monday bars whose market date is Monday, so the
	// file is cross-date (they are filed under a different market date).
	rows := []struct{ ts, zg float64 }{
		{at(9, 30, 0), 0}, // placeholder zero in session
		{at(9, 30, 30), 0},
		{at(11, 0, 0), 42}, // 90-minute gap after 09:30:30
	}
	const foreignRows = 3
	for i := 0; i < foreignRows; i++ {
		rows = append(rows, struct{ ts, zg float64 }{monday + float64(i), 42})
	}
	seedChart(t, filepath.Join(dir, "SPX.db"), rows)

	folders, err := dayFolders(root)
	if err != nil || len(folders) != 1 {
		t.Fatalf("folders = %+v err = %v", folders, err)
	}
	rep := auditChart(filepath.Join(dir, "SPX.db"), "SPX", folders[0])
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if rep.Rows != 3+int64(foreignRows) {
		t.Fatalf("rows = %d, want %d", rep.Rows, 3+foreignRows)
	}
	if rep.ZeroGammaCount != 2 {
		t.Fatalf("zero_gamma_count = %d, want 2 (the two in-session zeros)", rep.ZeroGammaCount)
	}
	if rep.OutOfSession != int64(foreignRows) {
		t.Fatalf("out_of_session = %d, want %d (the Monday bars)", rep.OutOfSession, foreignRows)
	}
	if !rep.CrossDate {
		t.Fatal("cross_date not detected for a whole second session")
	}
	if rep.CrossDateRows != int64(foreignRows) {
		t.Fatalf("cross_date_rows = %d, want %d", rep.CrossDateRows, foreignRows)
	}
	// 09:30:30 to 11:00:00 is 5,370,000 ms.
	if rep.MaxGapMs != 5370000 {
		t.Fatalf("max_gap_ms = %d, want 5370000", rep.MaxGapMs)
	}

	// The audit must not be able to write: the immutable handle refuses.
	db, err := database.NewDBConnection(filepath.Join(dir, "SPX.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp) VALUES (1)`); err == nil {
		t.Fatal("immutable connection accepted a write")
	}
}

// MGT-001 definition: a 07:59 next-day pre-open row is filed into the previous
// session on purpose (the 8:30 ET rollover), so its MARKET date is the folder's:
// it is out_of_session, NOT cross_date. A row whose market date differs (a
// trailing 16:00 close bar from the prior day, or whole foreign bars) is
// cross_date. This is what separates the 78 stray files from the 3 cross-date
// folders in the review.
func TestAuditPreOpenStrayIsNotCrossDate(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	day := time.Date(2026, 11, 24, 0, 0, 0, 0, loc)
	dir := filepath.Join(root, "Tickers "+day.Format("01.02.2006"))
	rows := []struct{ ts, zg float64 }{
		{float64(time.Date(2026, 11, 24, 10, 0, 0, 0, loc).Unix()), 42},
		// 07:59 pre-open snapshot for the next calendar day: market date 11-24.
		{float64(time.Date(2026, 11, 25, 7, 59, 0, 0, loc).Unix()), 42},
	}
	seedChart(t, filepath.Join(dir, "ES_SPX.db"), rows)

	folders, _ := dayFolders(root)
	rep := auditChart(filepath.Join(dir, "ES_SPX.db"), "ES_SPX", folders[0])
	if rep.CrossDate {
		t.Fatalf("a pre-open next-day stray tripped cross_date: %+v", rep)
	}
	if rep.OutOfSession != 1 {
		t.Fatalf("out_of_session = %d, want 1 (the stray is reported there)", rep.OutOfSession)
	}
}

// A trailing 16:00 close bar from the prior ET day has a different market date
// and IS cross-date — the reason 12.05.2025 is one of the three flagged folders.
func TestAuditPriorDayCloseBarIsCrossDate(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	day := time.Date(2025, 12, 5, 0, 0, 0, 0, loc)
	dir := filepath.Join(root, "Tickers "+day.Format("01.02.2006"))
	rows := []struct{ ts, zg float64 }{
		{float64(time.Date(2025, 12, 5, 10, 0, 0, 0, loc).Unix()), 42},
		{float64(time.Date(2025, 12, 4, 16, 0, 0, 0, loc).Unix()), 42},
	}
	seedChart(t, filepath.Join(dir, "ES_SPX.db"), rows)

	folders, _ := dayFolders(root)
	rep := auditChart(filepath.Join(dir, "ES_SPX.db"), "ES_SPX", folders[0])
	if !rep.CrossDate || rep.CrossDateRows != 1 {
		t.Fatalf("prior-day close bar not flagged cross_date: %+v", rep)
	}
}

// A clean same-session day with no placeholders is not flagged.
func TestAuditCleanDay(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	day := time.Date(2026, 11, 18, 0, 0, 0, 0, loc)
	dir := filepath.Join(root, "Tickers "+day.Format("01.02.2006"))
	rows := []struct{ ts, zg float64 }{}
	for s := 0; s < 5; s++ {
		rows = append(rows, struct{ ts, zg float64 }{float64(time.Date(2026, 11, 18, 10, 0, s, 0, loc).Unix()), 42})
	}
	seedChart(t, filepath.Join(dir, "SPX.db"), rows)

	folders, _ := dayFolders(root)
	rep := auditChart(filepath.Join(dir, "SPX.db"), "SPX", folders[0])
	if rep.CrossDate || rep.OutOfSession != 0 || rep.ZeroGammaCount != 0 {
		t.Fatalf("clean day flagged: %+v", rep)
	}
	if rep.MaxGapMs != 1000 {
		t.Fatalf("max_gap_ms = %d, want 1000", rep.MaxGapMs)
	}
}

// A rowid-backed chart stored out of timestamp order must report non_monotonic.
// The previous ORDER BY timestamp scan could only ever see sorted rows.
func TestAuditChartDetectsStoredNonMonotonicRows(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	day := time.Date(2026, 11, 19, 0, 0, 0, 0, loc)
	dir := filepath.Join(root, "Tickers "+day.Format("01.02.2006"))
	at := func(s int) float64 { return float64(time.Date(2026, 11, 19, 10, 0, s, 0, loc).Unix()) }
	seedChart(t, filepath.Join(dir, "SPX.db"), []struct{ ts, zg float64 }{
		{at(2), 42},
		{at(1), 42},
		{at(3), 42},
	})
	folders, _ := dayFolders(root)
	rep := auditChart(filepath.Join(dir, "SPX.db"), "SPX", folders[0])
	if rep.Error != "" {
		t.Fatalf("audit error: %s", rep.Error)
	}
	if rep.NonMonotonic != 1 {
		t.Fatalf("non_monotonic = %d, want 1 (10:00:01 was stored after 10:00:02)", rep.NonMonotonic)
	}
}

// Gap and empty-chart warnings must reach the summary, not just sit in the
// per-file report.
func TestBuildSummaryWarnsOnChartGapsAndEmptyCharts(t *testing.T) {
	days := []DayReport{
		{Date: "2026-01-12", Files: []FileReport{
			{Ticker: "SPX", Kind: "chart", Rows: 10, MaxGapMs: gapWarnMs},
		}},
		{Date: "2026-01-13", Files: []FileReport{
			{Ticker: "SPX", Kind: "chart", Rows: 10, TailGapMs: gapWarnMs + 1},
		}},
		{Date: "2026-01-14", Files: []FileReport{
			{Ticker: "SPX", Kind: "chart", Rows: 0},
		}},
	}
	sum := buildSummary(days)
	if got := strings.Join(sum.DaysWarning, ","); got != "2026-01-13,2026-01-14" {
		t.Fatalf("days_with_warnings = %q, want only the tail-gap and empty-chart days", got)
	}
}

// MGT-001 summary: per-ticker totals over chart files only, the days with
// warnings, and the day folders that hold no database.
func TestBuildSummary(t *testing.T) {
	days := []DayReport{
		{Date: "2026-01-08", Files: []FileReport{
			{Ticker: "SPX", Kind: "chart", Rows: 10, ZeroGammaCount: 2, OutOfSession: 1, CrossDate: true},
			{Ticker: "SPX", Kind: "profiles", Rows: 5, KeyframeMissing: 1},
		}},
		{Date: "2026-01-09", Files: []FileReport{
			{Ticker: "SPX", Kind: "chart", Rows: 20, ZeroGammaCount: 0},
		}},
		{Date: "2026-01-10", Files: nil}, // no db
	}
	sum := buildSummary(days)
	if len(sum.FoldersNoDB) != 1 || sum.FoldersNoDB[0] != "2026-01-10" {
		t.Fatalf("folders_with_no_db = %v", sum.FoldersNoDB)
	}
	if len(sum.Tickers) != 1 {
		t.Fatalf("tickers = %+v, want one", sum.Tickers)
	}
	ts := sum.Tickers[0]
	if ts.Ticker != "SPX" || ts.Files != 2 || ts.Rows != 30 {
		t.Fatalf("ticker summary = %+v, want SPX 2 files 30 rows (chart only)", ts)
	}
	if ts.ZeroGammaCount != 2 || ts.OutOfSession != 1 || ts.CrossDateFiles != 1 {
		t.Fatalf("ticker summary counters = %+v", ts)
	}
	// A1: the profiles file's keyframe miss must roll into the ticker's summary
	// even though profiles files are skipped from the file/row totals.
	if ts.KeyframeMissing != 1 {
		t.Fatalf("keyframe_missing = %d, want 1 (from the profiles file)", ts.KeyframeMissing)
	}
	// 01-08 warns (cross-date, out-of-session, keyframe miss); 01-09 is clean.
	warn := strings.Join(sum.DaysWarning, ",")
	if warn != "2026-01-08" {
		t.Fatalf("days_with_warnings = %q, want only 2026-01-08", warn)
	}
}

func TestTickerFilterPatterns(t *testing.T) {
	all := tickerFilter("")
	if !all("SPX") || !all("ES_SPX") {
		t.Fatal("empty filter should accept all")
	}
	exact := tickerFilter("SPX, ES_SPX")
	if !exact("SPX") || !exact("ES_SPX") || exact("QQQ") {
		t.Fatal("exact filter wrong")
	}
	glob := tickerFilter("ES_*")
	if !glob("ES_SPX") || glob("SPX") {
		t.Fatal("glob filter wrong")
	}
}

func TestIsDayFolderName(t *testing.T) {
	if !isDayFolderName("Tickers 01.23.2026") {
		t.Fatal("a day folder was rejected")
	}
	for _, bad := range []string{"Tickers", "Tickers 1.2.2026x", "readme"} {
		if isDayFolderName(bad) {
			t.Fatalf("%q accepted as a day folder", bad)
		}
	}
}

func TestImmutableDSNHidesDriveLetter(t *testing.T) {
	// A Windows path must become file:///C:/... so "C:" is not a URI authority.
	got := database.ImmutableDSN(`C:\Users\x\Tickers 01.23.2026\SPX.db`)
	if got[:8] != "file:///" {
		t.Fatalf("dsn = %q, want a file:/// URI", got)
	}
	if !filepath.IsAbs(`C:\x`) {
		t.Skip("not windows")
	}
}

// seedSpots writes a chart file holding one spot per timestamp. It is separate
// from seedChart because the basis needs spot, not zero_gamma.
func seedSpots(t *testing.T, path string, rows map[float64]float64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE ticker_data (timestamp REAL PRIMARY KEY, spot REAL)`); err != nil {
		t.Fatal(err)
	}
	for ts, spot := range rows {
		if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot) VALUES (?, ?)`, ts, spot); err != nil {
			t.Fatal(err)
		}
	}
}

// MGT-028: the basis is the mean of futures.spot - cash.spot over shared
// timestamps, and a day whose mean steps by more than 5 points from the previous
// day that had a basis is flagged possible_roll.
func TestBasisAndRollFlag(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	day := func(y int, m time.Month, d int) float64 {
		return float64(time.Date(y, m, d, 10, 0, 0, 0, loc).Unix())
	}

	// Three sessions. ES trades exactly 10 points over SPX on the first two and
	// 35 over on the third: a 25-point step, the synthetic roll the task asks for.
	type session struct {
		futures, cash time.Time
		basis         float64
	}
	sessions := []session{
		{time.Date(2026, 11, 30, 0, 0, 0, 0, loc), time.Date(2026, 11, 30, 0, 0, 0, 0, loc), 10},
		{time.Date(2026, 12, 1, 0, 0, 0, 0, loc), time.Date(2026, 12, 1, 0, 0, 0, 0, loc), 10},
		{time.Date(2026, 12, 2, 0, 0, 0, 0, loc), time.Date(2026, 12, 2, 0, 0, 0, 0, loc), 35},
	}
	for _, s := range sessions {
		dir := filepath.Join(root, "Tickers "+s.futures.Format("01.02.2006"))
		cashSpot := 7000.0
		futSpot := cashSpot + s.basis
		seedSpots(t, filepath.Join(dir, "SPX.db"), map[float64]float64{
			day(s.cash.Year(), s.cash.Month(), s.cash.Day()): cashSpot,
			// A second, non-matching timestamp proves the join is per timestamp,
			// not a row-by-row zip.
			day(s.cash.Year(), s.cash.Month(), s.cash.Day()) + 3600: cashSpot,
		})
		seedSpots(t, filepath.Join(dir, "ES_SPX.db"), map[float64]float64{
			day(s.futures.Year(), s.futures.Month(), s.futures.Day()): futSpot,
		})
	}

	folders, err := dayFolders(root)
	if err != nil || len(folders) != len(sessions) {
		t.Fatalf("folders = %d err = %v, want %d", len(folders), err, len(sessions))
	}
	reports := make([]DayReport, len(folders))
	for i, f := range folders {
		reports[i] = DayReport{Date: f.dateS, dir: f.path}
	}
	fillBasis(reports, tickerFilter(""))

	if len(reports) != 3 {
		t.Fatalf("reports = %d", len(reports))
	}
	// First two days: 10, no previous on day one, no roll either day.
	if len(reports[0].Basis) != 1 || reports[0].Basis[0].Mean != 10 {
		t.Fatalf("day0 basis = %+v, want mean 10", reports[0].Basis)
	}
	if reports[0].Basis[0].PossibleRoll {
		t.Fatal("first day flagged as a roll; there is no previous basis")
	}
	if reports[1].Basis[0].Delta != 0 || reports[1].Basis[0].PossibleRoll {
		t.Fatalf("day1 = %+v, want no move and no roll", reports[1].Basis[0])
	}
	// Third day: 35 vs 10 is a 25-point step, over the 5-point threshold.
	third := reports[2].Basis[0]
	if !third.PossibleRoll {
		t.Fatalf("day2 = %+v, want possible_roll", third)
	}
	if third.Mean != 35 || third.Delta != 25 {
		t.Fatalf("day2 mean/delta = %v/%v, want 35/25", third.Mean, third.Delta)
	}
	if !strings.Contains(third.Note, "2026-12-01") {
		t.Fatalf("roll note should name the previous day, got %q", third.Note)
	}
}

// A pair is only compared when both of its tickers pass --ticker, so a filtered
// run does not compute a basis it was told to ignore.
func TestBasisRespectsTickerFilter(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	ts := float64(time.Date(2026, 12, 2, 10, 0, 0, 0, loc).Unix())
	dir := filepath.Join(root, "Tickers 12.02.2026")
	seedSpots(t, filepath.Join(dir, "SPX.db"), map[float64]float64{ts: 7000})
	seedSpots(t, filepath.Join(dir, "ES_SPX.db"), map[float64]float64{ts: 7010})

	reports := []DayReport{{Date: "2026-12-02", dir: dir}}
	fillBasis(reports, tickerFilter("ES_SPX"))
	if len(reports[0].Basis) != 0 {
		t.Fatalf("basis computed for a pair whose cash ticker was filtered out: %+v", reports[0].Basis)
	}
}

// A possible_roll day must surface in days_with_warnings even when every file
// on it is otherwise clean, or the flag would never be read.
func TestPossibleRollWarns(t *testing.T) {
	days := []DayReport{
		{Date: "2026-12-01", Files: []FileReport{{Ticker: "SPX", Kind: "chart", Rows: 1}}},
		{Date: "2026-12-02", Files: []FileReport{{Ticker: "SPX", Kind: "chart", Rows: 1}},
			Basis: []BasisReport{{Futures: "ES_SPX", Cash: "SPX", Mean: 35, PossibleRoll: true}}},
	}
	sum := buildSummary(days)
	if strings.Join(sum.DaysWarning, ",") != "2026-12-02" {
		t.Fatalf("days_with_warnings = %v, want only 2026-12-02", sum.DaysWarning)
	}
}

// A zero spot is not a price: it must not enter the mean.
func TestBasisSkipsZeroSpot(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, loc)
	dir := filepath.Join(root, "Tickers 12.02.2026")
	seedSpots(t, filepath.Join(dir, "SPX.db"), map[float64]float64{
		float64(base.Unix()):     7000,
		float64(base.Unix() + 1): 0, // vendor placeholder, must be skipped
	})
	seedSpots(t, filepath.Join(dir, "ES_SPX.db"), map[float64]float64{
		float64(base.Unix()):     7010,
		float64(base.Unix() + 1): 7011,
	})

	reports := []DayReport{{Date: "2026-12-02", dir: dir}}
	fillBasis(reports, tickerFilter(""))
	if len(reports[0].Basis) != 1 {
		t.Fatalf("basis = %+v", reports[0].Basis)
	}
	b := reports[0].Basis[0]
	if b.Shared != 1 {
		t.Fatalf("shared = %d, want 1 (the zero-spot row skipped)", b.Shared)
	}
	if b.Mean != 10 {
		t.Fatalf("mean = %v, want 10", b.Mean)
	}
}

// A2: src is provenance, not a value column. A hole row written by the new
// ingest (every scalar dropped, only src=0 present) must count as all-null;
// before the fix the src column made the "every column IS NULL" query miss it.
func TestAuditAllValuesNullIgnoresSrc(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)
	dir := filepath.Join(root, "Tickers "+day.Format("01.02.2006"))
	path := filepath.Join(dir, "SPX.db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ticker_data (timestamp REAL PRIMARY KEY, spot REAL, zero_gamma REAL, src INTEGER)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// A real row and a hole row (values NULL, src=0).
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, zero_gamma, src) VALUES (?, 7400, 42, 0)`,
		float64(time.Date(2026, 12, 2, 10, 0, 0, 0, loc).Unix())); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot, zero_gamma, src) VALUES (?, NULL, NULL, 0)`,
		float64(time.Date(2026, 12, 2, 10, 0, 1, 0, loc).Unix())); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	folders, _ := dayFolders(root)
	rep := auditChart(path, "SPX", folders[0])
	if rep.AllValuesNull != 1 {
		t.Fatalf("all_values_null = %d, want 1 (the src=0 hole row counts)", rep.AllValuesNull)
	}
}

// A3: a session that stops at 11:00 with no close bar must report a tail gap of
// ~5 h, not just the largest internal gap.
func TestAuditReportsTailGap(t *testing.T) {
	root := t.TempDir()
	loc := utils.GetMarketTimezone()
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)
	dir := filepath.Join(root, "Tickers "+day.Format("01.02.2006"))
	at := func(h, m int) float64 { return float64(time.Date(2026, 12, 2, h, m, 0, 0, loc).Unix()) }
	seedChart(t, filepath.Join(dir, "SPX.db"), []struct{ ts, zg float64 }{
		{at(9, 30), 42},
		{at(11, 0), 42}, // last row; nothing after until the 16:00 close
	})

	folders, _ := dayFolders(root)
	rep := auditChart(filepath.Join(dir, "SPX.db"), "SPX", folders[0])
	// 11:00 to 16:00 is 5 hours.
	const fiveHoursMs = int64(5 * 3600 * 1000)
	if rep.TailGapMs != fiveHoursMs {
		t.Fatalf("tail_gap_ms = %d, want %d (the session tail)", rep.TailGapMs, fiveHoursMs)
	}
	if rep.HeadGapMs != 0 {
		t.Fatalf("head_gap_ms = %d, want 0 (the first row is at the open)", rep.HeadGapMs)
	}
}

func TestGlobMatchAnchorsTrailingLiteral(t *testing.T) {
	cases := []struct {
		pattern, value string
		want           bool
	}{
		{"*SPX", "SPX", true},
		{"*SPX", "SPXFOO", false},
		{"A*B", "AB", true},
		{"A*B", "AXBYB", false},
		{"A*B*", "AXBYB", true},
		{"SPX", "SPX", true},
	}
	for _, tc := range cases {
		if got := globMatch(tc.pattern, tc.value); got != tc.want {
			t.Errorf("globMatch(%q,%q) = %v, want %v", tc.pattern, tc.value, got, tc.want)
		}
	}
}

func TestTickerFilteredDayIsNotCountedAsEmptyFolder(t *testing.T) {
	sum := buildSummary([]DayReport{{Date: "2026-01-10", hasAnyDB: true}})
	if len(sum.FoldersNoDB) != 0 {
		t.Fatalf("filtered day reported as no-db: %v", sum.FoldersNoDB)
	}
	sum = buildSummary([]DayReport{{Date: "2026-01-11"}})
	if len(sum.FoldersNoDB) != 1 || sum.FoldersNoDB[0] != "2026-01-11" {
		t.Fatalf("truly empty folder not reported: %v", sum.FoldersNoDB)
	}
}
