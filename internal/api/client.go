package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// Client handles HTTP requests to the GEXBot API
type Client struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
	userAgent  string
	mu         sync.RWMutex
	debugPrint func(string, string)
	debugOn    func(string) bool

	// Request usage tracking (every HTTP attempt counts against the API quota)
	requestCount     atomic.Int64 // Total requests this session
	lastLoggedCount  atomic.Int64 // Count at last usage log line
	sessionStartTime time.Time
	stop             chan struct{}
	stopOnce         sync.Once

	// limiterStatus, when set, describes what the scheduler's rate limiter
	// believes (limit, remaining, interval). It is appended to the usage line so
	// the effective budget is visible even when the API sends no headers.
	limiterMu     sync.RWMutex
	limiterStatus func() string

	// archiveIdleTimeout and archiveSpoolDir belong to EOD archive recovery.
	// Both are fields so tests can shorten the idle bound and the recovery
	// manager can keep spool files beside the data instead of in RAM-backed /tmp.
	archiveMu          sync.RWMutex
	archiveIdleTimeout time.Duration
	archiveSpoolDir    string
}

// SetLimiterStatus installs a callback that returns the limiter's current view
// as a short "limit=… remaining=… interval=…" string. It is logged once a minute.
func (c *Client) SetLimiterStatus(fn func() string) {
	c.limiterMu.Lock()
	c.limiterStatus = fn
	c.limiterMu.Unlock()
}

func (c *Client) limiterLine() string {
	c.limiterMu.RLock()
	fn := c.limiterStatus
	c.limiterMu.RUnlock()
	if fn == nil {
		return "limit=unknown remaining=unknown interval=unknown"
	}
	return fn()
}

// maxSnapshotBody bounds one snapshot response. A proxy error page or a runaway
// payload must not be read into memory without a limit.
const maxSnapshotBody = 64 << 20

// NewClient creates a new API client with connection pooling
func NewClient(apiKey string, debugPrint func(string, string)) *Client {
	// Create HTTP client with connection pooling
	transport := &http.Transport{
		MaxIdleConns:        config.HTTPPoolConnections,
		MaxIdleConnsPerHost: config.HTTPPoolMaxSize,
		IdleConnTimeout:     90 * time.Second,
		// Bound connect and TLS handshake, not only the header wait: the long
		// client has no overall timeout, so a stalled TCP/TLS handshake could
		// otherwise consume the full request context.
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}

	httpClient := &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
	}

	client := &Client{
		apiKey:             apiKey,
		baseURL:            config.APIBaseURL,
		httpClient:         httpClient,
		userAgent:          "MarketTerminalGexbot/1.0",
		debugPrint:         debugPrint,
		archiveIdleTimeout: archiveReadIdleTimeout,
		sessionStartTime:   time.Now(),
		stop:               make(chan struct{}),
	}

	// Log request usage once a minute so burn rate against the monthly
	// quota is visible in the log file
	go client.usageLogger()

	return client
}

// SetDebugGate skips formatting log lines when the category is disabled.
func (c *Client) SetDebugGate(fn func(string) bool) {
	c.debugOn = fn
}

func (c *Client) logf(category, format string, args ...interface{}) {
	if c.debugOn != nil && !c.debugOn(category) {
		return
	}
	if c.debugPrint != nil {
		c.debugPrint(fmt.Sprintf(format, args...), category)
	}
}

// usageLogger periodically logs API request usage (once a minute, only when
// requests were made in that window)
func (c *Client) usageLogger() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
			total := c.requestCount.Load()
			last := c.lastLoggedCount.Load()
			if total == last {
				continue
			}
			c.lastLoggedCount.Store(total)

			elapsed := time.Since(c.sessionStartTime)
			perMinute := total - last
			utils.Logf("[API-USAGE] %d requests this session (%.1fh) | %d in last minute | projected %d/hour | %s",
				total, elapsed.Hours(), perMinute, perMinute*60, c.limiterLine())
		}
	}
}

// getAPIKey returns the current API key in a thread-safe way.
func (c *Client) getAPIKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.apiKey
}

// getBaseURL returns the API host in a thread-safe way.
func (c *Client) getBaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL
}

// SetBaseURL points the client at another host. Recovery tests use it.
func (c *Client) SetBaseURL(base string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.baseURL = strings.TrimRight(base, "/")
}

// SetArchiveIdleTimeout overrides the idle bound used while spooling an EOD
// archive. A non-positive value restores the production default. It exists so
// recovery tests can exercise a stalled archive without waiting a minute.
func (c *Client) SetArchiveIdleTimeout(d time.Duration) {
	if d <= 0 {
		d = archiveReadIdleTimeout
	}
	c.archiveMu.Lock()
	c.archiveIdleTimeout = d
	c.archiveMu.Unlock()
}

func (c *Client) archiveIdle() time.Duration {
	c.archiveMu.RLock()
	defer c.archiveMu.RUnlock()
	if c.archiveIdleTimeout <= 0 {
		return archiveReadIdleTimeout
	}
	return c.archiveIdleTimeout
}

// SetArchiveSpoolDir places EOD archive temp files in dir instead of the
// system temp directory. An empty value restores the system default.
func (c *Client) SetArchiveSpoolDir(dir string) {
	c.archiveMu.Lock()
	c.archiveSpoolDir = strings.TrimSpace(dir)
	c.archiveMu.Unlock()
}

func (c *Client) archiveSpool() string {
	c.archiveMu.RLock()
	defer c.archiveMu.RUnlock()
	return c.archiveSpoolDir
}

// FetchEndpoint fetches data from a specific API endpoint.
// ctx cancels a batch: a new attempt does not start after it is done, and a
// request already inside Do is aborted with the context.
func (c *Client) FetchEndpoint(ctx context.Context, endpoint, ticker string) (map[string]interface{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	apiKey := strings.TrimSpace(c.getAPIKey())
	if apiKey == "" {
		return nil, &SubscriptionError{
			Endpoint: endpoint,
			Message:  "API key is not configured. Set GEXBOT_API_KEY or save an API key in settings to use Bearer authentication.",
		}
	}

	// Get endpoint URL template
	urlTemplate, ok := Endpoints[endpoint]
	if !ok {
		return nil, fmt.Errorf("unknown endpoint: %s", endpoint)
	}

	// Build URL
	url := fmt.Sprintf(urlTemplate, c.getBaseURL(), ticker)

	// Retry logic for transient errors
	maxRetries := 3
	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		requestStartTime := time.Now()

		c.logf("api", "API: Fetching %s for %s (attempt %d/%d)", endpoint, ticker, attempt+1, maxRetries)

		// Build authenticated request (GEXBot now requires header-based auth).
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to build request for %s/%s: %w", endpoint, ticker, err)
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("User-Agent", c.userAgent)
		req.Header.Set("Accept", "application/json")

		// Make HTTP request (every attempt counts against the API quota)
		c.requestCount.Add(1)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if attempt < maxRetries-1 && ctx.Err() == nil {
				delay := retryDelay(attempt, "")
				c.logf("api", "⏳ Request error fetching %s for %s (attempt %d/%d) - retrying in %v", endpoint, ticker, attempt+1, maxRetries, delay)
				if !sleepContext(ctx, delay) {
					return nil, ctx.Err()
				}
				continue
			}
			return nil, fmt.Errorf("request error after %d attempts: %w", maxRetries, err)
		}

		// Calculate response time
		responseTime := time.Since(requestStartTime)

		// Check status code
		if resp.StatusCode == 401 {
			resp.Body.Close()
			return nil, &SubscriptionError{
				Endpoint: endpoint,
				Message:  fmt.Sprintf("Unauthorized access to %s for %s. Check API key and subscription tier.", endpoint, ticker),
			}
		} else if resp.StatusCode == 403 {
			resp.Body.Close()
			return nil, &SubscriptionError{
				Endpoint: endpoint,
				Message:  fmt.Sprintf("Access forbidden to %s for %s. This endpoint requires a subscription tier you don't have.", endpoint, ticker),
			}
		} else if resp.StatusCode == 429 {
			// Rate limit exceeded
			retryAfter := resp.Header.Get("Retry-After")
			resp.Body.Close()
			return nil, &RateLimitError{
				Endpoint:   endpoint,
				Message:    fmt.Sprintf("Rate limit exceeded for %s on %s", endpoint, ticker),
				RetryAfter: retryAfter,
			}
		} else if resp.StatusCode != 200 {
			// Read a short error body; do not buffer an unbounded proxy page.
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
			resp.Body.Close()
			bodyStr := string(body)
			// A gateway blip is not the account's fault. The docs require
			// exponential backoff for 5xx, and a retry costs one quota slot.
			if retryableStatus(resp.StatusCode) && attempt < maxRetries-1 && ctx.Err() == nil {
				lastErr = &RequestError{
					Endpoint:   endpoint,
					StatusCode: resp.StatusCode,
					Message:    fmt.Sprintf("HTTP %d error fetching %s for %s: %s", resp.StatusCode, endpoint, ticker, bodyStr),
				}
				delay := retryDelay(attempt, resp.Header.Get("Retry-After"))
				c.logf("api", "⏳ HTTP %d fetching %s for %s (attempt %d/%d) - retrying in %v", resp.StatusCode, endpoint, ticker, attempt+1, maxRetries, delay)
				if !sleepContext(ctx, delay) {
					return nil, ctx.Err()
				}
				continue
			}
			return nil, &RequestError{
				Endpoint:   endpoint,
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("HTTP %d error fetching %s for %s: %s", resp.StatusCode, endpoint, ticker, bodyStr),
			}
		}

		// Read response body with a hard size cap.
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshotBody+1))
		resp.Body.Close()
		if err == nil && len(body) > maxSnapshotBody {
			return nil, fmt.Errorf("%s for %s exceeded %d bytes", endpoint, ticker, maxSnapshotBody)
		}
		if err != nil {
			lastErr = err
			if attempt < maxRetries-1 && ctx.Err() == nil {
				delay := retryDelay(attempt, "")
				if !sleepContext(ctx, delay) {
					return nil, ctx.Err()
				}
				continue
			}
			return nil, fmt.Errorf("failed to read response body: %w", err)
		}

		// Scalars are decoded. Arrays and objects stay raw so profiles can be
		// gzipped without being decoded and encoded again.
		data, err := decodeResponse(body)
		if err != nil {
			// A truncated body decodes as invalid JSON. One retry separates a
			// dropped connection from a real API change.
			if attempt < maxRetries-1 && ctx.Err() == nil {
				lastErr = err
				delay := retryDelay(attempt, "")
				c.logf("api", "⏳ Invalid JSON from %s for %s (attempt %d/%d) - retrying in %v", endpoint, ticker, attempt+1, maxRetries, delay)
				if !sleepContext(ctx, delay) {
					return nil, ctx.Err()
				}
				continue
			}
			return nil, &RequestError{
				Endpoint:      endpoint,
				Message:       fmt.Sprintf("Invalid JSON response from %s for %s: %v", endpoint, ticker, err),
				OriginalError: err,
			}
		}

		// Extract rate limit headers
		rateLimitHeaders := make(map[string]string)
		for _, headerName := range []string{"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "Retry-After"} {
			if val := resp.Header.Get(headerName); val != "" {
				rateLimitHeaders[headerName] = val
			}
		}

		// Add headers to response data
		if len(rateLimitHeaders) > 0 {
			data["_response_headers"] = rateLimitHeaders
		}

		// Add response time
		data["_response_time"] = responseTime.Seconds()

		c.logf("api", "API: Successfully fetched %s for %s (response time: %.3fs, fields: %d)",
			endpoint, ticker, responseTime.Seconds(), len(data))

		return data, nil
	}

	return nil, fmt.Errorf("failed after %d attempts: %w", maxRetries, lastErr)
}

// decodeResponse keeps arrays and objects as raw JSON and decodes scalars.
func decodeResponse(body []byte) (map[string]interface{}, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	data := make(map[string]interface{}, len(raw))
	for key, value := range raw {
		value = bytes.TrimSpace(value)
		if len(value) == 0 || string(value) == "null" {
			data[key] = nil
			continue
		}
		switch value[0] {
		case '[', '{':
			data[key] = json.RawMessage(value)
		default:
			var decoded interface{}
			if err := json.Unmarshal(value, &decoded); err != nil {
				return nil, err
			}
			data[key] = decoded
		}
	}
	return data, nil
}

// SetAPIKey updates the API key
func (c *Client) SetAPIKey(apiKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.apiKey = apiKey
}

// RequestCount returns the number of API requests made this session.
func (c *Client) RequestCount() int64 {
	return c.requestCount.Load()
}

// Close stops the usage logger and releases idle connections.
func (c *Client) Close() {
	c.stopOnce.Do(func() { close(c.stop) })
	c.httpClient.CloseIdleConnections()
}

func sleepContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// retryableStatus is the set of gateway failures worth another attempt.
func retryableStatus(code int) bool {
	switch code {
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryDelay grows with the attempt and adds jitter so tickers that failed
// together do not retry in lockstep. A Retry-After value wins when present.
func retryDelay(attempt int, retryAfter string) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && seconds > 0 {
		if seconds > 30 {
			seconds = 30
		}
		return time.Duration(seconds)*time.Second + jitter(250*time.Millisecond)
	}
	delays := []time.Duration{150 * time.Millisecond, 500 * time.Millisecond, 1500 * time.Millisecond}
	delay := delays[len(delays)-1]
	if attempt >= 0 && attempt < len(delays) {
		delay = delays[attempt]
	}
	return delay + jitter(delay/2)
}

func jitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(int64(max)))
}
