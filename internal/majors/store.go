// Package majors fills historical NinjaTrader major gamma levels from the
// majors feed onto chart rows that already exist. The GUI and the headless
// archive runner share this implementation so a scheduled-only machine does
// not lose the levels the GUI would have filled.
package majors

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/backfill"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/utils"
)

// Store is the level-fill dependency on one client, writer and loader.
type Store struct {
	client     *api.Client
	writer     *database.DataWriter
	loader     *database.DataLoader
	settingsFn func() *config.Settings
}

func New(client *api.Client, writer *database.DataWriter, loader *database.DataLoader, settingsFn func() *config.Settings) *Store {
	return &Store{client: client, writer: writer, loader: loader, settingsFn: settingsFn}
}

// Sync fetches the whole session's majors and fills only timestamps that
// already exist and still have an empty call or put column.
func (s *Store) Sync(ctx context.Context, ticker string, date time.Time) (backfill.MajorsResult, error) {
	if s == nil || s.client == nil || s.settingsFn == nil {
		return backfill.MajorsResult{}, nil
	}
	settings := s.settingsFn()
	if settings == nil {
		return backfill.MajorsResult{}, nil
	}
	if strings.TrimSpace(settings.NinjaAPIKey) == "" {
		return backfill.MajorsResult{}, backfill.ErrMajorsNoKey
	}
	if s.writer == nil || s.loader == nil {
		return backfill.MajorsResult{}, nil
	}
	pending, err := s.loader.LoadBarsMissingMajorLevels(ticker, date)
	if err != nil {
		return backfill.MajorsResult{}, err
	}
	if len(pending) == 0 {
		// Nothing to fill: do not spend a Ninja feed request on this session.
		return backfill.MajorsResult{}, nil
	}
	start, end := sessionBounds(date)
	samples, err := s.client.FetchHistoricalMajors(ctx, settings.NinjaAPIKey, ticker, start, end)
	if err != nil {
		return backfill.MajorsResult{}, fmt.Errorf("fetch session: %w", err)
	}
	return s.store(ticker, date, samples)
}

func (s *Store) store(ticker string, date time.Time, samples []api.HistMajor) (backfill.MajorsResult, error) {
	result := backfill.MajorsResult{Samples: len(samples)}
	if s.writer == nil || s.loader == nil {
		return result, nil
	}
	pending, err := s.loader.LoadBarsMissingMajorLevels(ticker, date)
	if err != nil {
		return result, err
	}
	if len(pending) == 0 {
		return result, nil
	}
	if len(samples) == 0 {
		// The feed returned no samples for a session that still has empty
		// rows: report it as unavailable with the pending count, not complete.
		result.Pending = len(pending)
		return result, nil
	}
	levels := levelsFromSamples(pending, samples)
	if len(levels) == 0 {
		result.Pending = len(pending)
		return result, nil
	}
	filled, err := s.writer.FillMajorLevels(ticker, date, levels)
	result.Filled = filled
	if err != nil {
		return result, err
	}
	left, errLeft := s.loader.LoadBarsMissingMajorLevels(ticker, date)
	if errLeft != nil {
		return result, errLeft
	}
	result.Pending = len(left)
	return result, nil
}

// levelsFromSamples aligns feed samples onto the existing bars and keeps only
// the side that has a real value; a missing side is the NaN sentinel.
func levelsFromSamples(timestamps database.ChartSeries, samples []api.HistMajor) []database.MajorLevel {
	if len(timestamps) == 0 || len(samples) == 0 {
		return nil
	}
	call, put := align(timestamps, samples)
	out := make([]database.MajorLevel, 0, len(timestamps))
	for i, ts := range timestamps {
		c, p := call[i], put[i]
		hasC, hasP := isLevelValue(c), isLevelValue(p)
		if !hasC && !hasP {
			continue
		}
		if !hasC {
			c = database.MajorLevelMissing
		}
		if !hasP {
			p = database.MajorLevelMissing
		}
		out = append(out, database.MajorLevel{Timestamp: ts, Call: c, Put: p})
	}
	return out
}

func isLevelValue(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v != 0
}

func align(times database.ChartSeries, samples []api.HistMajor) (database.ChartSeries, database.ChartSeries) {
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

func sessionBounds(date time.Time) (int64, int64) {
	open, closeAt := utils.MarketOpenCloseTimes(date)
	return open.Unix(), closeAt.Unix()
}
