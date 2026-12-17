package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"market-terminal/internal/api"
)

// The Ninja history feed answers a whole session per call, and the chart polls
// it every 1.5 s while only a few new bars exist. A cached session plus an
// append-only refresh turns that into one request a minute, and single-flight
// makes concurrent charts of the same ticker share one request.
const (
	majorsCacheTTL     = 60 * time.Second
	majorsNegativeTTL  = 10 * time.Minute
	majorsErrorBackoff = 15 * time.Second
	majorsCacheMaxKeys = 64
)

type majorsEntry struct {
	samples     []api.HistMajor
	fetched     time.Time
	lastAttempt time.Time // completion time of the latest fetch (success or failure), for LRU pruning
	newest      int64
	negative    bool
	negativeAt  time.Time
	retryAt     time.Time
	flight      chan struct{}
	warming     bool // a background attach refresh is running
}

// cachedHistoricalMajors returns the samples already in the cache and whether
// they may be served without a network call. A stale entry still returns its
// samples so a chart keeps drawing the last values while the refresh runs.
func (a *App) cachedHistoricalMajors(key string) ([]api.HistMajor, bool) {
	a.majorsMu.Lock()
	defer a.majorsMu.Unlock()
	entry := a.majorsCache[key]
	if entry == nil {
		return nil, false
	}
	now := time.Now()
	if entry.negative && now.Sub(entry.negativeAt) < majorsNegativeTTL {
		return append([]api.HistMajor(nil), entry.samples...), true
	}
	if !entry.retryAt.IsZero() && now.Before(entry.retryAt) {
		// A recent failure is backing off; do not start another request.
		return append([]api.HistMajor(nil), entry.samples...), true
	}
	samples := append([]api.HistMajor(nil), entry.samples...)
	if entry.fetched.IsZero() || now.Sub(entry.fetched) >= majorsCacheTTL {
		return samples, false
	}
	return samples, true
}

// warmHistoricalMajors refreshes the majors cache in the background so a
// chart HTTP request never waits on the Ninja feed. Only one refresh runs per
// ticker; a later chart poll reads the stored rows.
func (a *App) warmHistoricalMajors(key, ticker string, date time.Time) {
	a.majorsMu.Lock()
	if a.majorsCache == nil {
		a.majorsCache = make(map[string]*majorsEntry)
	}
	entry := a.majorsCache[key]
	if entry == nil {
		entry = &majorsEntry{}
		a.majorsCache[key] = entry
	}
	if entry.warming {
		a.majorsMu.Unlock()
		return
	}
	entry.warming = true
	a.majorsMu.Unlock()

	// Track the warmer with the app lifecycle so shutdown waits for it before
	// closing the writer/loader. addBackground serializes Add with the Wait in
	// ServiceShutdown, so a chart request arriving mid-shutdown cannot race it.
	if !a.addBackground() {
		a.majorsMu.Lock()
		if a.majorsCache[key] == entry {
			entry.warming = false
		}
		a.majorsMu.Unlock()
		return
	}
	go func(entry *majorsEntry) {
		defer a.bgWG.Done()
		defer func() {
			a.majorsMu.Lock()
			// Prune can remove the entry and a later chart can create a new one
			// under the same key; only clear the entry this goroutine owns.
			if a.majorsCache[key] == entry {
				entry.warming = false
			}
			a.pruneMajorsCacheLocked()
			a.majorsMu.Unlock()
		}()
		base := a.bgCtx
		if base == nil {
			base = context.Background()
		}
		ctx, cancel := context.WithTimeout(base, 30*time.Second)
		defer cancel()
		if _, err := a.syncMajorLevels(ctx, ticker, date); err != nil {
			a.debugPrint(fmt.Sprintf("GetChartData: historical majors refresh for %s: %v", ticker, err), "app")
		} else {
			a.majorsMu.Lock()
			if a.majorsCache[key] == entry {
				// A fully filled day returns from syncMajorLevels before the
				// feed fetch, so refresh the stamp every time (not only when
				// fetched was zero) or a stale fetched value re-arms a warmer on every poll.
				entry.lastAttempt = time.Now()
				entry.fetched = entry.lastAttempt
			}
			a.majorsMu.Unlock()
		}
	}(entry)
}

// majorsCacheKey includes a short fingerprint of the API key so changing the
// Ninja key does not inherit another key's negative cache or backoff.
func majorsCacheKey(apiKey, ticker string, date time.Time) string {
	sum := sha256.Sum256([]byte(apiKey))
	return ticker + "|" + date.Format("2006-01-02") + "|" + fmt.Sprintf("%x", sum[:4])
}

// historicalMajors returns the session's major gamma samples, cached per
// ticker, date and API key. A second chart of the same ticker never starts a
// second download, and a stale cache keeps a poll from blocking.
func (a *App) historicalMajors(ctx context.Context, apiKey, ticker string, date time.Time, start, end int64) ([]api.HistMajor, error) {
	key := majorsCacheKey(apiKey, ticker, date)

	a.majorsMu.Lock()
	if a.majorsCache == nil {
		a.majorsCache = make(map[string]*majorsEntry)
	}
	entry := a.majorsCache[key]
	if entry == nil {
		entry = &majorsEntry{}
		a.majorsCache[key] = entry
	}
	now := time.Now()
	if entry.negative && now.Sub(entry.negativeAt) < majorsNegativeTTL {
		// The feed said it does not carry this session; serve any samples we
		// already cached instead of discarding them during the negative TTL.
		cached := append([]api.HistMajor(nil), entry.samples...)
		a.majorsMu.Unlock()
		return cached, nil
	}
	if !entry.retryAt.IsZero() && now.Before(entry.retryAt) {
		// A recent fetch failed transiently. Serve cached samples if there are
		// any; otherwise surface the error so a caller does not mistake a
		// backoff for an unavailable session and settle it.
		if len(entry.samples) > 0 {
			cached := append([]api.HistMajor(nil), entry.samples...)
			a.majorsMu.Unlock()
			return cached, nil
		}
		err := a.majorsErr[key]
		a.majorsMu.Unlock()
		if err == nil {
			err = errors.New("historical majors refresh backing off")
		}
		return nil, err
	}
	if !entry.fetched.IsZero() && now.Sub(entry.fetched) < majorsCacheTTL {
		// A successful empty response is a valid cached answer too; otherwise
		// a chart of an old/pruned session would poll the feed every 1.5s.
		cached := append([]api.HistMajor(nil), entry.samples...)
		a.majorsMu.Unlock()
		return cached, nil
	}
	if entry.flight != nil {
		// A refresh is already running. With data in hand, answer from the
		// cache instead of making this poll wait for the network.
		if len(entry.samples) > 0 {
			cached := append([]api.HistMajor(nil), entry.samples...)
			a.majorsMu.Unlock()
			return cached, nil
		}
		flight := entry.flight
		a.majorsMu.Unlock()
		select {
		case <-flight:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		a.majorsMu.Lock()
		entry = a.majorsCache[key]
		if entry == nil {
			a.majorsMu.Unlock()
			return nil, nil
		}
		cached := append([]api.HistMajor(nil), entry.samples...)
		err := a.majorsErr[key]
		a.majorsMu.Unlock()
		if err != nil && len(cached) > 0 {
			a.logMajorsRefreshError(ticker, err)
			return cached, nil
		}
		return cached, err
	}

	// Refresh from the newest cached bar so a revised last bar is fetched again.
	from := start
	if len(entry.samples) > 0 && entry.newest > from {
		from = entry.newest
	}
	flight := make(chan struct{})
	entry.flight = flight
	a.majorsMu.Unlock()

	var (
		samples []api.HistMajor
		err     error
	)
	if from <= end {
		// Detach the shared fetch from any one caller's request context: an
		// owner chart poll cancelling must not fail every waiter or arm backoff.
		// Keep it tied to the app lifecycle so shutdown cancels a hung Ninja
		// request promptly instead of waiting out the full 30 s timeout.
		base := a.bgCtx
		if base == nil {
			base = context.Background()
		}
		fetchCtx, cancel := context.WithTimeout(base, 30*time.Second)
		if a.majorsFetch != nil {
			samples, err = a.majorsFetch(fetchCtx, apiKey, ticker, from, end)
		} else {
			samples, err = a.apiClient.FetchHistoricalMajors(fetchCtx, apiKey, ticker, from, end)
		}
		cancel()
	}

	a.majorsMu.Lock()
	entry = a.majorsCache[key]
	if entry == nil {
		entry = &majorsEntry{}
		a.majorsCache[key] = entry
	}
	completed := time.Now()
	if err != nil {
		// Only an explicit "not carried" response is remembered for ten
		// minutes. A rate limit, 5xx or network failure keeps any cached
		// samples and retries after a short backoff instead of hiding the
		// ticker for ten minutes (or hammering the feed every chart poll).
		if majorsNotCarried(err) {
			// Remember an explicit "not carried" even when older samples are
			// cached; otherwise a 400/404 after a cache hit retries every 15 s.
			entry.negative = true
			entry.negativeAt = completed
		}
		entry.retryAt = completed.Add(majorsErrorBackoff)
	} else {
		entry.negative = false
		entry.retryAt = time.Time{}
		entry.samples = mergeMajors(entry.samples, samples)
		entry.fetched = completed
		if n := len(entry.samples); n > 0 {
			entry.newest = entry.samples[n-1].Timestamp
		}
	}
	entry.lastAttempt = completed
	if a.majorsErr == nil {
		a.majorsErr = make(map[string]error)
	}
	a.majorsErr[key] = err
	entry.flight = nil
	close(flight)
	a.pruneMajorsCacheLocked()
	cached := append([]api.HistMajor(nil), entry.samples...)
	a.majorsMu.Unlock()
	if err != nil && len(cached) > 0 {
		// Keep serving the cached session on a transient refresh failure; the
		// retryAt backoff still limits how often the feed is asked.
		a.logMajorsRefreshError(ticker, err)
		return cached, nil
	}
	return cached, err
}

func (a *App) logMajorsRefreshError(ticker string, err error) {
	if err == nil || a.debugPrint == nil {
		return
	}
	a.debugPrint(fmt.Sprintf("GetChartData: historical majors refresh for %s: %v", ticker, err), "error")
}

// majorsNotCarried reports whether the feed explicitly says it does not carry
// the ticker (400/404), as opposed to a transient failure.
func majorsNotCarried(err error) bool {
	var req *api.RequestError
	if errors.As(err, &req) {
		return req.StatusCode == http.StatusBadRequest || req.StatusCode == http.StatusNotFound
	}
	return false
}

// pruneMajorsCacheLocked keeps the cache bounded. Entries still in flight are
// kept so their waiters can finish.
func (a *App) pruneMajorsCacheLocked() {
	if len(a.majorsCache) <= majorsCacheMaxKeys {
		return
	}
	var oldestKey string
	var oldest time.Time
	for key, entry := range a.majorsCache {
		if entry.flight != nil || entry.warming {
			continue
		}
		stamp := entry.lastAttempt
		if stamp.IsZero() {
			stamp = entry.fetched
		}
		if stamp.IsZero() {
			stamp = entry.negativeAt
		}
		if oldestKey == "" || stamp.Before(oldest) {
			oldestKey, oldest = key, stamp
		}
	}
	if oldestKey != "" {
		delete(a.majorsCache, oldestKey)
		delete(a.majorsErr, oldestKey)
		if a.majorsStored != nil {
			delete(a.majorsStored, oldestKey)
		}
	}
}

// mergeMajors appends newer samples and drops any timestamp already held, so a
// refresh that overlaps the cache cannot duplicate a bar.
func mergeMajors(cached, fresh []api.HistMajor) []api.HistMajor {
	out := make([]api.HistMajor, 0, len(cached)+len(fresh))
	index := make(map[int64]int, len(cached))
	for _, sample := range cached {
		index[sample.Timestamp] = len(out)
		out = append(out, sample)
	}
	for _, sample := range fresh {
		if i, ok := index[sample.Timestamp]; ok {
			out[i] = sample
			continue
		}
		index[sample.Timestamp] = len(out)
		out = append(out, sample)
	}
	sortMajors(out)
	return out
}

func sortMajors(samples []api.HistMajor) {
	sort.Slice(samples, func(i, j int) bool { return samples[i].Timestamp < samples[j].Timestamp })
}
