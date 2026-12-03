package scheduler

import (
	"log"
	"sync"

	"market-terminal/internal/api"
	"market-terminal/internal/config"
)

// UnifiedAdaptiveScheduler is the poll-interval policy and rate-limit holder.
// The actual per-ticker loops live in PerTickerScheduler.
type UnifiedAdaptiveScheduler struct {
	mu               sync.RWMutex
	rateLimitTracker *RateLimitTracker
	enabledTickers   []string
	settings         *config.Settings
}

// NewUnifiedAdaptiveScheduler creates a new unified adaptive scheduler
func NewUnifiedAdaptiveScheduler(settings *config.Settings) *UnifiedAdaptiveScheduler {
	tracker := NewRateLimitTracker()
	if settings != nil {
		tracker.SetAssumedLimit(settings.AssumedLimitPerMin)
	}
	return &UnifiedAdaptiveScheduler{
		rateLimitTracker: tracker,
		enabledTickers:   make([]string, 0),
		settings:         settings,
	}
}

// SetEnabledTickers sets the list of enabled tickers
func (uas *UnifiedAdaptiveScheduler) SetEnabledTickers(tickers []string) {
	uas.mu.Lock()
	defer uas.mu.Unlock()
	uas.enabledTickers = make([]string, len(tickers))
	copy(uas.enabledTickers, tickers)
}

// SetSettings updates the settings reference (call after saving settings)
func (uas *UnifiedAdaptiveScheduler) SetSettings(settings *config.Settings) {
	uas.mu.Lock()
	defer uas.mu.Unlock()
	uas.settings = settings
	if settings != nil {
		uas.rateLimitTracker.SetAssumedLimit(settings.AssumedLimitPerMin)
	}
}

// LimiterStatusLine reports the rate limiter's current belief for the usage
// log. The ticker count and endpoints are taken from the scheduler's own state.
func (uas *UnifiedAdaptiveScheduler) LimiterStatusLine() string {
	uas.mu.RLock()
	count := len(uas.enabledTickers)
	settings := uas.settings
	uas.mu.RUnlock()
	var planned []string
	if settings != nil {
		planned = api.PlannedEndpoints(settings)
	}
	return uas.rateLimitTracker.StatusLine(count, planned)
}

// CalculateInterval calculates the polling interval for a ticker based on priority
func (uas *UnifiedAdaptiveScheduler) CalculateInterval(ticker string, openCharts []interface{}) float64 {
	uas.mu.RLock()
	defer uas.mu.RUnlock()

	// Determine priority based on ticker visibility
	priority := uas.getTickerPriority(ticker, openCharts)

	// Get ticker count
	tickerCount := len(uas.enabledTickers)

	// Live intervals are the values in this switch: an open chart stays at 1s,
	// and the other tiers stay at 6/10/15s and 16/22/30s. A per-ticker
	// RefreshRateMs still overrides below.
	var interval float64
	var priorityName string
	switch priority {
	case 0: // High priority (in chart) - ALWAYS 1 second regardless of ticker count
		interval = 1.0
		priorityName = "HIGH"
	case 1: // Medium priority (enabled but not in chart)
		priorityName = "MEDIUM"
		if tickerCount <= 5 {
			interval = 6.0
		} else if tickerCount <= 20 {
			interval = 10.0
		} else {
			interval = 15.0
		}
	default: // Low priority
		priorityName = "LOW"
		if tickerCount <= 5 {
			interval = 16.0
		} else if tickerCount <= 20 {
			interval = 22.0
		} else {
			interval = 30.0
		}
	}

	baseInterval := interval // Store for logging

	// Check for per-ticker refresh rate override
	refreshRateMs := uas.getTickerRefreshRate(ticker)
	if refreshRateMs > 0 {
		interval = float64(refreshRateMs) / 1000.0
	}

	// Ensure minimum interval based on rate limits. Buckets are per endpoint,
	// so a poll that calls eleven endpoints does not spend eleven slots of one.
	planned := api.PlannedEndpoints(uas.settings)
	minInterval := uas.rateLimitTracker.GetMinimumInterval(tickerCount, planned)
	if minInterval > 0 && interval < minInterval {
		interval = minInterval
	}

	// Log interval calculation only when debugging (hot path - called every cycle)
	if uas.settings != nil && uas.settings.EnableDebug {
		log.Printf("[SCHEDULER] %s: priority=%s(%d), tickerCount=%d, baseInterval=%.1fs, refreshOverride=%dms, finalInterval=%.1fs, openCharts=%d",
			ticker, priorityName, priority, tickerCount, baseInterval, refreshRateMs, interval, len(openCharts))
	}

	return interval
}

// getTickerPriority determines the priority of a ticker (0=high, 1=medium, 2=low)
func (uas *UnifiedAdaptiveScheduler) getTickerPriority(ticker string, openCharts []interface{}) int {
	// Check if ticker is in any open chart (highest priority - overrides user setting)
	// openCharts contains ticker strings from the chart tracker
	if openCharts != nil {
		for _, chartItem := range openCharts {
			if chartTicker, ok := chartItem.(string); ok && chartTicker == ticker {
				return 0 // High priority - ticker is displayed in a chart
			}
		}
	}

	// Check user-configured priority from settings
	if uas.settings != nil && uas.settings.TickerConfigs != nil {
		if tickerConfig, exists := uas.settings.TickerConfigs[ticker]; exists {
			switch tickerConfig.Priority {
			case "high":
				return 0 // High priority - user configured
			case "low":
				return 2 // Low priority - user configured
			default:
				return 1 // Medium priority (default)
			}
		}
	}

	// Check if ticker is enabled (medium priority)
	// This includes collection-only tickers (collection_enabled=true, display=false)
	for _, t := range uas.enabledTickers {
		if t == ticker {
			return 1 // Medium priority - enabled for collection but not displayed
		}
	}

	return 2 // Low priority - not enabled
}

// getTickerRefreshRate gets the per-ticker refresh rate override (in milliseconds)
// Returns 0 if disabled/not set (use priority-based scheduling)
// Returns minimum 1000ms if a custom rate is set
func (uas *UnifiedAdaptiveScheduler) getTickerRefreshRate(ticker string) int {
	if uas.settings == nil {
		return 0
	}

	// Access ticker configs directly from settings
	if uas.settings.TickerConfigs == nil {
		return 0
	}

	if tickerConfig, exists := uas.settings.TickerConfigs[ticker]; exists {
		if tickerConfig.RefreshRateMs != nil {
			rate := *tickerConfig.RefreshRateMs
			if rate == 0 {
				return 0 // Disabled - use priority-based scheduling
			}
			if rate < 1000 {
				return 1000 // Enforce minimum 1000ms
			}
			return rate
		}
	}

	return 0 // Default: use priority-based scheduling
}

// GetRateLimitTracker returns the rate limit tracker
func (uas *UnifiedAdaptiveScheduler) GetRateLimitTracker() *RateLimitTracker {
	return uas.rateLimitTracker
}
