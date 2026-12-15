package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
	"market-terminal/internal/database"
	"market-terminal/internal/scheduler"
	"market-terminal/internal/utils"
)

// fetchSemaphore bounds in-flight HTTP requests across every ticker batch to
// the connection pool size, so concurrent polls reuse pooled idle connections
// instead of opening a new TLS handshake per request. The per-batch worker
// cap that used to sit here never bound, because one batch is one ticker's
// handful of endpoints.
var fetchSemaphore = make(chan struct{}, config.HTTPPoolMaxSize)

// DataCollectionCoordinator coordinates data collection operations
type DataCollectionCoordinator struct {
	mu                  sync.RWMutex
	querySystem         *api.QuerySystem
	dataWriter          *database.DataWriter
	scheduler           *scheduler.UnifiedAdaptiveScheduler
	enabledTickers      []string
	getShuttingDown     func() bool
	getOpenCharts       func() []interface{}
	debugPrint          func(string, string)
	debugOn             func(string) bool
	perTickerScheduler  *scheduler.PerTickerScheduler // Reference to trigger immediate polling
	currentMarketDate   time.Time                     // Track current market date for rollover detection
	dateMonitorStopChan chan struct{}                 // Channel to stop date monitor
	dateMonitorWg       sync.WaitGroup                // Wait group for date monitor goroutine
	lifeCtx             context.Context               // canceled by Stop to abort in-flight batches
	lifeCancel          context.CancelFunc

	// ladderMu guards the per-ticker time of the last ladder-only endpoint poll,
	// so ladders are fetched on their own slower cadence while chart scalars
	// keep the poll cadence. A chart raising its own tick no longer drags every
	// ladder endpoint along with it.
	ladderMu        sync.Mutex
	lastLadderFetch map[string]time.Time

	// ingest holds the per-ticker acceptance counters. The ingest gate in Chunk
	// B decides whether a sample is written; every decision is counted here so
	// "why is this day thin" is answerable from one object instead of a log dig.
	ingestMu sync.Mutex
	ingest   IngestStats
}

// IngestStats counts what the ingest gate did, keyed per ticker. Each map is
// ticker -> count; a missing entry is zero.
//
//	Accepted             samples written
//	RejectedStale        fetch time - vendor time exceeded MaxSampleAge
//	RejectedOutOfSession vendor time outside [open-60s, close+60s]
//	RejectedNoTimestamp  the payload carried no timestamp
//	PlaceholderZero      a level field arrived as 0 and was nulled
//	OwnerMissing         the owning endpoint did not answer this poll
type IngestStats struct {
	Accepted             map[string]int64 `json:"accepted"`
	RejectedStale        map[string]int64 `json:"rejected_stale"`
	RejectedOutOfSession map[string]int64 `json:"rejected_out_of_session"`
	RejectedNoTimestamp  map[string]int64 `json:"rejected_no_timestamp"`
	PlaceholderZero      map[string]int64 `json:"placeholder_zero"`
	OwnerMissing         map[string]int64 `json:"owner_missing"`
}

// newIngestStats returns a stats object with every map allocated.
func newIngestStats() IngestStats {
	return IngestStats{
		Accepted:             make(map[string]int64),
		RejectedStale:        make(map[string]int64),
		RejectedOutOfSession: make(map[string]int64),
		RejectedNoTimestamp:  make(map[string]int64),
		PlaceholderZero:      make(map[string]int64),
		OwnerMissing:         make(map[string]int64),
	}
}

// bumpIngest increments one counter for a ticker under the ingest lock. A
// coordinator built with a zero value (a unit test of aggregateResults) has nil
// maps, so the whole set is initialised on first use.
func (dcc *DataCollectionCoordinator) bumpIngest(pick func(*IngestStats) map[string]int64, ticker string) {
	dcc.ingestMu.Lock()
	if dcc.ingest.Accepted == nil {
		dcc.ingest = newIngestStats()
	}
	pick(&dcc.ingest)[ticker]++
	dcc.ingestMu.Unlock()
}

// IngestSnapshot returns a copy of the counters so a caller can log or serve it
// without holding the lock.
func (dcc *DataCollectionCoordinator) IngestSnapshot() IngestStats {
	dcc.ingestMu.Lock()
	defer dcc.ingestMu.Unlock()
	if dcc.ingest.Accepted == nil {
		dcc.ingest = newIngestStats()
	}
	out := newIngestStats()
	copyCounts := func(dst, src map[string]int64) {
		for k, v := range src {
			dst[k] = v
		}
	}
	copyCounts(out.Accepted, dcc.ingest.Accepted)
	copyCounts(out.RejectedStale, dcc.ingest.RejectedStale)
	copyCounts(out.RejectedOutOfSession, dcc.ingest.RejectedOutOfSession)
	copyCounts(out.RejectedNoTimestamp, dcc.ingest.RejectedNoTimestamp)
	copyCounts(out.PlaceholderZero, dcc.ingest.PlaceholderZero)
	copyCounts(out.OwnerMissing, dcc.ingest.OwnerMissing)
	// Placeholder zeros are counted on the writer (splitCollectedFields runs
	// there), so read its per-ticker totals rather than duplicating them.
	if dcc.dataWriter != nil {
		for ticker, n := range dcc.dataWriter.PlaceholderZeroCounts() {
			out.PlaceholderZero[ticker] = n
		}
	}
	return out
}

// NewDataCollectionCoordinator creates a new data collection coordinator
func NewDataCollectionCoordinator(
	querySystem *api.QuerySystem,
	dataWriter *database.DataWriter,
	scheduler *scheduler.UnifiedAdaptiveScheduler,
	enabledTickers []string,
	getShuttingDown func() bool,
	getOpenCharts func() []interface{},
	debugPrint func(string, string),
) *DataCollectionCoordinator {
	tickers := make([]string, len(enabledTickers))
	copy(tickers, enabledTickers)
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	return &DataCollectionCoordinator{
		querySystem:         querySystem,
		dataWriter:          dataWriter,
		scheduler:           scheduler,
		enabledTickers:      tickers,
		getShuttingDown:     getShuttingDown,
		getOpenCharts:       getOpenCharts,
		debugPrint:          debugPrint,
		perTickerScheduler:  nil, // Will be set by app.go after scheduler is created
		currentMarketDate:   utils.GetMarketDate(),
		dateMonitorStopChan: nil, // Will be created when monitor starts
		lifeCtx:             lifeCtx,
		lifeCancel:          lifeCancel,
		lastLadderFetch:     make(map[string]time.Time),
		ingest:              newIngestStats(),
	}
}

// Stop cancels the lifecycle context used by in-flight batches, so shutdown
// does not wait out API retry delays.
func (dcc *DataCollectionCoordinator) Stop() {
	if dcc != nil && dcc.lifeCancel != nil {
		dcc.lifeCancel()
	}
}

// SetDebugGate skips formatting log lines when the category is disabled.
func (dcc *DataCollectionCoordinator) SetDebugGate(fn func(string) bool) {
	dcc.debugOn = fn
}

func (dcc *DataCollectionCoordinator) logf(category, format string, args ...interface{}) {
	if dcc.debugOn != nil && !dcc.debugOn(category) {
		return
	}
	if dcc.debugPrint == nil {
		return
	}
	dcc.debugPrint(fmt.Sprintf(format, args...), category)
}

// SetPerTickerScheduler sets the per-ticker scheduler reference (called by app.go)
func (dcc *DataCollectionCoordinator) SetPerTickerScheduler(perTickerScheduler *scheduler.PerTickerScheduler) {
	dcc.mu.Lock()
	defer dcc.mu.Unlock()
	dcc.perTickerScheduler = perTickerScheduler
}

// StartDateRolloverMonitor starts a goroutine that monitors for date rollover
// When date rollover is detected (at 8:30 AM ET or on first open after market open),
// it flushes all pending writes and triggers immediate polling for all tickers
func (dcc *DataCollectionCoordinator) StartDateRolloverMonitor() {
	dcc.mu.Lock()
	defer dcc.mu.Unlock()

	if dcc.dateMonitorStopChan != nil {
		dcc.debugPrint("Date rollover monitor already running", "coordinator")
		return
	}

	stopChan := make(chan struct{})
	dcc.dateMonitorStopChan = stopChan
	dcc.dateMonitorWg.Add(1)

	go dcc.dateRolloverMonitor(stopChan)
	dcc.debugPrint("Date rollover monitor started", "coordinator")
	log.Printf("DataCollectionCoordinator: Date rollover monitor started (current market date: %s)",
		dcc.currentMarketDate.Format("2006-01-02"))
}

// StopDateRolloverMonitor stops the date rollover monitor
func (dcc *DataCollectionCoordinator) StopDateRolloverMonitor() {
	dcc.mu.Lock()
	stopChan := dcc.dateMonitorStopChan
	dcc.dateMonitorStopChan = nil
	dcc.mu.Unlock()

	if stopChan != nil {
		close(stopChan)
		dcc.dateMonitorWg.Wait()
		dcc.debugPrint("Date rollover monitor stopped", "coordinator")
	}
}

// dateRolloverMonitor monitors for date rollover and handles it.
// stopChan is the channel Start created. Stop nils the struct field, so the
// goroutine must keep this local copy or a stop during checkDateRollover
// makes the next select wait on nil and Wait never returns.
func (dcc *DataCollectionCoordinator) dateRolloverMonitor(stopChan <-chan struct{}) {
	defer dcc.dateMonitorWg.Done()

	// Check every 30 seconds for date rollover
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	dcc.debugPrint("Date rollover monitor: Starting monitoring loop", "coordinator")

	for {
		select {
		case <-stopChan:
			dcc.debugPrint("Date rollover monitor: Stop signal received", "coordinator")
			return
		case <-ticker.C:
			dcc.checkDateRollover()
		}
	}
}

// checkDateRollover checks if the market date has changed and handles rollover
func (dcc *DataCollectionCoordinator) checkDateRollover() {
	dcc.mu.Lock()
	oldDate := dcc.currentMarketDate
	dcc.mu.Unlock()

	// Get current market date
	newDate := utils.GetMarketDate()

	// Extract just the date part (ignore time) for comparison
	oldDateOnly := time.Date(oldDate.Year(), oldDate.Month(), oldDate.Day(), 0, 0, 0, 0, oldDate.Location())
	newDateOnly := time.Date(newDate.Year(), newDate.Month(), newDate.Day(), 0, 0, 0, 0, newDate.Location())

	// Check if date has changed
	if !oldDateOnly.Equal(newDateOnly) {
		dcc.logf("coordinator", "Date rollover detected: %s -> %s",
			oldDateOnly.Format("2006-01-02"), newDateOnly.Format("2006-01-02"))
		log.Printf("DataCollectionCoordinator: ===== DATE ROLLOVER DETECTED: %s -> %s =====",
			oldDateOnly.Format("2006-01-02"), newDateOnly.Format("2006-01-02"))

		// Update tracked date
		dcc.mu.Lock()
		dcc.currentMarketDate = newDate
		dcc.mu.Unlock()

		// Flush all pending writes for the old date
		dcc.debugPrint("Date rollover: Flushing all pending writes for old date", "coordinator")
		if err := dcc.dataWriter.FlushAllTickers(); err != nil {
			dcc.logf("error", "Date rollover: Error flushing all tickers: %v", err)
			log.Printf("DataCollectionCoordinator: ERROR - Failed to flush all tickers on date rollover: %v", err)
		} else {
			dcc.debugPrint("Date rollover: Successfully flushed all tickers", "coordinator")
			log.Printf("DataCollectionCoordinator: Successfully flushed all tickers on date rollover")
		}

		// Trigger immediate polling for all enabled tickers
		dcc.mu.RLock()
		perTickerScheduler := dcc.perTickerScheduler
		dcc.mu.RUnlock()

		if perTickerScheduler != nil {
			if utils.IsMarketOpen() {
				dcc.debugPrint("Date rollover: Triggering immediate polling for all tickers", "coordinator")
				log.Printf("DataCollectionCoordinator: Triggering immediate polling for all tickers on date rollover")
				perTickerScheduler.TriggerImmediatePolling()
			} else {
				// The 08:30 ET rollover precedes the 09:30 open; ticker loops
				// are already parked on the open-aligned timer, so a closed
				// market trigger would just be skipped.
				dcc.debugPrint("Date rollover: Market closed; ticker loops will wake at the next session open", "coordinator")
				log.Printf("DataCollectionCoordinator: Date rollover before open; ticker loops will wake at next session open")
			}
		} else {
			dcc.debugPrint("Date rollover: WARNING - perTickerScheduler is nil, cannot trigger polling", "error")
			log.Printf("DataCollectionCoordinator: WARNING - perTickerScheduler is nil, cannot trigger polling on date rollover")
		}

		dcc.logf("coordinator", "Date rollover: Completed handling rollover to %s",
			newDateOnly.Format("2006-01-02"))
		log.Printf("DataCollectionCoordinator: Date rollover handling completed for %s",
			newDateOnly.Format("2006-01-02"))
	}
}

// UpdateEnabledTickers updates which tickers are eligible for collection.
func (dcc *DataCollectionCoordinator) UpdateEnabledTickers(tickers []string) {
	dcc.mu.Lock()
	defer dcc.mu.Unlock()
	dcc.enabledTickers = make([]string, len(tickers))
	copy(dcc.enabledTickers, tickers)
	log.Printf("DataCollectionCoordinator: Updated enabled tickers to %d: %v", len(tickers), tickers)
}

// ProcessTickerBatch processes a batch of tickers
func (dcc *DataCollectionCoordinator) ProcessTickerBatch(tickers []string) {
	if len(tickers) == 0 {
		dcc.debugPrint("ProcessTickerBatch called with empty ticker list", "coordinator")
		return
	}

	dcc.logf("coordinator", "ProcessTickerBatch called with %d tickers: %v", len(tickers), tickers)

	// Check if shutting down
	if dcc.getShuttingDown() {
		dcc.debugPrint("Shutting down, skipping batch", "coordinator")
		return
	}

	// Skip the batch entirely while rate limited (429 backoff)
	rateLimitTracker := dcc.scheduler.GetRateLimitTracker()
	if rateLimitTracker.IsRateLimited() {
		utils.Logf("[RATE-LIMIT] Skipping batch for %v (retry in %.0fs)",
			tickers, rateLimitTracker.RetryAfterSeconds())
		return
	}

	dcc.mu.RLock()
	enabled := make([]string, len(dcc.enabledTickers))
	copy(enabled, dcc.enabledTickers)
	dcc.mu.RUnlock()

	validatedQueries := dcc.querySystem.BuildValidatedQueries(tickers, enabled)
	if len(validatedQueries) == 0 {
		dcc.debugPrint("No queries to run - skipping batch", "coordinator")
		return
	}
	// Chart-critical endpoints keep the poll cadence at every tick. Ladder-only
	// endpoints are fetched on their own slower cadence: the ladder storage
	// already samples every few seconds, so polling them every second only
	// spends quota. The result is the same stored ladder density with fewer
	// requests.
	validatedQueries = dcc.gateLadderEndpoints(validatedQueries)
	dcc.logf("coordinator", "Validated %d queries", len(validatedQueries))

	// One 429 cancels the rest of this wave. A call already inside Do stops
	// with the context; later batches still wait out the limiter backoff.
	// The lifecycle context also cancels the wave on shutdown, so a slow API
	// retry cannot hold quit for its full timeout.
	base := dcc.lifeCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	defer cancel()

	// Execute queries in parallel, bounded globally so every ticker batch
	// shares one pool of connections.
	//
	// The batch's fetch time is taken once, before the requests go out, so every
	// endpoint in this wave is aged against the same instant. It is what the
	// per-endpoint staleness gate (D2) compares each endpoint's own vendor time
	// against.
	fetchedAt := time.Now()
	results := make(map[api.Query]map[string]interface{})
	fetchErrors := make(map[api.Query]error)
	var wg sync.WaitGroup
	var mu sync.Mutex
	fetchTimes := make(map[api.Query]time.Time)
	tickerFetchAt := make(map[string]time.Time)

	for _, query := range validatedQueries {
		wg.Add(1)
		go func(q api.Query) {
			defer wg.Done()

			// Acquire the shared semaphore
			fetchSemaphore <- struct{}{}
			defer func() { <-fetchSemaphore }()

			// Skip remaining queries once this wave is cancelled or the backoff is set.
			if ctx.Err() != nil || rateLimitTracker.IsRateLimited() {
				return
			}

			// Use this query's own start time for the endpoint staleness gate:
			// waiting behind the semaphore is not part of the request window.
			startedAt := time.Now()
			mu.Lock()
			fetchTimes[q] = startedAt
			mu.Unlock()

			// Fetch endpoint
			result, err := dcc.querySystem.GetClient().FetchEndpoint(ctx, q.Endpoint, q.Ticker)
			var rateLimitErr *api.RateLimitError
			if errors.As(err, &rateLimitErr) {
				cancel()
			}
			dcc.recordRequestOutcome(rateLimitTracker, q.Endpoint, result, err)

			mu.Lock()
			if err != nil {
				fetchErrors[q] = err
			} else {
				results[q] = result
			}
			finishedAt := time.Now()
			if prev, ok := tickerFetchAt[q.Ticker]; !ok || finishedAt.After(prev) {
				tickerFetchAt[q.Ticker] = finishedAt
			}
			mu.Unlock()
		}(query)
	}

	wg.Wait()

	// Aggregate results by ticker in endpoint order, not map iteration order.
	// The per-endpoint gates need the batch's fetch time to age each endpoint
	// against the same instant.
	tickerData := dcc.aggregateResultsAtTimes(validatedQueries, results, fetchErrors, fetchedAt, fetchTimes)

	for ticker, data := range tickerData {
		if len(data) == 0 {
			dcc.logf("coordinator", "No data collected for %s", ticker)
			continue
		}
		dcc.logf("coordinator", "Processing completed data for %s (fields: %d)", ticker, len(data))
		reference := fetchedAt
		if t, ok := tickerFetchAt[ticker]; ok {
			reference = t
		}
		dcc.processCompletedTickerDataAt(ticker, data, reference)
	}
}

// IsChartCriticalEndpoint reports whether an endpoint carries the chart's
// scalar columns (spot, zero_gamma, major levels). These must be fetched at the
// poll cadence so the chart's own lines stay live. Every other endpoint the app
// polls supplies only ladder depth, which is sampled more slowly anyway.
func IsChartCriticalEndpoint(endpoint string) bool {
	switch endpoint {
	case "classic_zero", "state_zero", "gamma_zero", "orderflow":
		// These are the endpoints a chart reads its scalars from: spot,
		// zero_gamma, and the major levels (see api.ChartScalarSource). The
		// other zero-DTE tiers (delta, vanna, charm) supply ladder depth only.
		return true
	}
	return false
}

// gateLadderEndpoints drops the ladder-only queries that are not yet due on the
// slower ladder cadence, keeping every chart-critical query. It records the
// per-ticker time of the first ladder query it keeps so the next tick can defer
// again. When no ladder cadence is configured (<= 0) every query is kept.
func (dcc *DataCollectionCoordinator) gateLadderEndpoints(queries []api.Query) []api.Query {
	settings := dcc.querySystem.Settings()
	cadence := database.ProfileSampleSeconds(settings)
	if cadence <= 1 {
		// 1s (or less) means ladders keep the poll cadence: nothing to defer.
		return queries
	}
	now := time.Now()
	dcc.ladderMu.Lock()
	defer dcc.ladderMu.Unlock()

	kept := make([]api.Query, 0, len(queries))
	ladderDue := make(map[string]bool, len(queries))
	for _, q := range queries {
		if IsChartCriticalEndpoint(q.Endpoint) {
			kept = append(kept, q)
			continue
		}
		if _, decided := ladderDue[q.Ticker]; !decided {
			last, seen := dcc.lastLadderFetch[q.Ticker]
			ladderDue[q.Ticker] = !seen || now.Sub(last) >= time.Duration(cadence*float64(time.Second))
			if ladderDue[q.Ticker] {
				dcc.lastLadderFetch[q.Ticker] = now
			}
		}
		if ladderDue[q.Ticker] {
			kept = append(kept, q)
		}
	}
	return kept
}

// recordRequestOutcome feeds request results into the rate limit tracker.
// On 429 it activates the global backoff (honoring Retry-After when provided);
// on success it records the request and any X-RateLimit-* headers.
func (dcc *DataCollectionCoordinator) recordRequestOutcome(
	tracker *scheduler.RateLimitTracker,
	endpoint string,
	result map[string]interface{},
	err error,
) {
	now := float64(time.Now().Unix())

	if err != nil {
		var rateLimitErr *api.RateLimitError
		if errors.As(err, &rateLimitErr) {
			retryAfter := 0.0
			if rateLimitErr.RetryAfter != "" {
				if v, parseErr := strconv.ParseFloat(rateLimitErr.RetryAfter, 64); parseErr == nil {
					retryAfter = v
				}
			}
			tracker.HandleRateLimitError(retryAfter)
			utils.Logf("[RATE-LIMIT] 429 rate limit hit (%s) - backing off %.0fs",
				rateLimitErr.Endpoint, tracker.RetryAfterSeconds())
		}
		return
	}

	var headers map[string]string
	if result != nil {
		if h, ok := result["_response_headers"].(map[string]string); ok {
			headers = h
		}
	}
	tracker.RecordRequest(endpoint, now, headers)
}

// tiers returns the account's subscription tiers, which decide column owners.
func (dcc *DataCollectionCoordinator) tiers() []string {
	if dcc.querySystem == nil {
		return nil
	}
	if s := dcc.querySystem.Settings(); s != nil {
		return s.APISubscriptionTiers
	}
	return nil
}

// keepChartScalar reports whether this endpoint may write the shared chart
// column. Only the column's owner endpoint (for the account's tiers) may write
// it; a field with no fixed owner keeps the old last-write behaviour.
//
// This is stricter than "lowest rank present wins": if classic_zero failed this
// poll, state_zero must not stand in for it — a 1 DTE level is not a 0 DTE
// zero-gamma. The column is left NULL, counted as OwnerMissing, and a later
// poll with the real owner fills it.
func keepChartScalar(written map[string]map[string]int, ticker, endpoint, field string, tiers []string) (allowed bool, ownerMissing bool) {
	owners, owned := api.ChartScalarSource(field)
	if !owned {
		return true, false
	}
	// No tier information (a bare coordinator, e.g. a unit test of the merge)
	// means "every rank is allowed": fall back to lowest-rank-present-wins.
	if len(tiers) == 0 {
		rank, ok := owners[endpoint]
		if !ok {
			return false, false
		}
		ranks := written[ticker]
		if ranks == nil {
			ranks = make(map[string]int)
			written[ticker] = ranks
		}
		if prev, seen := ranks[field]; seen && rank >= prev {
			return false, false
		}
		ranks[field] = rank
		return true, false
	}
	owner, hasOwner := api.OwnerEndpoint(field, tiers)
	if !hasOwner {
		// No tier owns this column, so nobody writes it.
		return false, true
	}
	if endpoint != owner {
		return false, false // a non-owner endpoint simply has nothing to say
	}
	rank, ok := owners[endpoint]
	if !ok {
		return false, true
	}
	ranks := written[ticker]
	if ranks == nil {
		ranks = make(map[string]int)
		written[ticker] = ranks
	}
	// The owner may write each column once per poll; a duplicate from the same
	// endpoint (planned twice) does not overwrite.
	if _, seen := ranks[field]; seen {
		return false, false
	}
	ranks[field] = rank
	return true, false
}

// aggregateResults merges endpoint payloads in the order they were planned.
// Scalars still share one map. Arrays and objects are kept under profiles[endpoint]
// so two ladders that both use "strikes" do not overwrite each other.
// A null from a later endpoint does not erase a value already kept.
// The row timestamp is the newest timestamp across the endpoints.
//
// It runs the merge with no fetch-time reference, so the per-endpoint staleness
// gate (D2) is inert here. Production goes through aggregateResultsAt with the
// batch's fetch time; unit tests that only exercise merge behaviour keep using
// this entry point unchanged.
func (dcc *DataCollectionCoordinator) aggregateResults(
	queries []api.Query,
	results map[api.Query]map[string]interface{},
	fetchErrors map[api.Query]error,
) map[string]map[string]interface{} {
	return dcc.aggregateResultsAt(queries, results, fetchErrors, time.Time{})
}

// aggregateResultsAt merges endpoint payloads, gating each endpoint on its OWN
// vendor timestamp.
//
// D2: an endpoint whose own vendor time is more than MaxSampleAgeSeconds older
// than fetchedAt contributes no scalars and no ladder, so a fresh sibling cannot
// stamp its stale values with the newer row time. It is counted under
// RejectedStale as "<ticker>:<endpoint>", not the bare ticker, so the offending
// endpoint is visible. A gated-out endpoint does not set the row time either: a
// row must not gain a timestamp from an endpoint whose values were dropped. If
// every endpoint is gated out, the ticker has no timestamp and the sample is
// rejected downstream, exactly as MGT-007 describes.
//
// fetchedAt zero means "no fetch-time reference" and disables the age gate.
func (dcc *DataCollectionCoordinator) aggregateResultsAt(
	queries []api.Query,
	results map[api.Query]map[string]interface{},
	fetchErrors map[api.Query]error,
	fetchedAt time.Time,
) map[string]map[string]interface{} {
	return dcc.aggregateResultsAtTimes(queries, results, fetchErrors, fetchedAt, nil)
}

func (dcc *DataCollectionCoordinator) aggregateResultsAtTimes(
	queries []api.Query,
	results map[api.Query]map[string]interface{},
	fetchErrors map[api.Query]error,
	fetchedAt time.Time,
	fetchTimes map[api.Query]time.Time,
) map[string]map[string]interface{} {
	tickerData := make(map[string]map[string]interface{})
	newest := make(map[string]float64)
	haveTS := make(map[string]bool)
	scalarRank := make(map[string]map[string]int)
	// Per-ticker map of endpoint -> that endpoint's own vendor timestamp. It is
	// carried out of the merge under "_endpoint_ts" so the writer can stamp
	// each ladder correctly.
	endpointTS := make(map[string]map[string]float64)
	// Per-ticker map of scalar field -> the vendor timestamp of the endpoint
	// that wrote it. It is carried out under "_scalar_ts" and stored per row, so
	// the main window can show a field's age from its own owner rather than the
	// newest sample's (D2 display).
	scalarTS := make(map[string]map[string]float64)

	maxAge := dcc.maxSampleAgeSeconds()

	for _, query := range queries {
		data, exists := tickerData[query.Ticker]
		if !exists {
			data = make(map[string]interface{})
			tickerData[query.Ticker] = data
		}
		result := results[query]
		if result == nil {
			continue
		}
		queryFetched := fetchedAt
		if fetchTimes != nil {
			if t, ok := fetchTimes[query]; ok {
				queryFetched = t
			}
		}
		fetchedUnix := 0.0
		if !queryFetched.IsZero() {
			fetchedUnix = float64(queryFetched.Unix())
		}
		// D3: an endpoint with no timestamp of its own contributes nothing. It
		// must not borrow a sibling's time to look current, which is MGT-007's
		// defect applied per endpoint. Without this, classic_zero's zero_gamma
		// and its ladder were stored at gamma_zero's timestamp.
		rawTS, hasTS := floatFrom(result["timestamp"])
		if !hasTS {
			dcc.bumpIngest(func(s *IngestStats) map[string]int64 { return s.RejectedNoTimestamp }, query.Ticker+":"+query.Endpoint)
			dcc.logf("coordinator", "Dropping %s:%s: no vendor timestamp", query.Ticker, query.Endpoint)
			continue
		}
		ts := unixSeconds(rawTS)
		// D2: this endpoint's own vendor time is aged against the batch's fetch
		// time, not against a fresher sibling's timestamp. A stale endpoint's
		// scalars and ladder must not be stored at the newer row time, so it
		// contributes nothing at all.
		age := fetchedUnix - ts
		if fetchedUnix > 0 && (age > float64(maxAge) || age < -float64(maxAge)) {
			dcc.bumpIngest(func(s *IngestStats) map[string]int64 { return s.RejectedStale }, query.Ticker+":"+query.Endpoint)
			dcc.logf("coordinator", "Dropping %s:%s: timestamp outside +/-%ds of fetch (age %.0fs)",
				query.Ticker, query.Endpoint, maxAge, age)
			continue
		}
		// Keep each endpoint's own vendor timestamp alongside the merged row
		// time, so a stale ladder is stored at its real time, not the newest.
		m := endpointTS[query.Ticker]
		if m == nil {
			m = make(map[string]float64)
			endpointTS[query.Ticker] = m
		}
		m[query.Endpoint] = ts
		if !haveTS[query.Ticker] || ts > newest[query.Ticker] {
			newest[query.Ticker] = ts
			haveTS[query.Ticker] = true
		}
		endpointPayload := make(map[string]interface{})
		hasProfile := false
		for key, value := range result {
			if key == "_response_headers" || key == "_response_time" || key == "timestamp" {
				continue
			}
			if isBlank(value) {
				continue
			}
			if isProfileValue(value) {
				endpointPayload[key] = value
				hasProfile = true
				continue
			}
			endpointPayload[key] = value
			if allowed, _ := keepChartScalar(scalarRank, query.Ticker, query.Endpoint, key, dcc.tiers()); allowed {
				data[key] = value
				m := scalarTS[query.Ticker]
				if m == nil {
					m = make(map[string]float64)
					scalarTS[query.Ticker] = m
				}
				m[key] = ts
			}
		}
		if hasProfile {
			profs, _ := data["profiles"].(map[string]interface{})
			if profs == nil {
				profs = make(map[string]interface{})
				data["profiles"] = profs
			}
			profs[query.Endpoint] = endpointPayload
		}
	}

	// A chart column the strict-ownership gate left NULL: its owner endpoint did
	// not answer this poll (or answered without the value). Count it per field so
	// a silent owner failure is visible instead of showing as "thin data".
	for ticker, fields := range tickerData {
		for _, field := range chartScalarFields() {
			if _, ok := fields[field]; ok {
				continue
			}
			dcc.bumpIngest(func(s *IngestStats) map[string]int64 { return s.OwnerMissing }, ticker+":"+field)
		}
	}
	for ticker, data := range tickerData {
		if haveTS[ticker] {
			data["timestamp"] = newest[ticker]
		}
		// The per-endpoint times ride out of the merge under a private key. The
		// writer reads and removes it; it must never be stored as a scalar.
		if m := endpointTS[ticker]; len(m) > 0 {
			data["_endpoint_ts"] = m
		}
		// Each scalar's owning endpoint time, for the main window's per-field
		// age. The writer reads and removes it, storing it as "<field>_ts".
		if m := scalarTS[ticker]; len(m) > 0 {
			data["_scalar_ts"] = m
		}
	}

	for query, err := range fetchErrors {
		dcc.debugPrint("Error fetching "+query.Endpoint+" for "+query.Ticker+": "+err.Error(), "api")
	}

	return tickerData
}

func floatFrom(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func unixSeconds(v float64) float64 {
	if v > 1e10 {
		return v / 1000
	}
	return v
}

func isProfileValue(v interface{}) bool {
	switch v.(type) {
	case []interface{}, map[string]interface{}, json.RawMessage:
		return true
	default:
		return false
	}
}

// chartScalarFields are the level columns a chart reads and that at least one
// endpoint must supply. A missing one is an OwnerMissing event.
func chartScalarFields() []string {
	return []string{"spot", "zero_gamma", "major_pos_vol", "major_neg_vol"}
}

func isBlank(v interface{}) bool {
	if v == nil {
		return true
	}
	raw, ok := v.(json.RawMessage)
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// maxSampleAgeSeconds is the configured age limit for a live sample, or the
// default when unset. The per-endpoint gate (D2) and the whole-sample gate
// (MGT-006) must agree on it, so both read it here.
func (dcc *DataCollectionCoordinator) maxSampleAgeSeconds() int {
	if dcc.querySystem != nil {
		if settings := dcc.querySystem.Settings(); settings != nil && settings.MaxSampleAgeSeconds > 0 {
			return settings.MaxSampleAgeSeconds
		}
	}
	return config.DefaultMaxSampleAgeSeconds
}

// rejectSample decides whether a live sample must be dropped, and returns why:
// "stale" (older than MaxSampleAgeSeconds) or "out_of_session" (its vendor time
// is outside the current session). "" means accept. Recovery passes never call
// this: they carry their own date and range.
func (dcc *DataCollectionCoordinator) rejectSample(ticker string, vendorTS, fetchedAt float64) string {
	maxAge := dcc.maxSampleAgeSeconds()
	// A snapshot stamped in the future relative to fetch is as wrong as an old
	// one; check both sides of the age window.
	age := fetchedAt - vendorTS
	if age > float64(maxAge) || age < -float64(maxAge) {
		return "stale"
	}

	// The session the sample belongs to is the market date at fetch time, with
	// the 8:30 ET rollover already applied, so a 07:59 pre-open snapshot maps to
	// the previous session rather than being compared against "today".
	fetchedET := time.Unix(int64(fetchedAt), 0).In(utils.GetMarketTimezone())
	lo, hi := utils.SessionBoundsWithSkew(utils.GetMarketDateForDate(fetchedET))
	if vendorTS < lo || vendorTS > hi {
		return "out_of_session"
	}
	return ""
}

// ProcessCompletedTickerData writes completed ticker data.
func (dcc *DataCollectionCoordinator) ProcessCompletedTickerData(ticker string, data map[string]interface{}) {
	dcc.processCompletedTickerDataAt(ticker, data, time.Time{})
}

// processCompletedTickerDataAt is ProcessCompletedTickerData with the batch's
// fetch timestamp. Using the same reference instant as the per-endpoint gate
// prevents a slow batch from rejecting a sample that was fresh when fetched.
func (dcc *DataCollectionCoordinator) processCompletedTickerDataAt(ticker string, data map[string]interface{}, fetchedAt time.Time) {
	// Calculate timestamp
	currentTime := float64(time.Now().Unix())
	referenceTime := currentTime
	if !fetchedAt.IsZero() {
		referenceTime = float64(fetchedAt.Unix())
	}
	var timestampSeconds float64
	if apiTimestamp, ok := data["timestamp"].(float64); ok {
		// Check if timestamp is in milliseconds (> 1e10)
		if apiTimestamp > 1e10 {
			timestampSeconds = apiTimestamp / 1000.0
		} else {
			timestampSeconds = apiTimestamp
		}
	} else {
		// MGT-007: no vendor timestamp. Never stamp it with time.Now() — that
		// fabricates a collection time the vendor did not give, and it silently
		// files the sample wherever the fetch happened to run. Drop and count.
		dcc.bumpIngest(func(s *IngestStats) map[string]int64 { return s.RejectedNoTimestamp }, ticker)
		return
	}

	// MGT-006: session and age gate. A live poll's sample must be stamped inside
	// the current session (a little slack for the first second) and must not be
	// older than MaxSampleAgeSeconds. The opening poll otherwise receives the
	// vendor's pre-open snapshot and files it 16 hours out of session.
	if reason := dcc.rejectSample(ticker, timestampSeconds, referenceTime); reason != "" {
		switch reason {
		case "stale":
			dcc.bumpIngest(func(s *IngestStats) map[string]int64 { return s.RejectedStale }, ticker)
		default:
			dcc.bumpIngest(func(s *IngestStats) map[string]int64 { return s.RejectedOutOfSession }, ticker)
		}
		dcc.logf("coordinator", "Rejecting %s sample at %.0f: %s", ticker, timestampSeconds, reason)
		return
	}

	// Check if shutting down
	if dcc.getShuttingDown() {
		return
	}

	// Determine priority based on ticker visibility
	priority := 1 // Default to MEDIUM priority
	openCharts := dcc.getOpenCharts()
	if openCharts != nil {
		// Check if ticker is in any open chart
		for _, chartTicker := range openCharts {
			if chartTickerStr, ok := chartTicker.(string); ok && chartTickerStr == ticker {
				priority = 0 // HIGH priority for displayed tickers
				break
			}
		}
	}

	isActive := priority == 0
	// Accepted: the sample has a vendor timestamp, is in session, and is fresh.
	dcc.bumpIngest(func(s *IngestStats) map[string]int64 { return s.Accepted }, ticker)
	dcc.logf("coordinator", "Writing %s (timestamp: %.0f, fields: %d, priority: %d)",
		ticker, timestampSeconds, len(data), priority)
	if dcc.dataWriter == nil {
		// A coordinator built without a writer (tests, or a failed startup)
		// still counts the sample; there is simply nowhere to put it.
		return
	}
	// MGT-019: hand the sample to the ticker's single bounded writer queue
	// instead of a fire-and-forget goroutine. Writes per ticker stay ordered, a
	// full queue is counted, and the writer records lastCommitted/writeErrors so
	// the UI can show when writes stop landing.
	dcc.dataWriter.Enqueue(database.WriteRequest{
		Ticker:    ticker,
		Timestamp: timestampSeconds,
		Data:      data,
		IsActive:  isActive,
	})
}
