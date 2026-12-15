package app

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// ErrInvalidDate marks an unparseable date so the HTTP layer can answer 400
// instead of reporting a client mistake as a server failure.
var ErrInvalidDate = errors.New("invalid date")

// GetTickerData loads ticker data from the database
// dateStr is in format "2006-01-02" (YYYY-MM-DD). Empty string means "current market date" (resolved at request time so rollover works without restart).
// Returns map[string][]interface{} where each key is a field name and value is an array of values
// Returns empty data if database doesn't exist yet (data collection hasn't started)
// Loads the latest chart row. Profile ladders are not included.
func (a *App) GetTickerData(ticker string, dateStr string) (map[string]interface{}, error) {
	if !config.ValidTicker(ticker) {
		return nil, fmt.Errorf("unknown ticker %q", ticker)
	}
	var date time.Time
	if strings.TrimSpace(dateStr) == "" {
		// Empty = "today" — resolve at request time so 8:30 AM ET rollover works without restart
		md := utils.GetMarketDate()
		date = time.Date(md.Year(), md.Month(), md.Day(), 0, 0, 0, 0, utils.GetMarketTimezone())
	} else {
		var err error
		date, err = utils.ParseDateInET(dateStr)
		if err != nil {
			// MGT-015: a bad date is an error, not a silent fallback to today.
			return nil, fmt.Errorf("%w %q", ErrInvalidDate, dateStr)
		}
	}

	// Load data using lightweight LoadTickerData (skips profiles_blob)
	// This prevents massive memory usage from decompressing profiles
	data, err := a.dataLoader.LoadTickerData(ticker, date)
	if err != nil {
		a.debugPrint(fmt.Sprintf("GetTickerData: Error loading data for %s: %v", ticker, err), "error")
		return nil, err
	}

	if len(data) == 0 {
		data = map[string]interface{}{
			"timestamp":     []interface{}{},
			"spot":          []interface{}{},
			"zero_gamma":    []interface{}{},
			"major_pos_vol": []interface{}{},
			"major_neg_vol": []interface{}{},
		}
	}
	return data, nil
}

// GetChartData serves chart data for chart windows.
// Reads through LoadChartData on a read-only connection. The one write it
// makes is the Ninja major levels it fetches for the day (see
// attachHistoricalMajors); the chart rows themselves are only read.
// ticker: Ticker symbol
// dateStr: Date in format "2006-01-02" (YYYY-MM-DD)
// sinceStr: Optional; if non-empty, rows with timestamp >= sinceStr (Unix seconds, float) are returned so the last point can be replaced
func (a *App) GetChartData(ticker string, dateStr string, sinceStr string) (map[string]interface{}, error) {
	if !config.ValidTicker(ticker) {
		return nil, fmt.Errorf("unknown ticker %q", ticker)
	}
	// MGT-015: an empty date means today; anything else must parse. A bad date
	// used to silently become today and return data as if it answered the
	// request, which is a wrong number with no error.
	var date time.Time
	var err error
	if strings.TrimSpace(dateStr) == "" {
		md := utils.GetMarketDate()
		date = time.Date(md.Year(), md.Month(), md.Day(), 0, 0, 0, 0, utils.GetMarketTimezone())
	} else {
		date, err = utils.ParseDateInET(dateStr)
		if err != nil {
			return nil, fmt.Errorf("%w %q", ErrInvalidDate, dateStr)
		}
	}
	a.debugPrint(fmt.Sprintf("GetChartData: Parsed date for %s: %s (original: %s, ET: %s)",
		ticker, date.Format("2006-01-02"), dateStr, date.Format("2006-01-02 15:04:05 MST")), "app")

	const maxRows = 30000 // Maximum rows to load (full trading day at 1s = ~23,400)

	var since *float64
	if sinceStr != "" {
		if v, errParse := strconv.ParseFloat(strings.TrimSpace(sinceStr), 64); errParse == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			since = &v
			a.debugPrint(fmt.Sprintf("GetChartData: Incremental load for %s on %s (since=%v)", ticker, dateStr, v), "app")
		}
	}
	if since == nil {
		a.debugPrint(fmt.Sprintf("GetChartData: Loading chart data for %s on %s (max %d rows, skipping profiles)", ticker, dateStr, maxRows), "app")
	}

	data, outOfSession, err := a.dataLoader.LoadChartData(ticker, date, maxRows, since)
	if err != nil {
		a.debugPrint(fmt.Sprintf("GetChartData: Error loading data for %s: %v", ticker, err), "error")
		return nil, err
	}

	requiredFields := []string{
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
		// Collected already, not plotted by default.
		"sum_gex_vol",
		"sum_gex_oi",
		"major_call_gamma",
		"major_put_gamma",
		"zgr",
		"ocvr",
		"net_dex",
		"agg_dex",
		"gexoflow",
	}
	result := make(map[string]interface{}, len(requiredFields)+1)
	for _, field := range requiredFields {
		if values, ok := data[field]; ok {
			result[field] = values
		} else {
			result[field] = database.ChartSeries{}
		}
	}
	if since != nil {
		result["incremental"] = true
	}
	// Rows stamped outside this session were excluded by the loader. Report the
	// count so the chart header can say the folder holds another day's bars.
	result["out_of_session"] = outOfSession

	pointCount := 0
	if timestamps, ok := result["timestamp"].(database.ChartSeries); ok {
		pointCount = len(timestamps)
	}
	if pointCount == 0 {
		a.debugPrint(fmt.Sprintf("GetChartData: No data found for %s on %s", ticker, dateStr), "app")
	}
	a.attachHistoricalMajors(ticker, date, result)

	return result, nil
}

// attachHistoricalMajors fills major_call_gamma and major_put_gamma from the
// same Ninja history feed the gexbot indicator draws. Live major_pos_vol and
// major_neg_vol stay as the positive and negative gamma snapshots.
//
// A value already stored in the day wins. The feed is only asked to fill bars
// that are still empty, and whatever it returns is written back, so a session
// drawn once keeps both lines after the feed has pruned it.
func (a *App) attachHistoricalMajors(ticker string, date time.Time, result map[string]interface{}) {
	if a.apiClient == nil || a.settingsManager == nil {
		return
	}
	settings := a.settingsManager.GetSettings()
	if settings == nil || strings.TrimSpace(settings.NinjaAPIKey) == "" {
		return
	}
	times, ok := result["timestamp"].(database.ChartSeries)
	if !ok || len(times) == 0 {
		return
	}
	// Never hold the chart request on a Ninja round trip. Attach what the cache
	// already has and refresh it in the background; the next poll (or the
	// stored rows) carries the new levels.
	key := majorsCacheKey(settings.NinjaAPIKey, ticker, date)
	samples, fresh := a.cachedHistoricalMajors(key)
	if len(samples) > 0 {
		a.applyHistoricalMajors(key, ticker, date, result, times, samples)
	}
	if !fresh {
		a.warmHistoricalMajors(key, ticker, date)
	}
}

// applyHistoricalMajors merges cached samples into one chart response and
// keeps them in the day's file.
func (a *App) applyHistoricalMajors(key, ticker string, date time.Time, result map[string]interface{}, times database.ChartSeries, samples []api.HistMajor) {
	if len(samples) == 0 {
		return
	}
	call, put := alignHistoricalMajors(times, samples)
	storedCall := seriesOf(result["major_call_gamma"], len(times))
	storedPut := seriesOf(result["major_put_gamma"], len(times))
	result["major_call_gamma"] = mergeMajorLevels(storedCall, call)
	result["major_put_gamma"] = mergeMajorLevels(storedPut, put)
	fingerprint := fmt.Sprintf("%x:%x", majorsSamplesHash(samples), majorsRowsHash(times, storedCall, storedPut))
	a.majorsMu.Lock()
	sameState := a.majorsStored != nil && a.majorsStored[key] == fingerprint
	a.majorsMu.Unlock()
	if sameState {
		// Same samples and same chart rows were already stored with nothing
		// pending; skip the DB check on the next poll.
		return
	}
	if !a.addBackground() {
		return
	}
	defer a.bgWG.Done()
	if stored, err := a.storeMajorLevels(ticker, date, samples); err != nil {
		a.debugPrint(fmt.Sprintf("GetChartData: store historical majors for %s: %v", ticker, err), "error")
	} else {
		a.majorsMu.Lock()
		if a.majorsStored == nil {
			a.majorsStored = make(map[string]string)
		}
		if stored.Pending == 0 {
			a.majorsStored[key] = fingerprint
		} else {
			delete(a.majorsStored, key)
		}
		a.majorsMu.Unlock()
		if stored.Filled > 0 {
			a.debugPrint(fmt.Sprintf("GetChartData: stored %d major level row(s) for %s on %s", stored.Filled, ticker, date.Format("2006-01-02")), "app")
		}
	}
}

// majorsSamplesHash fingerprints the cached samples so a poll can skip the DB
// store check when the feed data has not changed since the last store.
func majorsSamplesHash(samples []api.HistMajor) uint64 {
	h := uint64(14695981039346656037)
	mix := func(v uint64) {
		for i := 0; i < 8; i++ {
			h ^= v & 0xff
			h *= 1099511628211
			v >>= 8
		}
	}
	for _, s := range samples {
		mix(uint64(s.Timestamp))
		mix(math.Float64bits(s.Call))
		mix(math.Float64bits(s.Put))
	}
	return h
}

// majorsRowsHash fingerprints the chart row set so newly arrived or recovered
// bars invalidate the dedupe state even when the feed samples are unchanged.
func majorsRowsHash(times database.ChartSeries, storedCall, storedPut database.ChartSeries) uint64 {
	h := uint64(14695981039346656037)
	mix := func(v uint64) {
		for i := 0; i < 8; i++ {
			h ^= v & 0xff
			h *= 1099511628211
			v >>= 8
		}
	}
	for i, ts := range times {
		mix(uint64(i))
		mix(math.Float64bits(ts))
		if i < len(storedCall) && isLevelValue(storedCall[i]) {
			mix(1)
		} else {
			mix(0)
		}
		if i < len(storedPut) && isLevelValue(storedPut[i]) {
			mix(1)
		} else {
			mix(0)
		}
	}
	return h
}

// mergeMajorLevels keeps every stored value and fills the gaps from the feed.
func mergeMajorLevels(stored, aligned database.ChartSeries) database.ChartSeries {
	out := make(database.ChartSeries, len(aligned))
	for i := range aligned {
		if i < len(stored) && isLevelValue(stored[i]) {
			out[i] = stored[i]
			continue
		}
		out[i] = aligned[i]
	}
	return out
}

// seriesOf returns a chart column as a float series of exactly n values, with
// NaN where the column is shorter, longer, or not present.
func seriesOf(v interface{}, n int) database.ChartSeries {
	out := make(database.ChartSeries, n)
	for i := range out {
		out[i] = math.NaN()
	}
	switch series := v.(type) {
	case database.ChartSeries:
		for i := 0; i < n && i < len(series); i++ {
			out[i] = series[i]
		}
	case []interface{}:
		for i := 0; i < n && i < len(series); i++ {
			if f, ok := series[i].(float64); ok {
				out[i] = f
			}
		}
	case []float64:
		for i := 0; i < n && i < len(series); i++ {
			out[i] = series[i]
		}
	}
	return out
}

func usSessionBounds(date time.Time) (int64, int64) {
	loc := utils.GetMarketTimezone()
	day := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, loc)
	now := time.Now().In(loc)
	open, closeAt := utils.MarketOpenCloseTimes(day)
	if day.Year() == now.Year() && day.YearDay() == now.YearDay() && now.Before(open) {
		day = utils.GetLastTradingDay(day.AddDate(0, 0, -1))
		open, closeAt = utils.MarketOpenCloseTimes(day)
	}
	if closeAt.After(now) {
		closeAt = now
	}
	return open.Unix(), closeAt.Unix()
}

func alignHistoricalMajors(times database.ChartSeries, samples []api.HistMajor) (database.ChartSeries, database.ChartSeries) {
	sort.Slice(samples, func(i, j int) bool { return samples[i].Timestamp < samples[j].Timestamp })
	call := make(database.ChartSeries, len(times))
	put := make(database.ChartSeries, len(times))
	for i := range call {
		call[i] = math.NaN()
		put[i] = math.NaN()
	}
	if len(samples) == 0 {
		return call, put
	}
	idx := 0
	for i, ts := range times {
		bar := int64(ts)
		for idx+1 < len(samples) && samples[idx+1].Timestamp <= bar {
			idx++
		}
		sample := samples[idx]
		if sample.Timestamp > bar || bar-sample.Timestamp > 300 {
			continue
		}
		if sample.Call != 0 {
			call[i] = sample.Call
		}
		if sample.Put != 0 {
			put[i] = sample.Put
		}
	}
	return call, put
}

// GetProfile returns one gunzipped profile snapshot. atStr is unix seconds.
// An empty atStr returns the latest row that has a profile.
func (a *App) GetProfile(ticker string, dateStr string, atStr string, endpointsStr string) (*database.ProfileSnapshot, error) {
	if !config.ValidTicker(ticker) {
		return nil, fmt.Errorf("unknown ticker %q", ticker)
	}
	// MGT-015: an empty date means today; a bad date is an error, not a silent
	// fallback to today.
	var date time.Time
	var err error
	if strings.TrimSpace(dateStr) == "" {
		md := utils.GetMarketDate()
		date = time.Date(md.Year(), md.Month(), md.Day(), 0, 0, 0, 0, utils.GetMarketTimezone())
	} else {
		date, err = utils.ParseDateInET(dateStr)
		if err != nil {
			return nil, fmt.Errorf("%w %q", ErrInvalidDate, dateStr)
		}
	}
	var at *float64
	if strings.TrimSpace(atStr) != "" {
		if v, errParse := strconv.ParseFloat(strings.TrimSpace(atStr), 64); errParse == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			at = &v
		}
	}
	var endpoints []string
	if strings.TrimSpace(endpointsStr) != "" {
		endpoints = strings.Split(endpointsStr, ",")
	}
	snap, err := a.dataLoader.LoadProfile(ticker, date, at, endpoints)
	if err != nil {
		a.debugPrint(fmt.Sprintf("GetProfile: Error loading %s on %s: %v", ticker, dateStr, err), "error")
		return nil, err
	}
	return snap, nil
}

// SeriesLen reports how many points a chart column holds. main.go uses it for
// debug logging of a chart-data response.
func SeriesLen(v interface{}) int {
	switch s := v.(type) {
	case database.ChartSeries:
		return len(s)
	case []interface{}:
		return len(s)
	default:
		return 0
	}
}
