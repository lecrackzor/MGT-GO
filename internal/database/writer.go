package database

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// DataWriter handles writing market data to SQLite databases
type DataWriter struct {
	pool             *ConnectionPool
	writerLock       *WriterLock
	mu               sync.RWMutex
	dataDir          atomic.Value               // string; read without dw.mu from flush paths
	pendingWrites    map[string][]*PendingWrite // ticker -> []PendingWrite
	firstPendingTime map[string]time.Time       // When first pending write was added (for flush timing)
	lastFlushTime    map[string]time.Time       // When last flush occurred
	settings         *config.Settings
	debugPrint       func(string, string)
	debugOn          func(string) bool

	schemaMu     sync.Mutex
	knownColumns map[string]map[string]bool

	// One flush at a time per ticker. The value is *sync.Mutex.
	tickerFlush sync.Map

	// profileHeads caches the newest stored ladder per file and endpoint so a
	// flush does not rebuild the delta chain from disk.
	profileMu    sync.Mutex
	profileHeads map[string]profileHead

	// failNextProfileFlush makes the next profile commit return an error.
	// Chart rows for that flush stay committed. Tests use it to prove the
	// ladder is retried on the following flush.
	failNextProfileFlush atomic.Bool
	// failNextWrite makes the next WriteDataEntry return an error before it
	// touches the disk. Tests use it to prove the health counters move (MGT-019).
	failNextWrite atomic.Bool

	// Background flusher
	stopChan  chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error

	// placeholderZeros counts, per ticker, level fields dropped at ingest for
	// arriving as 0 (the vendor placeholder). It is the write-side count the
	// ingest stats report; the read side masks stored zeros separately.
	placeholderMu    sync.Mutex
	placeholderZeros map[string]int64

	// MGT-019: write health. Each ticker has one bounded queue drained by one
	// goroutine, so writes are ordered and a failed write is counted instead of
	// vanishing into a fire-and-forget goroutine. lastCommitted is the newest
	// vendor timestamp that reached disk; a header chip turns red when it stops
	// advancing during a session.
	healthMu      sync.Mutex
	lastCommitted map[string]float64
	writeErrors   map[string]int64

	queueMu      sync.Mutex
	queues       map[string]*writeQueue
	queuesClosed bool

	// asyncMu guards the async flush goroutines started by WriteDataEntry.
	// Close marks asyncClosed under asyncMu and then waits, so no Add can race
	// Wait and no flush can run against the pool after it is closed.
	asyncMu     sync.Mutex
	asyncClosed bool
	asyncWG     sync.WaitGroup
	// closed (guarded by mu) rejects new direct WriteDataEntry calls after
	// Close has drained the queues and snapshotted the final pending writes.
	closed bool
}

// addPlaceholderZeros records n placeholder level zeros for a ticker.
func (dw *DataWriter) addPlaceholderZeros(ticker string, n int) {
	dw.placeholderMu.Lock()
	if dw.placeholderZeros == nil {
		dw.placeholderZeros = make(map[string]int64)
	}
	dw.placeholderZeros[ticker] += int64(n)
	dw.placeholderMu.Unlock()
}

// PlaceholderZeroCounts returns a copy of the placeholder-zero counts per ticker.
func (dw *DataWriter) PlaceholderZeroCounts() map[string]int64 {
	dw.placeholderMu.Lock()
	defer dw.placeholderMu.Unlock()
	out := make(map[string]int64, len(dw.placeholderZeros))
	for k, v := range dw.placeholderZeros {
		out[k] = v
	}
	return out
}

// WriteRequest is one sample handed to the per-ticker writer queue (MGT-019).
type WriteRequest struct {
	Ticker    string
	Timestamp float64
	Data      map[string]interface{}
	IsActive  bool
}

// writeQueueCap bounds how many samples may wait for one ticker before a new
// one is dropped with a counted error. A backlog this deep means writes are not
// keeping up; dropping and counting is better than growing without bound.
const writeQueueCap = 64

// writeQueue is the per-ticker channel drained by one goroutine.
type writeQueue struct {
	ch   chan WriteRequest
	done chan struct{}
	wg   sync.WaitGroup
}

// Enqueue queues a sample for the ticker's single writer goroutine and returns
// at once. Unlike a fire-and-forget goroutine, writes for a ticker are ordered
// and a full queue is counted, not silently stacked.
func (dw *DataWriter) Enqueue(req WriteRequest) {
	dw.queueMu.Lock()
	if dw.queuesClosed {
		dw.queueMu.Unlock()
		dw.recordWriteError(req.Ticker)
		dw.logf("error", "writer: queue closed for %s, dropped sample at %.0f", req.Ticker, req.Timestamp)
		return
	}
	q := dw.writeQueueLocked(req.Ticker)
	// Non-blocking send while holding queueMu: Close sets queuesClosed under the
	// same lock before closing done, so no send can land after the worker's
	// final drain.
	select {
	case q.ch <- req:
		dw.queueMu.Unlock()
	default:
		dw.queueMu.Unlock()
		dw.recordWriteError(req.Ticker)
		dw.logf("error", "writer: queue full for %s, dropped sample at %.0f", req.Ticker, req.Timestamp)
	}
}

// writeQueueLocked returns the ticker's queue, starting its worker on first
// use. The caller holds queueMu. The queue lives on the writer, so it is
// released with it and never shared across instances.
func (dw *DataWriter) writeQueueLocked(ticker string) *writeQueue {
	if dw.queues == nil {
		dw.queues = make(map[string]*writeQueue)
	}
	if q, ok := dw.queues[ticker]; ok {
		return q
	}
	q := &writeQueue{ch: make(chan WriteRequest, writeQueueCap), done: make(chan struct{})}
	dw.queues[ticker] = q
	q.wg.Add(1)
	go func() {
		defer q.wg.Done()
		dw.runWriteQueue(ticker, q)
	}()
	return q
}

func (dw *DataWriter) runWriteQueue(ticker string, q *writeQueue) {
	for {
		select {
		case <-q.done:
			// Drain what is queued so a shutdown does not lose writes.
			for {
				select {
				case req := <-q.ch:
					dw.writeAndRecord(req)
				default:
					return
				}
			}
		case req := <-q.ch:
			dw.writeAndRecord(req)
		}
	}
}

// writeAndRecord hands one sample to WriteDataEntry and counts a failure.
//
// It deliberately does NOT advance lastCommitted. WriteDataEntry only queues the
// sample and, for a flush, starts the write in another goroutine, so returning
// nil means "accepted", not "on disk". The commit is recorded by the flush that
// actually wrote the row (recordCommitted, called from flushTicker), so a write
// that never reaches disk cannot look healthy (D1).
func (dw *DataWriter) writeAndRecord(req WriteRequest) {
	if err := dw.WriteDataEntry(req.Ticker, req.Timestamp, req.Data, req.IsActive); err != nil {
		dw.recordWriteError(req.Ticker)
		dw.logf("error", "Write failed for %s: %v", req.Ticker, err)
	}
}

// recordCommitted advances a ticker's newest committed vendor timestamp. It is
// called only after flushDate has committed that sample's date, so a failed
// flush leaves the previous value in place and the health chip can go stale.
func (dw *DataWriter) recordCommitted(ticker string, writes []*PendingWrite) {
	chartWrites := make([]*PendingWrite, 0, len(writes))
	for _, write := range writes {
		if write != nil && len(write.Scalars) > 0 {
			chartWrites = append(chartWrites, write)
		}
	}
	if len(chartWrites) == 0 {
		// Profile-only samples write ladders, not chart rows; advancing
		// lastCommitted or clearing errors here would hide a missing chart row.
		return
	}
	newest := chartWrites[0].Timestamp
	for _, w := range chartWrites[1:] {
		if w.Timestamp > newest {
			newest = w.Timestamp
		}
	}
	dw.healthMu.Lock()
	if dw.lastCommitted == nil {
		dw.lastCommitted = make(map[string]float64)
	}
	if newest > dw.lastCommitted[ticker] {
		dw.lastCommitted[ticker] = newest
	}
	// A later successful commit clears the ticker's error count so the health
	// chip recovers instead of staying red forever on historical failures.
	delete(dw.writeErrors, ticker)
	dw.healthMu.Unlock()
}

func (dw *DataWriter) recordWriteError(ticker string) {
	dw.healthMu.Lock()
	if dw.writeErrors == nil {
		dw.writeErrors = make(map[string]int64)
	}
	dw.writeErrors[ticker]++
	dw.healthMu.Unlock()
}

// WriterHealth is the per-ticker write health the UI shows.
type WriterHealth struct {
	LastCommitted map[string]float64 `json:"last_committed"`
	WriteErrors   map[string]int64   `json:"write_errors"`
}

// WriterHealth returns a copy of the last-committed timestamp and error count
// per ticker.
func (dw *DataWriter) WriterHealthSnapshot() WriterHealth {
	dw.healthMu.Lock()
	defer dw.healthMu.Unlock()
	h := WriterHealth{
		LastCommitted: make(map[string]float64, len(dw.lastCommitted)),
		WriteErrors:   make(map[string]int64, len(dw.writeErrors)),
	}
	for k, v := range dw.lastCommitted {
		h.LastCommitted[k] = v
	}
	for k, v := range dw.writeErrors {
		h.WriteErrors[k] = v
	}
	return h
}

// SetSettings replaces the settings used when deciding which ladders to keep.
func (dw *DataWriter) SetSettings(settings *config.Settings) {
	dw.mu.Lock()
	dw.settings = settings
	// Publish while the lock is held so two concurrent setters cannot reorder
	// their atomic stores and leave the previous directory visible to flushes.
	dw.publishDataDir(settings)
	dw.mu.Unlock()
}

// publishDataDir mirrors the one settings field the flush path reads without
// dw.mu. getDBPath runs from flush code that must not take dw.mu (Close and
// the flush worker already do), so the value is published atomically instead.
func (dw *DataWriter) publishDataDir(settings *config.Settings) {
	dir := ""
	if settings != nil {
		dir = settings.DataDirectory
	}
	dw.dataDir.Store(dir)
}

func (dw *DataWriter) currentSettings() *config.Settings {
	dw.mu.RLock()
	defer dw.mu.RUnlock()
	return dw.settings
}

// SetDebugGate skips formatting log lines when the category is disabled.
func (dw *DataWriter) SetDebugGate(fn func(string) bool) {
	dw.debugOn = fn
}

func (dw *DataWriter) logf(category, format string, args ...interface{}) {
	if dw.debugOn != nil && !dw.debugOn(category) {
		return
	}
	if dw.debugPrint == nil {
		return
	}
	dw.debugPrint(fmt.Sprintf(format, args...), category)
}

// PendingWrite represents a pending database write
type PendingWrite struct {
	Ticker    string
	Timestamp float64
	Scalars   map[string]interface{}
	Profiles  map[string]interface{}
	Date      time.Time
	// EndpointTS is each endpoint's own vendor timestamp for this sample. A
	// ladder is stored at its endpoint's timestamp, not the merged row
	// timestamp, so a stale ladder is not stamped fresh by a faster sibling.
	// Empty when the caller did not supply per-endpoint times.
	EndpointTS map[string]float64
}

// NewDataWriter creates a new data writer
func NewDataWriter(settings *config.Settings, debugPrint func(string, string)) *DataWriter {
	pool := NewConnectionPool(
		config.DBConnectionPoolMaxSize,
		time.Duration(config.DBConnectionIdleTimeoutSec)*time.Second,
		time.Duration(config.SQLiteConnectionCleanupIntervalSeconds)*time.Second,
	)

	dw := &DataWriter{
		pool:             pool,
		pendingWrites:    make(map[string][]*PendingWrite),
		firstPendingTime: make(map[string]time.Time),
		lastFlushTime:    make(map[string]time.Time),
		settings:         settings,
		debugPrint:       debugPrint,
		profileHeads:     make(map[string]profileHead),
		stopChan:         make(chan struct{}),
	}
	dw.publishDataDir(settings)
	if lock, err := AcquireWriterShared(settings.DataDirectory); err == nil {
		dw.writerLock = lock
	} else if debugPrint != nil {
		debugPrint(fmt.Sprintf("DataWriter: writer lock unavailable: %v", err), "writer")
	}

	// Start background flusher
	dw.startBackgroundFlusher()

	return dw
}

// startBackgroundFlusher starts a goroutine that periodically flushes pending writes
// and checkpoints WAL files once a minute (instead of after every flush, which
// caused lock contention with readers)
func (dw *DataWriter) startBackgroundFlusher() {
	dw.wg.Add(1)
	go func() {
		defer dw.wg.Done()

		// Check every second for pending writes that need flushing
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		const checkpointEverySec = 60
		secondsSinceCheckpoint := 0
		// A checkpoint can wait seconds for an in-flight chunk commit (its
		// timeout is sized for that), so it runs off this goroutine: a 1 s
		// pending-write flush must not wait behind it. One cycle at a time is
		// enough; a cycle still running when the next is due skips.
		var checkpointing atomic.Bool

		for {
			select {
			case <-dw.stopChan:
				dw.debugPrint("Background flusher stopping", "writer")
				return
			case <-ticker.C:
				dw.checkAndFlushPending()

				secondsSinceCheckpoint++
				if secondsSinceCheckpoint >= checkpointEverySec {
					secondsSinceCheckpoint = 0
					if checkpointing.CompareAndSwap(false, true) {
						dw.wg.Add(1)
						go func() {
							defer dw.wg.Done()
							defer checkpointing.Store(false)
							dw.pool.CheckpointAll()
						}()
					}
				}
			}
		}
	}()
	dw.debugPrint("Background flusher started", "writer")
}

// checkAndFlushPending checks all tickers for pending writes that should be flushed
func (dw *DataWriter) checkAndFlushPending() {
	dw.mu.RLock()
	// Get list of tickers with pending writes
	tickersToCheck := make([]string, 0)
	for ticker, pending := range dw.pendingWrites {
		if len(pending) > 0 {
			tickersToCheck = append(tickersToCheck, ticker)
		}
	}
	dw.mu.RUnlock()

	// Check each ticker
	for _, ticker := range tickersToCheck {
		// Use shouldFlush with isActive=false (background flusher treats all as collection)
		if dw.shouldFlush(ticker, false) {
			dw.logf("writer", "Background flusher: triggering flush for %s", ticker)
			if err := dw.FlushTicker(ticker); err != nil {
				// A failed flush is the defect D1 was about: it used to be a log
				// line only, so the health chip stayed green while nothing was
				// being written.
				dw.recordWriteError(ticker)
				dw.logf("error", "Background flusher: flush failed for %s: %v", ticker, err)
			}
		}
	}
}

// WriteDataEntry writes a single data entry (queues for batch write)
func (dw *DataWriter) WriteDataEntry(ticker string, timestamp float64, data map[string]interface{}, isActive bool) error {
	dw.logf("writer", "WriteDataEntry: Called for %s (timestamp: %.0f, fields: %d, active: %v)",
		ticker, timestamp, len(data), isActive)
	if dw.failNextWrite.CompareAndSwap(true, false) {
		return fmt.Errorf("injected write failure for %s", ticker)
	}

	dw.mu.Lock()
	if dw.closed {
		dw.mu.Unlock()
		return fmt.Errorf("writer is closed")
	}
	// Note: We unlock before calling shouldFlush() to avoid deadlock
	// shouldFlush() needs its own read lock, and we can't hold a write lock while acquiring a read lock

	// Pull the per-endpoint vendor times out before the split: they are not a
	// scalar or a ladder, they tell flushProfiles which timestamp each ladder
	// belongs at.
	var endpointTS map[string]float64
	if m, ok := data["_endpoint_ts"].(map[string]float64); ok {
		endpointTS = m
		delete(data, "_endpoint_ts")
	}
	scalars, profiles, placeholders := splitCollectedFieldsCounted(data)
	scalarCount := len(scalars)
	profileCount := len(profiles)
	if placeholders > 0 {
		dw.addPlaceholderZeros(ticker, placeholders)
		dw.logf("writer", "WriteDataEntry: dropped %d placeholder level zero(s) for %s", placeholders, ticker)
	}
	if scalarCount == 0 && profileCount == 0 {
		// Every field was a placeholder/null or an ignored metadata key. Do not
		// queue a row: stamping src would otherwise create a timestamp+src hole
		// row that draws as a phantom bar.
		dw.mu.Unlock()
		dw.logf("writer", "WriteDataEntry: dropping empty sample for %s", ticker)
		return nil
	}
	if scalarCount > 0 {
		// MGT-018: mark the row's provenance. A live poll is source 0. The
		// backfill writer sets 1 (intraday) or 2 (eod) on the rows it inserts.
		scalars["src"] = RowSourceLive
	}

	dw.logf("writer", "WriteDataEntry: Extracted %d scalars, %d profiles for %s",
		scalarCount, profileCount, ticker)

	// Determine date from API timestamp
	// Convert to Eastern Time first, then use market date logic to handle weekends and rollover
	timestampTime := time.Unix(int64(timestamp), 0).UTC()
	timestampET := timestampTime.In(utils.GetMarketTimezone())

	// Use the API timestamp's date with market date logic (handles weekends and 8:30 AM rollover)
	// This ensures data is written to the directory corresponding to when the data was actually collected
	entryDate := utils.GetMarketDateForDate(timestampET)

	// Extract just the date part (set to midnight) to avoid time component issues
	dateOnly := time.Date(entryDate.Year(), entryDate.Month(), entryDate.Day(), 0, 0, 0, 0, utils.GetMarketTimezone())
	entryDate = dateOnly

	// Debug logging for date calculation
	dw.logf("writer", "WriteDataEntry: Timestamp %d (UTC: %s, ET: %s) -> GetMarketDateForDate() returned: %s -> Final entryDate: %s",
		int64(timestamp),
		timestampTime.Format("2006-01-02 15:04:05 MST"),
		timestampET.Format("2006-01-02 15:04:05 MST"),
		entryDate.Format("2006-01-02 15:04:05 MST"),
		entryDate.Format("2006-01-02 15:04:05 MST"))

	// Add to pending writes
	if dw.pendingWrites[ticker] == nil {
		dw.pendingWrites[ticker] = make([]*PendingWrite, 0)
		dw.logf("writer", "WriteDataEntry: First write for %s, initializing pending writes", ticker)
	}

	queued := &PendingWrite{
		Ticker:     ticker,
		Timestamp:  timestamp,
		Scalars:    scalars,
		Profiles:   profiles,
		Date:       entryDate,
		EndpointTS: endpointTS,
	}
	dw.pendingWrites[ticker] = append(dw.pendingWrites[ticker], queued)

	pendingCount := len(dw.pendingWrites[ticker])

	// CRITICAL: Check if this is the first write ever for this ticker
	// If it's the first write, we need to force flush to create the database file
	_, hasFlushHistory := dw.lastFlushTime[ticker]

	// Track when first pending write was added (for flush interval calculation)
	// Only set if this is the first pending write in the current batch
	if pendingCount == 1 {
		dw.firstPendingTime[ticker] = time.Now()
	}

	dw.logf("writer", "WriteDataEntry: Added write to pending queue for %s (total pending: %d, first ever: %v)",
		ticker, pendingCount, !hasFlushHistory)

	// CRITICAL: Unlock before calling shouldFlush() to avoid deadlock
	// shouldFlush() needs to acquire a read lock, and we're currently holding a write lock
	dw.mu.Unlock()

	// Check if we should flush
	// For first write ever, force flush immediately to create database file
	// For subsequent writes, use normal shouldFlush() logic
	var shouldFlush bool
	if !hasFlushHistory {
		// First write ever - force flush to create database file
		shouldFlush = true
		dw.logf("writer", "WriteDataEntry: First write ever for %s - forcing flush to create database file", ticker)
	} else {
		// Not first write - use normal flush logic
		shouldFlush = dw.shouldFlush(ticker, isActive)
		dw.logf("writer", "WriteDataEntry: shouldFlush check for %s: %v (pending: %d, active: %v)",
			ticker, shouldFlush, pendingCount, isActive)
	}

	if shouldFlush {
		dw.logf("writer", "WriteDataEntry: Triggering flush for %s (pending: %d, active: %v, first ever: %v)",
			ticker, pendingCount, isActive, !hasFlushHistory)
		dw.asyncMu.Lock()
		if dw.asyncClosed {
			// Shutdown is draining: leave the sample in pendingWrites for
			// Close's final synchronous flush instead of racing the pool close.
			dw.asyncMu.Unlock()
			return nil
		}
		dw.asyncWG.Add(1)
		dw.asyncMu.Unlock()
		go func() {
			defer dw.asyncWG.Done()
			if err := dw.FlushTicker(ticker); err != nil {
				// Count it: this is the live path an active ticker always takes,
				// and a real failure here must reach the health chip, not just
				// the log (D1).
				dw.recordWriteError(ticker)
				dw.logf("error", "WriteDataEntry: ❌ Flush failed for %s: %v", ticker, err)
			} else {
				dw.logf("writer", "WriteDataEntry: ✅ Flush completed for %s", ticker)
			}
		}()
	} else if err := dw.commitChartScalars(queued); err != nil {
		// The sample stays pending and the collection flush will retry it.
		dw.logf("error", "WriteDataEntry: chart row for %s was not visible yet: %v", ticker, err)
		return err
	} else {
		dw.logf("writer", "WriteDataEntry: chart row for %s is visible; ladders stay batched (pending: %d)",
			ticker, pendingCount)
	}

	return nil
}

// shouldFlush determines if we should flush based on thresholds
func (dw *DataWriter) shouldFlush(ticker string, isActive bool) bool {
	dw.mu.RLock()
	defer dw.mu.RUnlock()

	pending := dw.pendingWrites[ticker]
	pendingCount := len(pending)

	if pendingCount == 0 {
		dw.logf("writer", "shouldFlush: %s - false (no pending writes)", ticker)
		return false
	}

	// Active tickers flush immediately (every write)
	if isActive {
		dw.logf("writer", "shouldFlush: %s - true (active ticker, pending: %d)", ticker, pendingCount)
		return true
	}

	// Collection tickers flush after threshold
	var countThreshold int
	var intervalThreshold time.Duration

	countThreshold = config.FileWriteCountThresholdCollection
	intervalThreshold = time.Duration(config.FileWriteIntervalCollectionSec) * time.Second

	if pendingCount >= countThreshold {
		dw.logf("writer", "shouldFlush: %s - true (pending count %d >= threshold %d)",
			ticker, pendingCount, countThreshold)
		return true
	}

	// Check interval since first pending write was added
	firstPending, exists := dw.firstPendingTime[ticker]
	if !exists {
		// No pending time tracked - shouldn't happen if we have pending writes
		// Flush anyway to be safe
		dw.logf("writer", "shouldFlush: %s - true (no firstPendingTime but has pending: %d) - flushing to be safe",
			ticker, pendingCount)
		return true
	}

	timeSinceFirstPending := time.Since(firstPending)
	if timeSinceFirstPending >= intervalThreshold {
		dw.logf("writer", "shouldFlush: %s - true (time since first pending %.1fs >= threshold %.1fs, pending: %d)",
			ticker, timeSinceFirstPending.Seconds(), intervalThreshold.Seconds(), pendingCount)
		return true
	}

	dw.logf("writer", "shouldFlush: %s - false (pending: %d, time since first pending: %.1fs, threshold: %.1fs)",
		ticker, pendingCount, timeSinceFirstPending.Seconds(), intervalThreshold.Seconds())
	return false
}

// FlushAllTickers flushes all pending writes for all tickers. Each ticker gets
// one final ladder, so a date change or a shutdown never drops the last sample.
func (dw *DataWriter) FlushAllTickers() error {
	dw.mu.RLock()
	tickers := make([]string, 0, len(dw.pendingWrites))
	for ticker := range dw.pendingWrites {
		tickers = append(tickers, ticker)
	}
	dw.mu.RUnlock()

	dw.logf("writer", "FlushAllTickers: Flushing %d tickers", len(tickers))

	var lastErr error
	for _, ticker := range tickers {
		if err := dw.flushTicker(ticker, true); err != nil {
			dw.logf("error", "FlushAllTickers: Failed to flush %s: %v", ticker, err)
			lastErr = err
		}
	}

	if lastErr != nil {
		return fmt.Errorf("one or more tickers failed to flush: %w", lastErr)
	}

	dw.logf("writer", "FlushAllTickers: Successfully flushed all %d tickers", len(tickers))
	return nil
}

// tickerFlushLock serializes flushes for one ticker. A second flush waits,
// then writes whatever arrived while the first was encoding. Two flushes
// that both delta from the same head can leave a strike stuck on the
// intermediate value when it changes and returns.
func (dw *DataWriter) tickerFlushLock(ticker string) *sync.Mutex {
	if v, ok := dw.tickerFlush.Load(ticker); ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := dw.tickerFlush.LoadOrStore(ticker, mu)
	return actual.(*sync.Mutex)
}

// FlushTicker flushes all pending writes for a ticker
func (dw *DataWriter) FlushTicker(ticker string) error {
	return dw.flushTicker(ticker, false)
}

// flushTicker writes the pending batch. force stores one ladder per endpoint
// even when the ladder cadence is not due yet.
func (dw *DataWriter) flushTicker(ticker string, force bool) (err error) {
	lock := dw.tickerFlushLock(ticker)
	lock.Lock()
	defer lock.Unlock()

	dw.logf("writer", "FlushTicker: Starting flush for %s", ticker)

	dw.mu.Lock()
	pending := dw.pendingWrites[ticker]
	pendingCount := len(pending)
	if pendingCount == 0 {
		dw.mu.Unlock()
		dw.logf("writer", "FlushTicker: No pending writes for %s, skipping flush", ticker)
		return nil
	}

	dw.logf("writer", "FlushTicker: Flushing %d pending writes for %s", pendingCount, ticker)

	// Clear pending writes and reset timing
	dw.pendingWrites[ticker] = make([]*PendingWrite, 0)
	delete(dw.firstPendingTime, ticker)   // Clear first pending time after flush
	dw.lastFlushTime[ticker] = time.Now() // Record flush time
	dw.mu.Unlock()

	// A panic used to drop this slice. Put it back so the next flush can retry.
	defer func() {
		if r := recover(); r != nil {
			dw.logf("error", "FlushTicker panic for %s: %v", ticker, r)
			dw.requeuePending(ticker, pending)
			err = fmt.Errorf("flush panic: %v", r)
		}
	}()

	// Group by date
	// CRITICAL: Preserve timezone when grouping - write.Date is in ET, keep it in ET
	byDate := make(map[time.Time][]*PendingWrite)
	for _, write := range pending {
		// Extract date components and recreate in the same timezone (ET) to preserve the date
		// This prevents timezone conversion issues that can shift the date
		date := time.Date(write.Date.Year(), write.Date.Month(), write.Date.Day(), 0, 0, 0, 0, write.Date.Location())
		byDate[date] = append(byDate[date], write)
	}

	// Flush each date. A failure must put back every date in this batch that
	// was not committed, not only the one that returned the error.
	committed := make(map[time.Time]bool, len(byDate))
	var flushErr error
	for date, writes := range byDate {
		if err := dw.flushDate(ticker, date, writes, force); err != nil {
			dw.logf("error", "Failed to flush %s for date %s: %v", ticker, date.Format("2006-01-02"), err)
			flushErr = err
			break
		}
		committed[date] = true
		// Only now is this batch's data on disk, so only now may the ticker be
		// reported as committed up to these timestamps (D1).
		dw.recordCommitted(ticker, writes)
	}
	if flushErr != nil {
		dw.mu.Lock()
		for date, writes := range byDate {
			if committed[date] {
				continue
			}
			dw.pendingWrites[ticker] = append(dw.pendingWrites[ticker], writes...)
		}
		dw.mu.Unlock()
		return flushErr
	}

	return nil
}

func (dw *DataWriter) requeuePending(ticker string, writes []*PendingWrite) {
	if len(writes) == 0 {
		return
	}
	dw.mu.Lock()
	dw.pendingWrites[ticker] = append(writes, dw.pendingWrites[ticker]...)
	if _, ok := dw.firstPendingTime[ticker]; !ok {
		dw.firstPendingTime[ticker] = time.Now()
	}
	dw.mu.Unlock()
}

// flushDate flushes writes for a specific date
func (dw *DataWriter) flushDate(ticker string, date time.Time, writes []*PendingWrite, force bool) error {
	// Deduplicate timestamps (100ms tolerance - matches Python TIMESTAMP_DEDUP_TOLERANCE_DATA_LOADING)
	// This prevents duplicate data points in the database
	const tolerance = 0.1 // 100ms in seconds
	deduplicatedWrites := dw.deduplicateWrites(writes, tolerance)
	if len(deduplicatedWrites) < len(writes) {
		dw.logf("writer", "Deduplicated %d writes to %d for %s (tolerance: %.3fs)",
			len(writes), len(deduplicatedWrites), ticker, tolerance)
	}
	writes = deduplicatedWrites

	if err := dw.writeChartRows(ticker, date, writes); err != nil {
		return err
	}
	if err := dw.flushProfiles(ticker, dw.getDBPath(ticker, date), writes, force); err != nil {
		return err
	}

	dw.logf("writer", "flushDate: ✅ Successfully flushed %d writes for %s", len(writes), ticker)
	return nil
}

// commitChartScalars writes one sample's chart columns now.
// The pending entry is left queued so its ladders still flush with the batch.
// The main window reads these columns, so a 1s poll stays visible during the
// collection batch instead of jumping forward when that batch commits.
func (dw *DataWriter) commitChartScalars(write *PendingWrite) error {
	if write == nil || len(write.Scalars) == 0 {
		return nil
	}
	lock := dw.tickerFlushLock(write.Ticker)
	lock.Lock()
	defer lock.Unlock()
	return dw.writeChartRows(write.Ticker, write.Date, []*PendingWrite{write})
}

func (dw *DataWriter) writeChartRows(ticker string, date time.Time, writes []*PendingWrite) error {
	if len(writes) == 0 {
		return nil
	}
	// A profile-only sample has no scalar columns; inserting its timestamp
	// alone makes a hole row. Ladders are still flushed by flushProfiles.
	chartWrites := make([]*PendingWrite, 0, len(writes))
	for _, write := range writes {
		if write != nil && len(write.Scalars) > 0 {
			chartWrites = append(chartWrites, write)
		}
	}
	if len(chartWrites) == 0 {
		return nil
	}
	writes = chartWrites
	dbPath := dw.getDBPath(ticker, date)
	dw.logf("writer", "writeChartRows: %d rows for %s to %s", len(writes), ticker, dbPath)

	db, err := dw.pool.GetConnection(dbPath, false)
	if err != nil {
		dw.pool.Discard(dbPath)
		return fmt.Errorf("failed to get connection: %w", err)
	}
	defer dw.pool.Release(dbPath, db)

	// Ensure schema exists
	scalarFields := make([]string, 0)
	scalarFieldsSet := make(map[string]bool)

	// Collect scalar fields from writes
	for _, write := range writes {
		for field := range write.Scalars {
			if !scalarFieldsSet[field] {
				scalarFields = append(scalarFields, field)
				scalarFieldsSet[field] = true
			}
		}
	}

	// Pre-create expected chart columns even if not in current batch
	// This prevents "no such column" errors when reading data before all fields are written
	expectedChartColumns := []string{
		"src", // MGT-018: row provenance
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
		"sum_gex_vol",
		"sum_gex_oi",
		"major_call_gamma",
		"major_put_gamma",
	}

	// Add expected columns that aren't already in scalarFields
	for _, expectedCol := range expectedChartColumns {
		if !scalarFieldsSet[expectedCol] {
			scalarFields = append(scalarFields, expectedCol)
			scalarFieldsSet[expectedCol] = true
		}
	}

	if err := dw.ensureSchema(db, dbPath, scalarFields); err != nil {
		return fmt.Errorf("failed to ensure schema: %w", err)
	}

	// Begin transaction
	tx, err := db.Begin()
	if err != nil {
		dw.pool.Discard(dbPath)
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Group samples by their exact column set. A poll normally produces one
	// shape, so this prepares one statement instead of one per sample.
	type rowGroup struct {
		sql  string
		keys []string
		rows [][]interface{}
	}
	groups := make(map[string]*rowGroup, 4)
	order := make([]string, 0, 4)
	for _, write := range writes {
		keys := sortedKeys(write.Scalars)
		sig := strings.Join(keys, "\x00")
		group := groups[sig]
		if group == nil {
			insertSQL, cleanKeys := upsertSQL(keys)
			group = &rowGroup{sql: insertSQL, keys: cleanKeys}
			groups[sig] = group
			order = append(order, sig)
		}
		args := make([]interface{}, 0, len(group.keys)+1)
		args = append(args, write.Timestamp)
		for _, field := range group.keys {
			args = append(args, write.Scalars[field])
		}
		group.rows = append(group.rows, args)
	}

	stmts := make([]*sql.Stmt, 0, len(order))
	for _, sig := range order {
		group := groups[sig]
		stmt, err := tx.Prepare(group.sql)
		if err != nil {
			closeStatements(stmts)
			return fmt.Errorf("failed to prepare statement: %w", err)
		}
		stmts = append(stmts, stmt)
		for _, args := range group.rows {
			if _, err := stmt.Exec(args...); err != nil {
				closeStatements(stmts)
				tx.Rollback()
				dw.pool.Discard(dbPath)
				return fmt.Errorf("failed to insert: %w", err)
			}
		}
	}
	closeStatements(stmts)

	// Commit transaction. WAL checkpointing stays on the background flusher.
	// A per-flush TRUNCATE checkpoint contended with readers.
	if err := tx.Commit(); err != nil {
		// A failed COMMIT can leave the transaction open on the pooled
		// connection; discard it so the next borrower starts clean.
		dw.pool.Discard(dbPath)
		return fmt.Errorf("failed to commit: %w", err)
	}
	return nil
}

func closeStatements(stmts []*sql.Stmt) {
	for _, stmt := range stmts {
		stmt.Close()
	}
}

// flushProfiles writes each endpoint's JSON into the sibling profile database.
// A row is replaced only when this sample includes that endpoint.
func (dw *DataWriter) flushProfiles(ticker, chartPath string, writes []*PendingWrite, force bool) error {
	if dw.failNextProfileFlush.CompareAndSwap(true, false) {
		return fmt.Errorf("profile flush failed")
	}
	pending := make([]*PendingWrite, 0, len(writes))
	for _, write := range writes {
		if len(write.Profiles) > 0 {
			pending = append(pending, write)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	settings := dw.currentSettings()
	kept := false
	for _, write := range pending {
		for _, endpoint := range sortedKeys(write.Profiles) {
			if config.KeepProfileEndpoint(settings, endpoint) {
				kept = true
				break
			}
		}
		if kept {
			break
		}
	}
	if !kept {
		return nil
	}

	path := ProfileDBPath(chartPath)

	// Ladders are sampled on their own cadence. Chart scalars keep the poll
	// cadence, so a crosshair row still has levels; only the ladder body is
	// written less often.
	sort.Slice(pending, func(i, j int) bool { return pending[i].Timestamp < pending[j].Timestamp })
	samples, order := profileSamples(settings, pending)
	sampleSeconds := ProfileSampleSeconds(settings)

	if !force {
		due := false
		for _, endpoint := range order {
			list := samples[endpoint]
			key := profileHeadKey(path, endpoint)
			head, ok := dw.cachedProfileHead(key)
			newest := list[len(list)-1].ts
			// A sample at the head timestamp is an in-place ladder update and
			// must pass this gate: the inner cadence check would skip its zero
			// difference and drop the update.
			sameTS := ok && head.at > 0 && newest == head.at
			if !ok || head.at <= 0 || sameTS || newest-head.at >= sampleSeconds-profileSampleSlack {
				due = true
				break
			}
		}
		if !due {
			return nil
		}
	}

	db, err := dw.pool.GetConnection(path, false)
	if err != nil {
		dw.pool.Discard(path)
		dw.forgetProfileHeads(path)
		return fmt.Errorf("failed to open profile database: %w", err)
	}
	defer dw.pool.Release(path, db)
	if err := ensureProfileTable(db); err != nil {
		dw.pool.Discard(path)
		dw.forgetProfileHeads(path)
		return fmt.Errorf("failed to ensure profile table: %w", err)
	}
	markProfileStoreReady(path)

	tx, err := db.Begin()
	if err != nil {
		dw.pool.Discard(path)
		dw.forgetProfileHeads(path)
		return fmt.Errorf("failed to begin profile transaction: %w", err)
	}
	defer tx.Rollback()

	// The delta head and the last ladder time are kept per file and endpoint.
	// A read happens only on the first flush after a start, a date change, or
	// a failure, instead of on every flush.
	dw.profileMu.Lock()
	defer dw.profileMu.Unlock()
	if dw.profileHeads == nil {
		dw.profileHeads = make(map[string]profileHead)
	}
	heads := make(map[string]profileHead, len(order))
	for _, endpoint := range order {
		key := profileHeadKey(path, endpoint)
		head, ok := dw.profileHeads[key]
		if !ok {
			body, ts, chain, err := profileAtLive(tx, endpoint, nil)
			if err != nil {
				dw.logf("writer", "flushProfiles: %s %s will be stored in full (%v)", ticker, endpoint, err)
				body, chain, ts = nil, 0, 0
			}
			head = profileHead{body: body, chain: chain, at: ts}
		}
		heads[endpoint] = head
	}

	stmt, err := tx.Prepare(`
		INSERT INTO endpoint_profile (timestamp, endpoint, payload) VALUES (?, ?, ?)
		ON CONFLICT(timestamp, endpoint) DO UPDATE SET payload = excluded.payload
	`)
	if err != nil {
		return fmt.Errorf("failed to prepare profile insert: %w", err)
	}
	defer stmt.Close()

	// endpoint_seen records, per endpoint, the newest vendor timestamp and fetch
	// time seen. It is upserted for every endpoint in the batch *before* the
	// cadence and unchanged-skip checks below, so "unchanged since 10:02" and
	// "collection stopped at 10:02" are distinguishable. endpoint_profile only
	// shows the second case.
	// Older profile files predate endpoint_seen; create it here so the upsert
	// below always has a table to write.
	if _, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS endpoint_seen (
			endpoint TEXT PRIMARY KEY,
			vendor_ts REAL NOT NULL,
			fetched_at REAL NOT NULL
		) WITHOUT ROWID
	`); err != nil {
		return fmt.Errorf("failed to ensure endpoint_seen table: %w", err)
	}
	seenStmt, err := tx.Prepare(`
		INSERT INTO endpoint_seen (endpoint, vendor_ts, fetched_at) VALUES (?, ?, ?)
		ON CONFLICT(endpoint) DO UPDATE SET
			vendor_ts = MAX(endpoint_seen.vendor_ts, excluded.vendor_ts),
			fetched_at = MAX(endpoint_seen.fetched_at, excluded.fetched_at)
	`)
	if err != nil {
		return fmt.Errorf("failed to prepare endpoint_seen insert: %w", err)
	}
	fetchedAt := float64(time.Now().Unix())

	for _, endpoint := range order {
		head := heads[endpoint]
		list := samples[endpoint]
		if len(list) > 0 {
			newest := list[0].ts
			for _, sample := range list[1:] {
				if sample.ts > newest {
					newest = sample.ts
				}
			}
			if newest <= 0 {
				newest = fetchedAt
			}
			if _, err := seenStmt.Exec(endpoint, newest, fetchedAt); err != nil {
				seenStmt.Close()
				return fmt.Errorf("failed to record endpoint_seen %s: %w", endpoint, err)
			}
		}
		for i, sample := range list {
			next, err := json.Marshal(sample.value)
			if err != nil {
				seenStmt.Close()
				return err
			}
			next = normalizeProfile(next)

			if head.at > 0 && sample.ts < head.at {
				// Never append a row older than the current chain head: a delta
				// there would reference a newer keyframe and make that older
				// instant unreadable.
				continue
			}
			sameTS := head.at > 0 && sample.ts == head.at
			if sameTS {
				// Updating the head timestamp in place must emit a full ladder,
				// not a delta overwriting the existing keyframe row.
				head.body = nil
				head.chain = profileKeyframeEvery
			}

			// The last sample of a forced flush is always stored so a day never
			// ends on a skipped cadence tick. An in-place update of the head is
			// also stored immediately: the cadence check below sees a zero
			// difference and would otherwise drop the updated ladder while
			// leaving the cached head already mutated.
			if !force || i != len(list)-1 {
				if !sameTS && head.at > 0 && sample.ts-head.at < sampleSeconds-profileSampleSlack {
					continue
				}
			}

			// A payload written before this format forces a full ladder, so a
			// delta can never mix two ladder shapes.
			chain := head.chain
			if !profileIsCurrent(head.body) {
				chain = profileKeyframeEvery
			}
			stored, nextChain, skip, err := encodeProfile(head.body, chain, next)
			if err != nil {
				return err
			}
			head.body = next
			head.chain = nextChain
			head.at = sample.ts
			if skip {
				continue
			}
			payload, err := gzipJSON(json.RawMessage(stored))
			if err != nil {
				return err
			}
			if _, err := stmt.Exec(sample.ts, endpoint, payload); err != nil {
				tx.Rollback()
				dw.pool.Discard(path)
				dw.forgetProfileHeadsLocked(path)
				return fmt.Errorf("failed to insert profile %s for %s: %w", endpoint, ticker, err)
			}
		}
		heads[endpoint] = head
	}
	if err := tx.Commit(); err != nil {
		dw.pool.Discard(path)
		dw.forgetProfileHeadsLocked(path)
		return fmt.Errorf("failed to commit profiles: %w", err)
	}
	for _, endpoint := range order {
		dw.profileHeads[profileHeadKey(path, endpoint)] = heads[endpoint]
	}
	dw.pruneProfileHeadsLocked(path)
	dw.logf("writer", "flushProfiles: wrote profiles for %s to %s", ticker, path)
	return nil
}

// profileHeadsMaxEntries is the point where a long-lived session drops heads
// belonging to rolled-off date folders. All heads for the live date folder
// (every live ticker's endpoints) are kept, so raising the live ticker count
// does not thrash the head cache; an evicted old head is simply reread.
const profileHeadsMaxEntries = 128

// pruneProfileHeadsLocked evicts heads for old date directories once the cache
// exceeds its bound. Heads for the current date directory (all active tickers)
// stay. Callers hold profileMu.
func (dw *DataWriter) pruneProfileHeadsLocked(currentPath string) {
	if len(dw.profileHeads) <= profileHeadsMaxEntries {
		return
	}
	liveDir := filepath.Dir(currentPath)
	livePrefix := liveDir + string(os.PathSeparator)
	for key := range dw.profileHeads {
		path := key
		if idx := strings.IndexByte(key, 0); idx >= 0 {
			path = key[:idx]
		}
		if path == liveDir || strings.HasPrefix(path, livePrefix) {
			continue
		}
		delete(dw.profileHeads, key)
	}
}

// profileSampleSlack absorbs float rounding on a whole-second cadence.
const profileSampleSlack = 0.05

// profileHead is the newest stored ladder for one endpoint and how far its
// delta chain has run.
type profileHead struct {
	body  []byte
	chain int
	at    float64
}

func profileHeadKey(path, endpoint string) string {
	return path + "\x00" + endpoint
}

func (dw *DataWriter) cachedProfileHead(key string) (profileHead, bool) {
	dw.profileMu.Lock()
	defer dw.profileMu.Unlock()
	head, ok := dw.profileHeads[key]
	return head, ok
}

// forgetProfileHeads drops cached heads for one file after its handle is
// discarded, so the next flush reads what is actually on disk.
func (dw *DataWriter) forgetProfileHeads(path string) {
	dw.profileMu.Lock()
	defer dw.profileMu.Unlock()
	dw.forgetProfileHeadsLocked(path)
}

// forgetProfileHeadsLocked is forgetProfileHeads for a caller already holding
// profileMu (flushProfiles' error path). Calling the locking form there would
// self-deadlock the flush goroutine and block Close behind it.
func (dw *DataWriter) forgetProfileHeadsLocked(path string) {
	prefix := path + "\x00"
	for key := range dw.profileHeads {
		if strings.HasPrefix(key, prefix) {
			delete(dw.profileHeads, key)
		}
	}
}

// pinForWrite pins the exact pooled handle the caller holds. If the pool
// discarded and reopened the path between GetConnection and Pin, Pin would
// otherwise pin the replacement while the caller keeps using the closed handle.
func (dw *DataWriter) pinForWrite(path string, db *sql.DB) error {
	pinned := dw.pool.Pin(path)
	if pinned == nil {
		return fmt.Errorf("database connection for %s vanished before it could be pinned", path)
	}
	if pinned != db {
		dw.pool.Unpin(path)
		return fmt.Errorf("database connection for %s was replaced before it could be pinned", path)
	}
	return nil
}

// profileSamples groups the ladder payloads of one batch by endpoint, in
// timestamp order.
func profileSamples(settings *config.Settings, pending []*PendingWrite) (map[string][]profileSample, []string) {
	samples := make(map[string][]profileSample)
	order := make([]string, 0)
	for _, write := range pending {
		for _, endpoint := range sortedKeys(write.Profiles) {
			if !config.KeepProfileEndpoint(settings, endpoint) {
				continue
			}
			if _, ok := samples[endpoint]; !ok {
				order = append(order, endpoint)
			}
			// Each ladder is stamped at its endpoint's own vendor time when the
			// caller supplied it; a stale gamma_zero ladder must not inherit the
			// newer time of classic_zero. The merged row timestamp is the
			// fallback for a caller that did not record per-endpoint times.
			ts := write.Timestamp
			if t, ok := write.EndpointTS[endpoint]; ok && t > 0 {
				ts = t
			}
			samples[endpoint] = append(samples[endpoint], profileSample{write: write, value: write.Profiles[endpoint], ts: ts})
		}
	}
	for endpoint := range samples {
		list := samples[endpoint]
		sort.SliceStable(list, func(i, j int) bool { return list[i].ts < list[j].ts })
	}
	sort.Strings(order)
	return samples, order
}

type profileSample struct {
	write *PendingWrite
	value interface{}
	// ts is the timestamp this ladder is stored at: the endpoint's own vendor
	// time, not the merged row time.
	ts float64
}

// ProfileSampleSeconds reads the ladder cadence. 1 restores per-poll ladders.
// A recovered day is sampled on the same cadence so fills and live rows line up.
func ProfileSampleSeconds(settings *config.Settings) float64 {
	seconds := 5
	if settings != nil && settings.ProfileSampleSeconds > 0 {
		seconds = settings.ProfileSampleSeconds
	}
	if seconds < 1 {
		seconds = 1
	}
	if seconds > 60 {
		seconds = 60
	}
	return float64(seconds)
}

// splitCollectedFields separates numeric columns from profile payloads.
// Numeric zeros are kept. Nulls, empty strings, and false are not columns.
// Array and object values stay as raw JSON when the fetch captured them that way.
func splitCollectedFields(data map[string]interface{}) (map[string]interface{}, map[string]interface{}) {
	scalars, profiles, _ := splitCollectedFieldsCounted(data)
	return scalars, profiles
}

// splitCollectedFieldsCounted is splitCollectedFields, also returning how many
// level columns arrived as a placeholder zero and were dropped.
func splitCollectedFieldsCounted(data map[string]interface{}) (map[string]interface{}, map[string]interface{}, int) {
	scalars := make(map[string]interface{})
	profiles := make(map[string]interface{})
	placeholders := 0

	if prof, ok := data["profiles"].(map[string]interface{}); ok {
		for key, value := range prof {
			profiles[key] = value
		}
	} else if raw, ok := data["profiles"].(json.RawMessage); ok {
		var inner map[string]json.RawMessage
		if json.Unmarshal(raw, &inner) == nil {
			for key, value := range inner {
				profiles[key] = value
			}
		}
	}

	// Each scalar's owning endpoint timestamp (D2 display). Stored beside the
	// value as "<field>_ts" so the loader can report a field's age from the
	// endpoint that wrote it, not from the newest sample. Only fields actually
	// kept as a value get a time; emitting the metadata before the placeholder
	// drops below left hole rows that looked non-empty to an audit.
	scalarTS, _ := data["_scalar_ts"].(map[string]float64)

	for key, value := range data {
		if key == "profiles" || key == "timestamp" || key == "ticker" || key == "_response_headers" || key == "_response_time" || key == "_scalar_ts" || key == "_endpoint_ts" {
			continue
		}
		switch v := value.(type) {
		case []interface{}, map[string]interface{}, json.RawMessage:
			profiles[key] = v
		default:
			if v == nil || v == "" || v == false {
				continue
			}
			// A level column's literal 0 is the vendor's placeholder, not a
			// price: drop it so the column stays NULL and draws as a gap.
			if keep, placeholder := dropPlaceholderZero(key, v); !keep {
				if placeholder {
					placeholders++
				}
				continue
			}
			// Spot is a price, not a level: any value <= 0 is the pre-open
			// placeholder and is dropped, so the column stays NULL rather than
			// drawing a crossing at 0 (D6).
			if key == SpotField {
				if f, ok := numericValue(v); ok && spotMissing(f) {
					continue
				}
			}
			if ts, ok := scalarTS[key]; ok && ts > 0 {
				scalars[key+"_ts"] = ts
			}
			scalars[key] = v
		}
	}
	return scalars, profiles, placeholders
}

func sortedKeys(fields map[string]interface{}) []string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// upsertSQL inserts the columns this sample has and, on a repeated timestamp,
// updates only those columns.
func upsertSQL(fields []string) (string, []string) {
	columns := []string{"timestamp"}
	placeholders := []string{"?"}
	updates := make([]string, 0, len(fields)+1)
	seen := map[string]bool{"timestamp": true, "profiles_blob": true}
	clean := make([]string, 0, len(fields))

	for _, field := range fields {
		sanitized := sanitizeFieldName(field)
		if sanitized == "" || seen[sanitized] {
			continue
		}
		seen[sanitized] = true
		columns = append(columns, sanitized)
		placeholders = append(placeholders, "?")
		updates = append(updates, sanitized+" = excluded."+sanitized)
		clean = append(clean, field)
	}

	if len(updates) == 0 {
		return fmt.Sprintf(
			"INSERT INTO ticker_data (%s) VALUES (%s) ON CONFLICT(timestamp) DO NOTHING",
			strings.Join(columns, ", "),
			strings.Join(placeholders, ", "),
		), clean
	}
	return fmt.Sprintf(
		"INSERT INTO ticker_data (%s) VALUES (%s) ON CONFLICT(timestamp) DO UPDATE SET %s",
		strings.Join(columns, ", "),
		strings.Join(placeholders, ", "),
		strings.Join(updates, ", "),
	), clean
}

// mergeProfiles keeps keys from earlier and lets later replace the ones it has.
func mergeProfiles(earlier, later map[string]interface{}) map[string]interface{} {
	if len(earlier) == 0 {
		return later
	}
	out := make(map[string]interface{}, len(earlier)+len(later))
	for key, value := range earlier {
		out[key] = value
	}
	for key, value := range later {
		out[key] = value
	}
	return out
}

// mergeEndpointTS merges per-endpoint vendor timestamps with the same
// later-wins rule as mergeProfiles.
func mergeEndpointTS(earlier, later map[string]float64) map[string]float64 {
	if len(earlier) == 0 {
		return later
	}
	out := make(map[string]float64, len(earlier)+len(later))
	for key, value := range earlier {
		out[key] = value
	}
	for key, value := range later {
		out[key] = value
	}
	return out
}

// gzipPools reuse the encoder and its buffer across calls. gzipJSON runs once
// per ladder per flush; without pooling each call allocated a fresh 32 KB
// compressor window and a fresh buffer, which dominated the write benchmark's
// allocation profile (MGT-031).
var (
	gzipWriterPool = sync.Pool{New: func() interface{} { return gzip.NewWriter(io.Discard) }}
	gzipBufferPool = sync.Pool{New: func() interface{} { return new(bytes.Buffer) }}
)

func gzipJSON(value interface{}) ([]byte, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal profiles: %w", err)
	}
	return gzipRaw(payload)
}

// gzipRaw compresses bytes verbatim. Callers that already hold a normalized
// payload use this so a second marshal cannot rewrite its whitespace.
func gzipRaw(payload []byte) ([]byte, error) {
	buf := gzipBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(buf)
	if _, err := gz.Write(payload); err != nil {
		gzipWriterPool.Put(gz)
		gzipBufferPool.Put(buf)
		return nil, fmt.Errorf("failed to compress profiles: %w", err)
	}
	if err := gz.Close(); err != nil {
		gzipWriterPool.Put(gz)
		gzipBufferPool.Put(buf)
		return nil, fmt.Errorf("failed to close gzip writer: %w", err)
	}
	// Copy before returning the buffer: the caller keeps the bytes past this call.
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	gzipWriterPool.Put(gz)
	gzipBufferPool.Put(buf)
	return out, nil
}

// ensureSchema creates the table and any new columns, then remembers that set
// so later flushes of the same file do not repeat the catalog queries.
func (dw *DataWriter) ensureSchema(db *sql.DB, path string, fields []string) error {
	needed := make([]string, 0, len(fields))
	for _, field := range fields {
		sanitized := sanitizeFieldName(field)
		if sanitized != "" && sanitized != "timestamp" && sanitized != "profiles_blob" {
			needed = append(needed, sanitized)
		}
	}

	dw.schemaMu.Lock()
	known := dw.knownColumns[path]
	if known != nil {
		ready := true
		for _, name := range needed {
			if !known[name] {
				ready = false
				break
			}
		}
		if ready {
			dw.schemaMu.Unlock()
			return nil
		}
	}
	dw.schemaMu.Unlock()

	if err := NewSchemaManager(db).EnsureTable(fields); err != nil {
		return err
	}

	dw.schemaMu.Lock()
	if dw.knownColumns == nil {
		dw.knownColumns = make(map[string]map[string]bool)
	}
	set := dw.knownColumns[path]
	if set == nil {
		set = make(map[string]bool)
		dw.knownColumns[path] = set
	}
	set["timestamp"] = true
	set["profiles_blob"] = true
	for _, name := range needed {
		set[name] = true
	}
	dw.schemaMu.Unlock()
	return nil
}

// forgetSchema drops the cached column set for one file so the next
// ensureSchema checks the file itself. Used when a column was added or removed
// outside the writer's normal path.
func (dw *DataWriter) forgetSchema(path string) {
	dw.schemaMu.Lock()
	delete(dw.knownColumns, path)
	dw.schemaMu.Unlock()
}

func (dw *DataWriter) getDBPath(ticker string, date time.Time) string {
	dataDir, _ := dw.dataDir.Load().(string)
	return EnsureDBDir(dataDir, ticker, date, dw.debugPrint, "writer")
}

// deduplicateWrites removes duplicate timestamps within tolerance
// Uses 100ms tolerance (matches Python TIMESTAMP_DEDUP_TOLERANCE_DATA_LOADING)
// Keeps the last write for each timestamp group
func (dw *DataWriter) deduplicateWrites(writes []*PendingWrite, tolerance float64) []*PendingWrite {
	if len(writes) == 0 {
		return writes
	}

	// Sort by timestamp (ascending)
	sorted := make([]*PendingWrite, len(writes))
	copy(sorted, writes)

	// Simple bubble sort (small arrays, performance not critical)
	for i := 0; i < len(sorted)-1; i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[i].Timestamp > sorted[j].Timestamp {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}

	// Deduplicate: keep last write within tolerance window
	result := make([]*PendingWrite, 0)
	for i := 0; i < len(sorted); i++ {
		// Check if this timestamp is within tolerance of next write
		if i < len(sorted)-1 {
			timeDiff := sorted[i+1].Timestamp - sorted[i].Timestamp
			if timeDiff <= tolerance {
				// Within tolerance - keep the later sample, but do not drop
				// profile endpoints the later sample did not include. Their
				// per-endpoint vendor timestamps must be kept too, or the
				// earlier ladder falls back to the later row time and looks fresh.
				sorted[i+1].Profiles = mergeProfiles(sorted[i].Profiles, sorted[i+1].Profiles)
				sorted[i+1].EndpointTS = mergeEndpointTS(sorted[i].EndpointTS, sorted[i+1].EndpointTS)
				// Scalars present only in the earlier sample must not be lost
				// just because the later sample is the one kept.
				sorted[i+1].Scalars = mergeProfiles(sorted[i].Scalars, sorted[i+1].Scalars)
				continue
			}
		}
		// Keep this write (either last in group or unique)
		result = append(result, sorted[i])
	}

	return result
}

// Close stops the background flusher, flushes all pending writes, and closes
// all connections. Ensures data is on disk and WAL files are cleaned up.
func (dw *DataWriter) Close() error {
	dw.closeOnce.Do(func() { dw.closeErr = dw.close() })
	return dw.closeErr
}

// close does the actual shutdown, once. Close is idempotent so a test that also
// closes via t.Cleanup, or a second call after an error path, cannot panic on a
// closed stop channel.
func (dw *DataWriter) close() error {
	dw.debugPrint("DataWriter: Closing - flushing all pending writes", "writer")

	// Stop the background flusher first so it doesn't race with final flushes
	close(dw.stopChan)
	dw.wg.Wait()

	// Stop admitting queued requests, drain every per-ticker worker, then wait
	// for the async flushes those workers started. Only after both are quiet
	// can the final pending flush and pool close run without racing them.
	dw.queueMu.Lock()
	dw.queuesClosed = true
	queues := make([]*writeQueue, 0, len(dw.queues))
	for _, q := range dw.queues {
		queues = append(queues, q)
	}
	dw.queueMu.Unlock()
	for _, q := range queues {
		close(q.done)
	}
	for _, q := range queues {
		q.wg.Wait()
	}
	dw.asyncMu.Lock()
	dw.asyncClosed = true
	dw.asyncMu.Unlock()
	dw.asyncWG.Wait()

	// Reject new direct writes and flush all pending writes before closing.
	dw.mu.Lock()
	dw.closed = true
	tickersToFlush := make([]string, 0, len(dw.pendingWrites))
	for ticker := range dw.pendingWrites {
		if len(dw.pendingWrites[ticker]) > 0 {
			tickersToFlush = append(tickersToFlush, ticker)
		}
	}
	dw.mu.Unlock()

	// Flush each ticker synchronously (we're shutting down, so async doesn't
	// matter). Still attempt every ticker and close the pool, but report the
	// failures instead of claiming a clean shutdown while pending rows were
	// discarded.
	var flushErrors []error
	for _, ticker := range tickersToFlush {
		if err := dw.flushTicker(ticker, true); err != nil {
			dw.logf("error", "DataWriter: Warning - failed to flush %s on close: %v", ticker, err)
			flushErrors = append(flushErrors, fmt.Errorf("flush %s: %w", ticker, err))
		} else {
			dw.logf("writer", "DataWriter: Flushed %s on close", ticker)
		}
	}

	// Close connection pool (this will checkpoint WAL and close all connections)
	if err := dw.pool.Close(); err != nil {
		flushErrors = append(flushErrors, fmt.Errorf("failed to close connection pool: %w", err))
	}
	if dw.writerLock != nil {
		dw.writerLock.Release()
		dw.writerLock = nil
	}
	if len(flushErrors) > 0 {
		return errors.Join(flushErrors...)
	}

	dw.debugPrint("DataWriter: Closed successfully", "writer")
	return nil
}
