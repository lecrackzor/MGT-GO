package app

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// MGT-005: GetChartData must carry the loader's out-of-session count so the
// chart header can render the validation chip. This test proves the number
// reaches the response; the header rendering is driven by that field.
func TestGetChartDataReportsOutOfSession(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{DataDirectory: filepath.Join(dir, "Tickers")}
	dw := database.NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	dl := database.NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	et := utils.GetMarketTimezone()
	when := time.Date(2026, 1, 23, 10, 0, 0, 0, et)
	date := time.Date(when.Year(), when.Month(), when.Day(), 0, 0, 0, 0, et)
	ticker := "ES_SPX"

	// Two in-session rows. The write path files a Friday and a Monday row in
	// different folders, so a cross-date row is inserted directly: this mirrors
	// the archive folders that hold another session's bars.
	for _, stamp := range []time.Time{when, when.Add(4 * time.Hour)} {
		if err := dw.WriteDataEntry(ticker, float64(stamp.Unix()), map[string]interface{}{"spot": 6000.0}, true); err != nil {
			t.Fatalf("write %v: %v", stamp, err)
		}
	}
	if err := dw.FlushTicker(ticker); err != nil {
		t.Fatalf("flush: %v", err)
	}

	chartPath := filepath.Join(dir, "Tickers 01.23.2026", ticker+".db")
	db, err := sql.Open("sqlite", chartPath)
	if err != nil {
		t.Fatal(err)
	}
	monday := float64(time.Date(2026, 1, 26, 9, 30, 0, 0, et).Unix())
	if _, err := db.Exec(`INSERT INTO ticker_data (timestamp, spot) VALUES (?, ?)`, monday, 6010.0); err != nil {
		db.Close()
		t.Fatalf("insert foreign row: %v", err)
	}
	db.Close()

	app := &App{dataLoader: dl, debugPrint: func(string, string) {}}
	data, err := app.GetChartData(ticker, date.Format("2006-01-02"), "")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := data["out_of_session"].(int)
	if !ok {
		t.Fatalf("out_of_session missing or wrong type: %#v", data["out_of_session"])
	}
	if got != 1 {
		t.Fatalf("out_of_session = %d, want 1", got)
	}
	timestamps, _ := data["timestamp"].(database.ChartSeries)
	if len(timestamps) != 2 {
		t.Fatalf("timestamp count = %d, want 2 in-session rows", len(timestamps))
	}
}
