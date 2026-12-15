// Command budget prints the API request cost of the current config, with no
// network calls. It answers "how many requests will the live poll and the
// archive pass make?" before a session runs, so a plan can be sized against the
// account's quota instead of discovered from the log afterwards.
package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	_ "time/tzdata" // Embed IANA timezone database for Windows compatibility

	"market-terminal/internal/api"
	"market-terminal/internal/config"
)

// Budget is the request cost of one configuration.
type Budget struct {
	LiveTickers    int
	ArchiveTickers int
	Endpoints      int
	// LiveTickerSeconds is a regular 6.5h ET session.
	LiveTickerSeconds float64
	// LivePerSession is one poll of every live ticker for the whole session at
	// the base (open-chart) cadence. It is an upper bound: the scheduler spaces
	// ticks so the fan-out stays under the ceiling.
	LivePerSession int64
	// ArchivePerSession is one archive download per enabled ticker.
	ArchivePerSession int64
	PerDay            int64
}

// 6.5h regular session in seconds (09:30-16:00 ET).
const sessionSeconds = 6.5 * 3600

// liveIntervalSeconds is the open-chart cadence the poll shares. Without a
// learned limit the scheduler raises it; this uses the base 1s so the figure is
// the worst case at that cadence.
const liveIntervalSeconds = 1.0

// ComputeBudget returns the request cost for settings. It makes no API calls and
// reads only the ticker flags and endpoint plan.
func ComputeBudget(settings *config.Settings, sessionSec float64) Budget {
	b := Budget{Endpoints: api.PlannedEndpointsPerTicker(settings)}
	if settings == nil {
		return b
	}
	b.LiveTickers = len(config.GetLiveTickers(settings.TickerConfigs))
	b.ArchiveTickers = len(config.GetEnabledTickers(settings.TickerConfigs))
	b.LiveTickerSeconds = sessionSec

	polls := sessionSec / liveIntervalSeconds
	b.LivePerSession = int64(polls) * int64(b.LiveTickers) * int64(b.Endpoints)
	b.ArchivePerSession = int64(b.ArchiveTickers)
	b.PerDay = b.LivePerSession + b.ArchivePerSession
	return b
}

func main() {
	cfgPath := flag.String("config", "", "path to config.yaml (default: the app's config)")
	session := flag.Float64("session-hours", 6.5, "length of a regular session in hours")
	flag.Parse()

	path := *cfgPath
	if path == "" {
		p, err := config.GetConfigPath()
		if err != nil {
			fmt.Fprintln(os.Stderr, "config path:", err)
			os.Exit(2)
		}
		path = p
	}
	settings, err := config.NewSettingsManager(path).LoadSettings()
	if err != nil {
		fmt.Fprintln(os.Stderr, "load settings:", err)
		os.Exit(2)
	}

	b := ComputeBudget(settings, *session*3600)
	live := config.GetLiveTickers(settings.TickerConfigs)
	archive := config.GetEnabledTickers(settings.TickerConfigs)
	sort.Strings(live)
	sort.Strings(archive)

	fmt.Printf("endpoints/ticker: %d\n", b.Endpoints)
	fmt.Printf("live tickers (%d): %v\n", b.LiveTickers, live)
	fmt.Printf("archive tickers (%d): %v\n", b.ArchiveTickers, archive)
	fmt.Println()
	fmt.Printf("live poll at %.1fs cadence: %d requests/session (%d tickers x %d endpoints x %d polls)\n",
		liveIntervalSeconds, b.LivePerSession, b.LiveTickers, b.Endpoints, int64(b.LiveTickerSeconds/liveIntervalSeconds))
	fmt.Printf("archive pass: %d requests/session (one download per enabled ticker)\n", b.ArchivePerSession)
	fmt.Printf("per day: %d requests\n", b.PerDay)
	fmt.Println()
	fmt.Printf("assumed ceiling: %d/min = %d/session; live worst case is %.1fx the ceiling\n",
		settings.AssumedLimitPerMin,
		int64(float64(settings.AssumedLimitPerMin)*b.LiveTickerSeconds/60),
		rateRatio(b.LivePerSession, settings.AssumedLimitPerMin, b.LiveTickerSeconds))
}

// rateRatio is the live worst case divided by the assumed ceiling over a
// session. >1 means the base cadence would exceed the ceiling and the scheduler
// must stretch the interval.
func rateRatio(livePerSession int64, assumedPerMin int, sessionSec float64) float64 {
	ceiling := float64(assumedPerMin) * sessionSec / 60
	if ceiling <= 0 {
		return 0
	}
	return float64(livePerSession) / ceiling
}
