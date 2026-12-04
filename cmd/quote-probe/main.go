// Command quote-probe fetches the live Gexbot snapshot endpoints for every
// enabled ticker through the real client + query planner, in parallel, and
// reports what the API returned. It is a one-off diagnostic, not shipped.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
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
	keysMode := flag.Bool("keys", false, "dump the full JSON key tree of classic_zero for -tickers and exit")
	tickersFlag := flag.String("tickers", "ES_SPX,NQ_NDX", "comma-separated tickers for -keys")
	findFlag := flag.String("find", "contract,expir,basis,settle,roll,month,symbol,series", "substrings to flag among the dumped keys (comma-separated)")
	flag.Parse()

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

	client := api.NewClient(settings.APITKey, func(string, string) {})

	// -keys names its own tickers, so it does not depend on what is enabled for
	// collection.
	if *keysMode {
		tickers := splitList(*tickersFlag)
		if len(tickers) == 0 {
			fmt.Fprintln(os.Stderr, "no tickers given")
			os.Exit(1)
		}
		find := splitList(*findFlag)
		var failed bool
		for _, t := range tickers {
			if err := dumpEndpointKeys(client, t, "classic_zero", find, os.Stdout); err != nil {
				fmt.Fprintf(os.Stderr, "keys %s: %v\n", t, err)
				failed = true
			}
		}
		if failed {
			os.Exit(1)
		}
		return
	}

	enabled := config.GetEnabledTickers(settings.TickerConfigs)
	if len(enabled) == 0 {
		fmt.Fprintln(os.Stderr, "no tickers with collection_enabled")
		os.Exit(1)
	}
	sort.Strings(enabled)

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

func splitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// dumpEndpointKeys prints every JSON key of one endpoint response as a sorted
// dotted path, then flags any path containing one of the find substrings. It
// answers "does the vendor send a contract/expiry/basis field" from the payload
// itself, so nothing has to be inferred from the docs.
func dumpEndpointKeys(client *api.Client, ticker, endpoint string, find []string, w io.Writer) error {
	res, err := client.FetchEndpoint(nil, endpoint, ticker)
	if err != nil {
		return err
	}
	if res == nil {
		return fmt.Errorf("empty response")
	}

	var paths []string
	collectKeyPaths("", res, &paths)
	sort.Strings(paths)

	// The client adds these to every decoded response; they are not vendor
	// fields and must not be counted as such in the doc.
	injected := map[string]bool{"_response_time": true, "_response_headers": true}

	fmt.Fprintf(w, "\n=== %s %s ===\n", ticker, endpoint)
	fmt.Fprintf(w, "captured_at_utc=%s\n", time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "top_level_keys=%d (vendor=%d client_added=%d) dotted_paths=%d\n",
		len(res), len(res)-countInjected(res, injected), countInjected(res, injected), len(paths))

	fmt.Fprintln(w, "\n-- top-level keys --")
	var top []string
	for k := range res {
		top = append(top, k)
	}
	sort.Strings(top)
	for _, k := range top {
		note := ""
		if injected[k] {
			note = "  (client-added)"
		}
		fmt.Fprintf(w, "  %s\t%s%s\n", k, jsonType(res[k]), note)
	}

	fmt.Fprintln(w, "\n-- all dotted key paths --")
	for _, p := range paths {
		fmt.Fprintf(w, "  %s\n", p)
	}

	fmt.Fprintln(w, "\n-- keyword matches --")
	matched := false
	for _, p := range paths {
		lower := strings.ToLower(p)
		for _, needle := range find {
			if strings.Contains(lower, strings.ToLower(needle)) {
				fmt.Fprintf(w, "  MATCH %-10s %s\n", needle, p)
				matched = true
				break
			}
		}
	}
	if !matched {
		fmt.Fprintln(w, "  (none)")
	}
	return nil
}

// collectKeyPaths walks a decoded JSON value and records a dotted path for every
// object key. Arrays are descended without indexing so strike arrays do not
// print one path per element; the array itself is reported as "path[]".
//
// The client keeps arrays and objects as json.RawMessage (decodeResponse), so
// those have to be unmarshalled here or their keys would be invisible.
func collectKeyPaths(prefix string, v interface{}, out *[]string) {
	switch val := v.(type) {
	case map[string]interface{}:
		for k, child := range val {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			if isJSONArray(child) {
				*out = append(*out, p+"[]")
				collectKeyPaths(p, child, out)
				continue
			}
			*out = append(*out, p)
			collectKeyPaths(p, child, out)
		}
	case []interface{}:
		for _, item := range val {
			collectKeyPaths(prefix, item, out)
		}
	case json.RawMessage:
		decoded, ok := decodeRawJSON(val)
		if ok {
			collectKeyPaths(prefix, decoded, out)
		}
	}
}

func countInjected(res map[string]interface{}, injected map[string]bool) int {
	n := 0
	for k := range res {
		if injected[k] {
			n++
		}
	}
	return n
}

// isJSONArray reports whether a value is an array, whether it has already been
// decoded or is still the raw slice the client keeps.
func isJSONArray(v interface{}) bool {
	switch val := v.(type) {
	case []interface{}:
		return true
	case json.RawMessage:
		trimmed := strings.TrimSpace(string(val))
		return strings.HasPrefix(trimmed, "[")
	}
	return false
}

// decodeRawJSON turns a raw JSON array or object into the generic form the
// walker understands. A scalar is returned as-is, and anything that does not
// parse is reported as undecodable so the dump never silently drops a branch.
func decodeRawJSON(raw json.RawMessage) (interface{}, bool) {
	var decoded interface{}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

func jsonType(v interface{}) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case float64:
		return "number"
	case string:
		return "string"
	case []interface{}:
		return "array"
	case map[string]interface{}:
		return "object"
	case json.RawMessage:
		// The client keeps arrays and objects raw; report what they are.
		switch {
		case isJSONArray(val):
			return "array"
		case strings.HasPrefix(strings.TrimSpace(string(val)), "{"):
			return "object"
		default:
			return "raw"
		}
	default:
		return fmt.Sprintf("%T", v)
	}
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
