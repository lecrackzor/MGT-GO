package upgrade

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// v130FillAt reproduces the v1.3.0 reader exactly (main:internal/database/
// profile_fill.go): newest payload at or before at, returned as a full ladder.
func v130FillAt(db *sql.DB, endpoint string, at float64) (float64, []byte, bool, error) {
	var ts float64
	var payload []byte
	err := db.QueryRow(`
		SELECT timestamp, payload FROM endpoint_profile_fill
		WHERE endpoint = ? AND timestamp <= ?
		ORDER BY timestamp DESC LIMIT 1`, endpoint, at).Scan(&ts, &payload)
	if err == sql.ErrNoRows {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, err
	}
	raw, err := gunzip(payload)
	if err != nil {
		return 0, nil, false, err
	}
	return ts, raw, true, nil
}

func gunzip(payload []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

// A.5 rollback: revamp writes recovered ladders, then v1.3.0 reads the same
// profile file. It must never be served a delta as a complete profile. The
// mirror is deliberately sparser, so v1.3.0 answers the keyframe at or before
// the instant, and that ladder must equal what revamp rebuilds at that same
// timestamp.
func TestRollbackReadsFullLaddersNeverDeltas(t *testing.T) {
	dir := t.TempDir()
	settings := &config.Settings{
		DataDirectory:       filepath.Join(dir, "Tickers"),
		CollectAllEndpoints: true,
	}
	et := utils.GetMarketTimezone()
	date := time.Date(2026, 11, 17, 0, 0, 0, 0, et)
	open, _ := utils.MarketOpenCloseTimes(date)
	base := float64(open.Unix()) + 60

	const rows = 120
	fills := make([]database.LadderFill, 0, rows)
	for i := 0; i < rows; i++ {
		payload := []byte(`{"spot":6000,"strikes":[[6000,` + strconv.Itoa(i) + `,0,[1,2,3,4,5]],[6010,` + strconv.Itoa(i*2) + `,0,[1,2,3,4,5]]]}`)
		fills = append(fills, database.LadderFill{
			Timestamp: base + float64(i),
			Endpoint:  "classic_zero",
			Payload:   payload,
		})
	}
	dw := database.NewDataWriter(settings, func(string, string) {})
	t.Cleanup(func() { _ = dw.Close() })
	if _, err := dw.WriteFillLadders("SPX", date, fills, 0); err != nil {
		t.Fatal(err)
	}

	chartPath := database.DBPath(settings.DataDirectory, "SPX", date, nil, "upgrade")
	db, err := sql.Open("sqlite", database.ProfileDBPath(chartPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	dl := database.NewDataLoader(settings, func(string, string) {})
	t.Cleanup(func() { _ = dl.Close() })

	readRollback := 0
	var seenTimestamps []float64
	for i := 0; i < rows; i += 7 {
		at := base + float64(i)
		ts, raw, ok, err := v130FillAt(db, "classic_zero", at)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			continue
		}
		readRollback++
		var probe struct {
			D int `json:"_d"`
		}
		if json.Unmarshal(raw, &probe) != nil {
			t.Fatalf("v1.3.0 payload at %v is not JSON: %s", ts, raw)
		}
		if probe.D == 1 {
			t.Fatalf("v1.3.0 was served a delta as a full ladder at %v: %s", ts, raw)
		}
		seenTimestamps = append(seenTimestamps, ts)

		// The stored ladder v1.3.0 reads must be the normalized source ladder:
		// three strike values per row, no storage meta. Revamp rebuilds the
		// recovered instant too, so the row proves the fill is served.
		index := int(ts - base)
		if float64(index) != ts-base {
			t.Fatalf("v1.3.0 returned a non-batch timestamp %v", ts)
		}
		wantBody := []byte(`{"spot":6000,"strikes":[[6000,` + strconv.Itoa(index) + `,0],[6010,` + strconv.Itoa(index*2) + `,0]]}`)
		var want, got interface{}
		if err := json.Unmarshal(wantBody, &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("v1.3.0 ladder at %v: %v", ts, err)
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("rollback ladder at %v is not the source ladder:\n want=%s\n v1.3.0=%s", ts, wantBody, raw)
		}

		snap, err := dl.LoadProfile("SPX", date, &ts, []string{"classic_zero"})
		if err != nil {
			t.Fatal(err)
		}
		if body := string(snap.Profiles["classic_zero"]); !bytes.Contains([]byte(body), []byte("[6000,"+strconv.Itoa(index)+",0")) {
			t.Fatalf("revamp did not resolve the recovered ladder at %v: %s", ts, body)
		}
	}
	if readRollback == 0 {
		t.Fatal("v1.3.0 read no rebuild of a revamp-written ladder; the rollback path would serve nothing")
	}

	// Every mirrored legacy row must be a full ladder (the check above only saw
	// the newest row per instant).
	rows2, err := db.Query(`SELECT timestamp, payload FROM endpoint_profile_fill`)
	if err != nil {
		t.Fatal(err)
	}
	legacy := 0
	for rows2.Next() {
		var ts float64
		var payload []byte
		if err := rows2.Scan(&ts, &payload); err != nil {
			rows2.Close()
			t.Fatal(err)
		}
		raw, err := gunzip(payload)
		if err != nil {
			rows2.Close()
			t.Fatal(err)
		}
		var probe struct {
			D int `json:"_d"`
		}
		if json.Unmarshal(raw, &probe) == nil && probe.D == 1 {
			rows2.Close()
			t.Fatalf("legacy mirror row at %v is a delta", ts)
		}
		legacy++
	}
	rows2.Close()
	if legacy == 0 {
		t.Fatal("no legacy ladder rows; v1.3.0 would read no recovered profile after a rollback")
	}
}
