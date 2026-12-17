package api

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxArchiveBytes         = int64(512 << 20)
	maxExpandedEntryBytes   = int64(8 << 30)
	maxExpandedArchiveBytes = int64(16 << 30)
	maxSampleJSONBytes      = int64(32 << 20)
	maxActiveSpoolBytes     = int64(8 << 30)
)

var activeArchiveSpool atomic.Int64

func reserveSpoolBytes(n int64) bool {
	for {
		cur := activeArchiveSpool.Load()
		if cur+n > maxActiveSpoolBytes {
			return false
		}
		if activeArchiveSpool.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func releaseSpoolBytes(n int64) {
	activeArchiveSpool.Add(-n)
}

// expandReader bounds decompressed bytes per entry and per archive, returning
// an error as soon as the source tries to produce more than the budget.
type expandReader struct {
	r        io.Reader
	entry    int64
	total    *int64
	maxEntry int64
	maxTotal int64
}

func (b *expandReader) Read(p []byte) (int, error) {
	if b.entry >= b.maxEntry || *b.total >= b.maxTotal {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("archive expanded size exceeds budget")
		}
		if err == io.EOF {
			return 0, io.EOF
		}
		return 0, err
	}
	roomEntry := b.maxEntry - b.entry
	roomTotal := b.maxTotal - *b.total
	limit := int64(len(p))
	if roomEntry < limit {
		limit = roomEntry
	}
	if roomTotal < limit {
		limit = roomTotal
	}
	n, err := b.r.Read(p[:limit])
	b.entry += int64(n)
	*b.total += int64(n)
	return n, err
}

// The recovery routes can stream a whole session or a whole day archive, so
// they use a client without the snapshot timeout. The context still bounds
// them.
func (c *Client) longClient() *http.Client {
	return &http.Client{Transport: c.httpClient.Transport}
}

// historyRequestTimeout is the per-ticker deadline for a history or archive
// request. A whole session archive can take a while to fetch and spool, but a
// pass must always return; without a bound a stalled stream holds the worker
// forever and wg.Wait() never finishes.
const historyRequestTimeout = 10 * time.Minute

// historyReadIdleTimeout aborts a body that stops producing bytes for this
// long. A stream that sent headers and then went silent is a stalled
// connection, not a slow download, so it must not wait out the full deadline.
// It is a variable so tests can shorten the window instead of sleeping for it.
var historyReadIdleTimeout = 5 * time.Second

// archiveReadIdleTimeout is the equivalent idle bound for the whole-session
// EOD archive route. It is deliberately longer than the live history stream:
// the archive endpoint can pause for several seconds while it assembles or
// flushes a large zip, and a 5 s cutoff cancelled whole tickers with
// "archive read failed: context canceled". The request deadline still bounds
// a genuinely stuck download.
const archiveReadIdleTimeout = 60 * time.Second

// idleWatchdog wraps a response body and cancels the request when no bytes
// arrive within idle. It keeps a live-but-slow stream alive because the timer
// resets on every chunk, and turns a stalled stream into a read error so the
// caller's deadline is not the only thing standing between it and a hang.
type idleWatchdog struct {
	body   io.ReadCloser
	timer  *time.Timer
	idle   time.Duration
	cancel context.CancelFunc
}

func newIdleWatchdog(body io.ReadCloser, idle time.Duration, cancel context.CancelFunc) *idleWatchdog {
	return &idleWatchdog{
		body:   body,
		timer:  time.AfterFunc(idle, cancel),
		idle:   idle,
		cancel: cancel,
	}
}

func (w *idleWatchdog) Read(p []byte) (int, error) {
	n, err := w.body.Read(p)
	if n > 0 {
		w.timer.Reset(w.idle)
	}
	if err != nil {
		w.timer.Stop()
	}
	return n, err
}

func (w *idleWatchdog) Close() error {
	w.timer.Stop()
	return w.body.Close()
}

// pause stops the idle timer while the caller is busy with work that does not
// read the body (a database write in the sample visitor). Without this a slow
// write would trip the idle deadline and cancel a stream that is still live.
// A paused stream cannot be declared stalled; resume re-arms a full window.
func (w *idleWatchdog) pause() { w.timer.Stop() }

func (w *idleWatchdog) resume() { w.timer.Reset(w.idle) }

// stop disarms the idle timer once the body is fully read, so a long parse of
// the spooled file is not mistaken for a stalled stream.
func (w *idleWatchdog) stop() {
	w.timer.Stop()
}

// HistorySample is one recovered snapshot. Payload keeps the decoded scalar
// fields and the raw ladders, ready for SplitBackfillSample.
type HistorySample struct {
	Timestamp float64
	Payload   map[string]interface{}
}

// FetchIntradayHistory returns today's one-second snapshots for one category.
// It is the slice form of FetchIntradayHistoryStream. A long span with full
// ladders can be very large, so a caller that processes samples incrementally
// should use the stream form instead of holding every decoded map.
func (c *Client) FetchIntradayHistory(ctx context.Context, ticker, pkg, category string, start, end int64) ([]HistorySample, error) {
	var samples []HistorySample
	err := c.FetchIntradayHistoryStream(ctx, ticker, pkg, category, start, end, func(sample HistorySample) error {
		samples = append(samples, sample)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return samples, nil
}

// FetchIntradayHistoryStream streams today's one-second snapshots for one
// category and calls visit for each decoded sample as it arrives.
// POST /hist/{ticker}/{package}/{category}, up to eight hours per request.
func (c *Client) FetchIntradayHistoryStream(ctx context.Context, ticker, pkg, category string, start, end int64, visit func(HistorySample) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if visit == nil {
		return fmt.Errorf("history %s/%s: nil visit", pkg, category)
	}
	apiKey := strings.TrimSpace(c.getAPIKey())
	if apiKey == "" {
		return &SubscriptionError{Endpoint: pkg + "/" + category, Message: "API key is not configured"}
	}
	if end <= start {
		return fmt.Errorf("history range is empty")
	}
	url := fmt.Sprintf("%s/hist/%s/%s/%s", c.getBaseURL(), ticker, pkg, category)
	body, err := json.Marshal(map[string]int64{"start": start, "end": end})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, historyRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson")

	c.requestCount.Add(1)
	resp, err := c.longClient().Do(req)
	if err != nil {
		return fmt.Errorf("history request failed: %w", err)
	}
	defer resp.Body.Close()
	// Arm the idle watchdog before the status check: an error response body
	// that stalls must be bounded like a successful stream.
	wd := newIdleWatchdog(resp.Body, historyReadIdleTimeout, cancel)
	defer wd.stop()
	resp.Body = wd
	if err := historyStatusError(resp, pkg+"/"+category); err != nil {
		return err
	}

	if err := parseHistoryStream(ctx, wd, func(sample HistorySample) error {
		// The visitor can write a batch to SQLite (up to the busy timeout).
		// A slow write is not a stalled stream, so do not let the idle timer
		// cancel the request while the sample is being processed.
		wd.pause()
		defer wd.resume()
		return visit(sample)
	}); err != nil {
		return fmt.Errorf("history %s/%s: %w", pkg, category, err)
	}
	return nil
}

// ReadEODArchive downloads the latest archive for one ticker and hands every
// sample to visit as it is decoded, so a large day never has to sit in memory
// as decoded maps. The archive date comes from Content-Disposition.
//
// expect is the session the caller wants ("2006-01-02"), or "" to accept
// whatever the server serves. When the served archive is for an older session
// (not published yet) the body is not read: an *ArchiveNotPublishedError is
// returned so the caller can retry later without downloading it.
// GET /hist/eod/{ticker}
func (c *Client) ReadEODArchive(ctx context.Context, ticker, expect string, visit func(endpoint string, sample HistorySample) error) (string, error) {
	return c.ReadEODArchiveObserved(ctx, ticker, expect, nil, visit)
}

// ReadEODArchiveObserved is ReadEODArchive with a begin callback invoked once
// the served session date is known and before the body is read or parsed. A
// caller that writes rows as they are decoded uses it to reject an archive for
// the wrong session before any of that archive reaches the database; the error
// begin returns is passed back from this call unread.
func (c *Client) ReadEODArchiveObserved(ctx context.Context, ticker, expect string, begin func(servedDate string) error, visit func(endpoint string, sample HistorySample) error) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	apiKey := strings.TrimSpace(c.getAPIKey())
	if apiKey == "" {
		return "", &SubscriptionError{Endpoint: "hist/eod", Message: "API key is not configured"}
	}
	url := fmt.Sprintf("%s/hist/eod/%s", c.getBaseURL(), ticker)
	ctx, cancel := context.WithTimeout(ctx, historyRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/zip")

	c.requestCount.Add(1)
	resp, err := c.longClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("archive request failed: %w", err)
	}
	body := newIdleWatchdog(resp.Body, c.archiveIdle(), cancel)
	defer body.Close()
	resp.Body = body
	if err := historyStatusError(resp, "hist/eod"); err != nil {
		return "", err
	}
	archiveDate := archiveDateFromDisposition(resp.Header.Get("Content-Disposition"))

	// Abort before reading the body when the archive is for an earlier session.
	// The archive route serves only the latest completed session, so a date
	// header older than the requested one means this session is not published.
	if expect != "" && archiveDate != "" && archiveDate < expect {
		return archiveDate, &ArchiveNotPublishedError{Requested: expect, Served: archiveDate}
	}
	if begin != nil {
		if err := begin(archiveDate); err != nil {
			return archiveDate, err
		}
	}

	// Stream the body to a temp file rather than buffering it in RAM. A
	// session archive can be hundreds of MB, and two recovery workers run at
	// once; the file also lets zip.NewReader seek without a full copy. The cap
	// still bounds it, and the shared spool budget bounds all workers.
	spooled, size, err := spoolToTempFileBudgeted(c.archiveSpool(), body, maxArchiveBytes, true)
	if err != nil {
		return archiveDate, err
	}
	defer releaseSpoolBytes(size)
	// The body is fully spooled; disarm the watchdog so the parse of the local
	// file cannot be mistaken for an idle stream.
	body.stop()
	defer func() {
		spooled.Close()
		os.Remove(spooled.Name())
	}()

	var expandedTotal int64
	reader, err := zip.NewReader(spooled, size)
	if err != nil {
		// Some deployments answer the route with a single JSON stream.
		if _, seekErr := spooled.Seek(0, io.SeekStart); seekErr != nil {
			return archiveDate, fmt.Errorf("archive rewind failed: %w", seekErr)
		}
		expanded := &expandReader{r: spooled, total: &expandedTotal, maxEntry: maxExpandedArchiveBytes, maxTotal: maxExpandedArchiveBytes}
		err = parseHistoryStream(ctx, expanded, func(sample HistorySample) error {
			if payloadHasLadder(sample.Payload) {
				return fmt.Errorf("non-zip archive carries ladder fields without endpoint names; refusing to settle without ladders")
			}
			return visit("", sample)
		})
		if err != nil {
			return archiveDate, fmt.Errorf("archive is not a readable zip: %w", err)
		}
		return archiveDate, nil
	}

	for _, file := range reader.File {
		select {
		case <-ctx.Done():
			return archiveDate, ctx.Err()
		default:
		}
		if file.FileInfo().IsDir() {
			continue
		}
		// Refuse an entry belonging to another ticker (or with no ticker path):
		// its rows would be merged into the requested ticker's day.
		rawParts := strings.Split(strings.ReplaceAll(file.Name, "\\", "/"), "/")
		if len(rawParts) < 4 {
			continue
		}
		entryTicker := strings.ToLower(strings.TrimSpace(rawParts[len(rawParts)-4]))
		if entryTicker == "" || !strings.EqualFold(entryTicker, ticker) {
			continue
		}
		pkg, category, ok := archivePathParts(file.Name)
		if !ok {
			continue
		}
		endpoint := EndpointForArchive(pkg, category)
		if endpoint == "" {
			continue
		}
		entry, err := file.Open()
		if err != nil {
			return archiveDate, fmt.Errorf("archive entry %s: %w", file.Name, err)
		}
		var data io.Reader = entry
		var gz *gzip.Reader
		if strings.HasSuffix(strings.ToLower(file.Name), ".gz") {
			gz, err = gzip.NewReader(entry)
			if err != nil {
				entry.Close()
				return archiveDate, fmt.Errorf("archive entry %s: %w", file.Name, err)
			}
			data = gz
		}
		expandedEntry := &expandReader{r: data, total: &expandedTotal, maxEntry: maxExpandedEntryBytes, maxTotal: maxExpandedArchiveBytes}
		err = parseHistoryStream(ctx, expandedEntry, func(sample HistorySample) error {
			return visit(endpoint, sample)
		})
		if gz != nil {
			gz.Close()
		}
		entry.Close()
		if err != nil {
			return archiveDate, fmt.Errorf("archive entry %s: %w", file.Name, err)
		}
	}
	return archiveDate, nil
}

// spoolToTempFile copies body into a temp file under dir (or the system temp
// directory when dir is empty), up to max bytes, and returns the open file
// positioned at its start with its size. The caller owns the file and must
// close and remove it. Reading to disk instead of RAM keeps a 300 MB archive
// from costing 300 MB of heap per recovery worker; putting dir beside the data
// keeps it off a RAM-backed /tmp as well.
func spoolToTempFile(dir string, body io.Reader, max int64) (*os.File, int64, error) {
	return spoolToTempFileBudgeted(dir, body, max, false)
}

// spoolToTempFileBudgeted also reserves shared spool budget incrementally as
// bytes arrive, so concurrent workers cannot both write a large archive before
// one is rejected. On success the caller owns the reservation (releaseSpoolBytes
// with the returned size); on failure everything reserved here is released.
func spoolToTempFileBudgeted(dir string, body io.Reader, max int64, budgeted bool) (*os.File, int64, error) {
	if dir != "" {
		if info, err := os.Lstat(dir); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return nil, 0, fmt.Errorf("archive spool directory %s is not a real directory", dir)
			}
		} else if !os.IsNotExist(err) {
			return nil, 0, fmt.Errorf("archive spool directory: %w", err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, 0, fmt.Errorf("archive spool directory: %w", err)
		}
	}
	f, err := os.CreateTemp(dir, "eod-archive-*.zip")
	if err != nil {
		return nil, 0, fmt.Errorf("archive temp file: %w", err)
	}
	fail := func(reserved int64, err error) (*os.File, int64, error) {
		_ = f.Close()
		_ = os.Remove(f.Name())
		if budgeted && reserved > 0 {
			releaseSpoolBytes(reserved)
		}
		return nil, 0, err
	}
	var written int64
	buf := make([]byte, 128<<10)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if written+int64(n) > max {
				return fail(written, fmt.Errorf("archive is larger than %d MB", max>>20))
			}
			if budgeted && !reserveSpoolBytes(int64(n)) {
				return fail(written, fmt.Errorf("archive spool budget exceeded (%d MB active)", activeArchiveSpool.Load()>>20))
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return fail(written+int64(n), fmt.Errorf("archive write failed: %w", werr))
			}
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fail(written, fmt.Errorf("archive read failed: %w", rerr))
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(written, fmt.Errorf("archive rewind failed: %w", err))
	}
	return f, written, nil
}

func historyStatusError(resp *http.Response, what string) error {
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return &SubscriptionError{Endpoint: what, Message: "Unauthorized. Check the API key."}
	case http.StatusForbidden:
		return &SubscriptionError{Endpoint: what, Message: "This endpoint requires a subscription tier you don't have."}
	case http.StatusTooManyRequests:
		return &RateLimitError{
			Endpoint:   what,
			Message:    "Rate limit exceeded",
			RetryAfter: resp.Header.Get("Retry-After"),
		}
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	return &RequestError{
		Endpoint:   what,
		StatusCode: resp.StatusCode,
		Message:    fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))),
	}
}

// parseHistoryStream reads either an NDJSON stream or a JSON array of snapshot
// objects and calls visit for each one. It polls ctx on every sample so a quit
// stops mid-entry instead of waiting for the current entry to finish.
// payloadHasLadder reports whether a decoded snapshot carries a profile
// ladder. A non-zip stream has no endpoint path to assign one to, so the
// recovery pass must not quietly drop it and call the day complete.
func payloadHasLadder(payload map[string]interface{}) bool {
	for _, key := range []string{"strikes", "mini_contracts"} {
		if nonEmptyLadderValue(payload[key]) {
			return true
		}
	}
	if raw, ok := payload["profiles"]; ok && nonEmptyLadderObject(raw) {
		return true
	}
	return false
}

func nonEmptyLadderValue(value interface{}) bool {
	switch v := value.(type) {
	case json.RawMessage:
		trimmed := bytes.TrimSpace(v)
		if len(trimmed) == 0 {
			return false
		}
		switch trimmed[0] {
		case '[':
			var arr []json.RawMessage
			return json.Unmarshal(trimmed, &arr) == nil && len(arr) > 0
		case '{':
			var obj map[string]json.RawMessage
			return json.Unmarshal(trimmed, &obj) == nil && len(obj) > 0
		case 'n':
			return !bytes.Equal(trimmed, []byte("null"))
		default:
			return true
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return false
		}
		// A JSON-encoded ladder can arrive as a string carrying an array or
		// object (for example "[ ]"). Parse it instead of comparing the raw
		// text, so whitespace-only containers are not mistaken for data.
		if trimmed[0] == '[' || trimmed[0] == '{' {
			return nonEmptyLadderValue(json.RawMessage(trimmed))
		}
		return trimmed != "null"
	case []interface{}:
		return len(v) > 0
	case map[string]interface{}:
		return len(v) > 0
	default:
		return value != nil
	}
}

func nonEmptyLadderObject(value interface{}) bool {
	switch v := value.(type) {
	case json.RawMessage:
		trimmed := bytes.TrimSpace(v)
		if len(trimmed) == 0 {
			return false
		}
		switch trimmed[0] {
		case '[':
			// An array-shaped profiles value can carry endpoint objects too.
			var arr []json.RawMessage
			if json.Unmarshal(trimmed, &arr) != nil {
				return false
			}
			for _, item := range arr {
				if nonEmptyLadderObject(item) {
					return true
				}
			}
			return false
		case '{':
			var obj map[string]json.RawMessage
			if json.Unmarshal(trimmed, &obj) != nil {
				return false
			}
			for _, key := range []string{"strikes", "mini_contracts"} {
				if raw, ok := obj[key]; ok && nonEmptyLadderValue(raw) {
					return true
				}
			}
			for _, raw := range obj {
				if nonEmptyLadderObject(raw) {
					return true
				}
			}
			return false
		default:
			return false
		}
	case map[string]interface{}:
		for _, key := range []string{"strikes", "mini_contracts"} {
			if nonEmptyLadderValue(v[key]) {
				return true
			}
		}
		for _, item := range v {
			if nonEmptyLadderObject(item) {
				return true
			}
		}
		return false
	case []interface{}:
		for _, item := range v {
			if nonEmptyLadderObject(item) {
				return true
			}
		}
		return false
	}
	return false
}

func parseHistoryStream(ctx context.Context, r io.Reader, visit func(HistorySample) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	buffered := bufio.NewReaderSize(r, 64*1024)
	first, err := firstNonSpace(buffered)
	if err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	if first == '[' {
		dec := json.NewDecoder(buffered)
		if _, err := dec.Token(); err != nil {
			return err
		}
		for dec.More() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return err
			}
			if int64(len(raw)) > maxSampleJSONBytes {
				return fmt.Errorf("archive sample exceeds %d MB", maxSampleJSONBytes>>20)
			}
			sample, ok, err := decodeHistorySample(raw)
			if err != nil {
				return err
			}
			if ok {
				if err := visit(sample); err != nil {
					return err
				}
			}
		}
		_, err := dec.Token()
		return err
	}

	scanner := bufio.NewScanner(buffered)
	scanner.Buffer(make([]byte, 0, 256*1024), int(maxSampleJSONBytes))
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		sample, ok, err := decodeHistorySample(line)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := visit(sample); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func firstNonSpace(r *bufio.Reader) (byte, error) {
	for {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			if err := r.UnreadByte(); err != nil {
				return 0, err
			}
			return b, nil
		}
	}
}

// decodeHistorySample pulls the timestamp out of one object and leaves the
// rest exactly as the snapshot routes return it.
func decodeHistorySample(raw []byte) (HistorySample, bool, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return HistorySample{}, false, nil
	}
	payload, err := decodeResponse(raw)
	if err != nil {
		return HistorySample{}, false, err
	}
	ts, found := historyTimestamp(payload)
	if !found {
		return HistorySample{}, false, nil
	}
	for _, key := range []string{"timestamp", "t", "time", "ts"} {
		delete(payload, key)
	}
	return HistorySample{Timestamp: ts, Payload: payload}, true, nil
}

func historyTimestamp(payload map[string]interface{}) (float64, bool) {
	for _, key := range []string{"timestamp", "t", "time", "ts"} {
		value, ok := payload[key]
		if !ok {
			continue
		}
		ts, ok := toSeconds(value)
		if ok && ts > 0 {
			return ts, true
		}
	}
	return 0, false
}

func toSeconds(value interface{}) (float64, bool) {
	finite := func(v float64) (float64, bool) {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return normalizeEpoch(v), true
	}
	switch v := value.(type) {
	case float64:
		return finite(v)
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, false
		}
		return finite(f)
	case string:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, false
		}
		return finite(f)
	default:
		return 0, false
	}
}

// normalizeEpoch converts milli/micro/nanosecond epochs to seconds. The loop is
// bounded: a non-finite value used to divide forever.
func normalizeEpoch(v float64) float64 {
	for i := 0; i < 4 && v > 1e11; i++ {
		v /= 1000
	}
	return v
}

// archivePathParts reads {TICKER}/{package}/{category}/{file} entry names.
func archivePathParts(name string) (string, string, bool) {
	parts := strings.Split(strings.ReplaceAll(name, "\\", "/"), "/")
	if len(parts) < 3 {
		return "", "", false
	}
	pkg := strings.ToLower(strings.TrimSpace(parts[len(parts)-3]))
	category := strings.ToLower(strings.TrimSpace(parts[len(parts)-2]))
	if pkg == "" || category == "" {
		return "", "", false
	}
	return pkg, category, true
}

// archiveDatePattern finds the session date inside an archive file name, in
// either 2026-11-17 or 20261117 form.
var archiveDatePattern = regexp.MustCompile(`(20\d{2})-?(\d{2})-?(\d{2})`)

func archiveDateFromDisposition(value string) string {
	if value == "" {
		return ""
	}
	match := archiveDatePattern.FindStringSubmatch(value)
	if match == nil {
		return ""
	}
	parsed, err := time.Parse("2006-01-02", match[1]+"-"+match[2]+"-"+match[3])
	if err != nil || parsed.Year() < 2000 {
		return ""
	}
	return parsed.Format("2006-01-02")
}
