// Command mgt-fixtures extracts small golden-day SQLite fixtures from the
// read-only archive (MGT-024). It opens every source file immutable and writes
// bounded, self-contained copies under internal/database/testdata, so the
// regression tests run off real recorded days without the 59 GB archive.
//
//	go run ./cmd/mgt-fixtures --data <archive> --out internal/database/testdata
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
	_ "time/tzdata" // Embed IANA timezone database for Windows compatibility

	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

func main() {
	dataDir := flag.String("data", "", "the archive root that holds \"Tickers MM.DD.YYYY\" folders")
	out := flag.String("out", "internal/database/testdata", "directory that receives the fixture files")
	flag.Parse()
	if *dataDir == "" {
		fmt.Fprintln(os.Stderr, "usage: mgt-fixtures --data <archive> --out <dir>")
		os.Exit(2)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "create out:", err)
		os.Exit(2)
	}

	// (a) SPX 2026-11-18, 09:30-10:30 ET, chart rows only.
	if err := extractChart(*dataDir, *out, "SPX", 2026, 11, 18, 9, 30, 10, 30, "spx_2026-11-18_chart.db"); err != nil {
		fmt.Fprintln(os.Stderr, "fixture a:", err)
		os.Exit(1)
	}
	// (b) ES_SPX 2026-12-02, 15:50-16:00 ET plus the 07:59 next-day row, chart
	// rows and the classic_zero / gamma_zero live profile rows.
	if err := extractChart(*dataDir, *out, "ES_SPX", 2026, 12, 2, 15, 50, 16, 0, "es_spx_2026-12-02_chart.db"); err != nil {
		fmt.Fprintln(os.Stderr, "fixture b chart:", err)
		os.Exit(1)
	}
	if err := extractProfiles(*dataDir, *out, "ES_SPX", 2026, 12, 2, 15, 50, 16, 0,
		[]string{"classic_zero", "gamma_zero"}, "es_spx_2026-12-02_profiles.db"); err != nil {
		fmt.Fprintln(os.Stderr, "fixture b profiles:", err)
		os.Exit(1)
	}
	fmt.Println("wrote fixtures to", *out)
}

func dayFolder(dataDir string, y int, m time.Month, d int) string {
	loc := utils.GetMarketTimezone()
	date := time.Date(y, m, d, 0, 0, 0, 0, loc)
	return filepath.Join(dataDir, "Tickers "+date.Format("01.02.2006"))
}

// extractChart copies the ticker_data rows within [fromH:fromM, toH:toM] ET of
// the given day (plus the tail window) into a new SQLite file with the same
// schema, opening the source immutable.
func extractChart(dataDir, out, ticker string, y int, m time.Month, d, fromH, fromM, toH, toM int, name string) error {
	src := filepath.Join(dayFolder(dataDir, y, m, d), ticker+".db")
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	sdb, err := database.NewDBConnection(src)
	if err != nil {
		return err
	}
	defer sdb.Close()

	dst := filepath.Join(out, name)
	os.Remove(dst)
	ddb, err := sql.Open("sqlite", database.SQLiteURI(dst))
	if err != nil {
		return err
	}
	defer ddb.Close()

	// Copy the schema.
	var ddl string
	if err := sdb.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='ticker_data'`).Scan(&ddl); err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	if _, err := ddb.Exec(ddl); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	cols, err := columnNames(sdb)
	if err != nil {
		return err
	}
	loc := utils.GetMarketTimezone()
	from := time.Date(y, m, d, fromH, fromM, 0, 0, loc).Unix()
	to := time.Date(y, m, d, toH, toM, 0, 0, loc).Unix()

	// Include the in-window rows AND any out-of-session rows in the file, so the
	// extracted day carries the pre-open stray the fixture is meant to exercise.
	openAt, closeAt := utils.MarketOpenCloseTimes(time.Date(y, m, d, 0, 0, 0, 0, loc))
	rows, err := sdb.Query(
		"SELECT "+joinCols(cols)+" FROM ticker_data WHERE (timestamp >= ? AND timestamp <= ?) OR timestamp < ? OR timestamp > ? ORDER BY timestamp",
		float64(from), float64(to), float64(openAt.Unix()), float64(closeAt.Unix()))
	if err != nil {
		return err
	}
	defer rows.Close()
	tx, err := ddb.Begin()
	if err != nil {
		return err
	}
	ins := "INSERT INTO ticker_data (" + joinCols(cols) + ") VALUES (" + placeholders(len(cols)) + ")"
	stmt, err := tx.Prepare(ins)
	if err != nil {
		tx.Rollback()
		return err
	}
	holders := make([]interface{}, len(cols))
	ptrs := make([]interface{}, len(cols))
	for i := range holders {
		ptrs[i] = &holders[i]
	}
	n := 0
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			stmt.Close()
			tx.Rollback()
			return err
		}
		if _, err := stmt.Exec(holders...); err != nil {
			stmt.Close()
			tx.Rollback()
			return err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		stmt.Close()
		tx.Rollback()
		return err
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Printf("%s: %d rows\n", name, n)
	return nil
}

// extractProfiles copies the endpoint_profile rows for the given endpoints in a
// time window into a new file.
func extractProfiles(dataDir, out, ticker string, y int, m time.Month, d, fromH, fromM, toH, toM int, endpoints []string, name string) error {
	src := filepath.Join(dayFolder(dataDir, y, m, d), ticker+".profiles.db")
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	sdb, err := database.NewDBConnection(src)
	if err != nil {
		return err
	}
	defer sdb.Close()

	dst := filepath.Join(out, name)
	os.Remove(dst)
	ddb, err := sql.Open("sqlite", database.SQLiteURI(dst))
	if err != nil {
		return err
	}
	defer ddb.Close()
	if _, err := ddb.Exec(`CREATE TABLE endpoint_profile (timestamp REAL, endpoint TEXT, payload BLOB, PRIMARY KEY(timestamp, endpoint)) WITHOUT ROWID`); err != nil {
		return err
	}
	loc := utils.GetMarketTimezone()
	from := time.Date(y, m, d, fromH, fromM, 0, 0, loc).Unix()
	to := time.Date(y, m, d, toH, toM, 0, 0, loc).Unix()

	tx, err := ddb.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO endpoint_profile (timestamp, endpoint, payload) VALUES (?, ?, ?)`)
	if err != nil {
		tx.Rollback()
		return err
	}
	total := 0
	for _, ep := range endpoints {
		rows, err := sdb.Query(`SELECT timestamp, payload FROM endpoint_profile WHERE endpoint = ? AND timestamp >= ? AND timestamp <= ? ORDER BY timestamp`, ep, float64(from), float64(to))
		if err != nil {
			stmt.Close()
			tx.Rollback()
			return err
		}
		for rows.Next() {
			var ts float64
			var payload []byte
			if err := rows.Scan(&ts, &payload); err != nil {
				rows.Close()
				stmt.Close()
				tx.Rollback()
				return err
			}
			if _, err := stmt.Exec(ts, ep, payload); err != nil {
				rows.Close()
				stmt.Close()
				tx.Rollback()
				return err
			}
			total++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			stmt.Close()
			tx.Rollback()
			return err
		}
		rows.Close()
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Printf("%s: %d rows\n", name, total)
	return nil
}

func columnNames(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('ticker_data')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		cols = append(cols, n)
	}
	return cols, rows.Err()
}

func joinCols(cols []string) string {
	out := ""
	for i, c := range cols {
		if i > 0 {
			out += ", "
		}
		out += c
	}
	return out
}

func placeholders(n int) string {
	out := ""
	for i := 0; i < n; i++ {
		if i > 0 {
			out += ", "
		}
		out += "?"
	}
	return out
}
