// Command quote-probe fetches the live Gexbot snapshot endpoints for every
// enabled ticker through the real client + query planner, in parallel, and
// reports what the API returned. It is a one-off diagnostic, not shipped.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
)

func main() {
	cfgPath, err := config.GetConfigPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config path:", err)
		os.Exit(1)
	}
	mgr := config.NewSettingsManager(cfgPath)
	settings, err := mgr.LoadSettings()
	if err != nil {
		fmt.Fprintln(os.Stderr, "load settings:", err)
		os.Exit(1)
	}
	if strings.TrimSpace(settings.APITKey) == "" {
		fmt.Fprintln(os.Stderr, "no API key in config")
		os.Exit(1)
	}

	enabled := config.GetEnabledTickers(settings.TickerConfigs)
	if len(enabled) == 0 {
		fmt.Fprintln(os.Stderr, "no tickers with collection_enabled")
		os.Exit(1)
	}
	sort.Strings(enabled)

	client := api.NewClient(settings.APITKey, func(string, string) {})
	querySystem := api.NewQuerySystem(settings, client)

	planned := api.PlannedEndpoints(settings)
	fmt.Printf("tiers=%v collect_all=%v\n", settings.APISubscriptionTiers, settings.CollectAllEndpoints)
	fmt.Printf("enabled tickers=%d\n", len(enabled))
	fmt.Printf("planned endpoints/ticker=%d: %v\n", len(planned), planned)
	fmt.Println()

	queries := querySystem.BuildValidatedQueries(enabled, enabled)
	fmt.Printf("validated queries=%d (%d tickers x %d endpoints)\n\n", len(queries), len(enabled), len(planned))

	type outcome struct {
		ok      bool
		err     error
		spot    bool
		zeroG   bool
		strikes int
		mini    int
		status  string
	}
	results := make(map[api.Query]outcome, len(queries))
	var mu sync.Mutex
	var wg sync.WaitGroup
	var peak, inflight atomic.Int64
	sem := make(chan struct{}, 128)

	start := time.Now()
	for _, q := range queries {
		wg.Add(1)
		go func(q api.Query) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cur := inflight.Add(1)
			defer inflight.Add(-1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			res, err := client.FetchEndpoint(nil, q.Endpoint, q.Ticker)
			o := outcome{err: err}
			if err == nil && res != nil {
				o.ok = true
				o.status = "200"
				if _, ok := res["spot"]; ok {
					o.spot = true
				}
				if _, ok := res["zero_gamma"]; ok {
					o.zeroG = true
				}
				o.strikes = arrayLen(res["strikes"])
				o.mini = arrayLen(res["mini_contracts"])
				if h, ok := res["_response_headers"].(map[string]string); ok {
					if rem, ok := h["X-RateLimit-Remaining"]; ok {
						o.status += " rem=" + rem
					}
				}
			} else if err != nil {
				o.status = errStatus(err)
			}
			mu.Lock()
			results[q] = o
			mu.Unlock()
		}(q)
	}
	wg.Wait()
	elapsed := time.Since(start)

	// Per-ticker rollup.
	tickerErrs := map[string][]string{}
	tickerOK := map[string]int{}
	var totalErr int
	for q, o := range results {
		if !o.ok {
			tickerErrs[q.Ticker] = append(tickerErrs[q.Ticker], q.Endpoint+":"+o.status)
			totalErr++
		} else {
			tickerOK[q.Ticker]++
		}
	}

	fmt.Printf("sweep: %d requests in %s = %.0f req/s, peak in-flight=%d, errors=%d\n\n",
		len(queries), elapsed.Round(time.Millisecond), float64(len(queries))/elapsed.Seconds(), peak.Load(), totalErr)

	fmt.Println("--- per-ticker fetch summary ---")
	fmt.Printf("%-8s %s  %s\n", "ticker", "ok/endpoints", "missing fields / errors")
	var spotMissing, zeroMissing, strikesMissing, miniMissing int
	for _, t := range enabled {
		ok := tickerOK[t]
		probs := tickerErrs[t]
		// Field presence across the ticker's endpoints.
		var hasSpot, hasZero, hasStrikes, hasMini bool
		var strikesN, miniN int
		for q, o := range results {
			if q.Ticker != t {
				continue
			}
			hasSpot = hasSpot || o.spot
			hasZero = hasZero || o.zeroG
			if o.strikes > 0 {
				hasStrikes = true
				strikesN = o.strikes
			}
			if o.mini > 0 {
				hasMini = true
				miniN = o.mini
			}
		}
		var missing []string
		if !hasSpot {
			missing = append(missing, "spot")
			spotMissing++
		}
		if !hasZero {
			missing = append(missing, "zero_gamma")
			zeroMissing++
		}
		if !hasStrikes {
			missing = append(missing, "strikes")
			strikesMissing++
		}
		if !hasMini {
			missing = append(missing, "mini_contracts")
			miniMissing++
		}
		line := fmt.Sprintf("%-8s %2d/%-2d", t, ok, len(planned))
		if len(missing) > 0 {
			line += "  missing:" + strings.Join(missing, ",")
		} else {
			line += fmt.Sprintf("  strikes=%d mini=%d", strikesN, miniN)
		}
		if len(probs) > 0 {
			line += "  ERR[" + strings.Join(probs, " ") + "]"
		}
		fmt.Println(line)
	}

	fmt.Printf("\nfield coverage: spot missing on %d tickers, zero_gamma on %d, strikes on %d, mini_contracts on %d\n",
		spotMissing, zeroMissing, strikesMissing, miniMissing)
}

func arrayLen(v interface{}) int {
	switch a := v.(type) {
	case []interface{}:
		return len(a)
	case json.RawMessage:
		return rawArrayLen(a)
	}
	return 0
}

func rawArrayLen(raw json.RawMessage) int {
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil {
		return len(arr)
	}
	return 0
}

func errStatus(err error) string {
	switch e := err.(type) {
	case *api.RateLimitError:
		return "429"
	case *api.SubscriptionError:
		return "401/403"
	case *api.RequestError:
		return fmt.Sprintf("%d", e.StatusCode)
	default:
		return "err"
	}
}
