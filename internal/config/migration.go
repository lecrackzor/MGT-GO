package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// MigrateOldSettings migrates old JSON settings file to new YAML format
// Returns true if migration was performed, false if old file doesn't exist
func MigrateOldSettings(oldSettingsPath string, newConfigPath string) (bool, error) {
	// Check if old file exists
	if _, err := os.Stat(oldSettingsPath); os.IsNotExist(err) {
		return false, nil // No old file, nothing to migrate
	}

	// Read old JSON file
	data, err := os.ReadFile(oldSettingsPath)
	if err != nil {
		return false, fmt.Errorf("failed to read old settings file: %w", err)
	}

	// Parse JSON
	var oldSettings map[string]interface{}
	if err := json.Unmarshal(data, &oldSettings); err != nil {
		return false, fmt.Errorf("failed to parse old settings file: %w", err)
	}

	// Keep the key in the new settings file. Do not copy it into a side note.
	apiKey, _ := oldSettings["api_key"].(string)

	// Create new settings from the defaults, then overlay the old file. A key
	// the old file never carried must keep its default instead of migrating as
	// a Go zero (which disabled logging, 24-hour times and chart colors).
	defaults := getDefaultSettings()
	newSettings := &Settings{
		APITKey:                            apiKey,
		NinjaAPIKey:                        getString(oldSettings, "ninja_api_key", ""),
		APISubscriptionTiers:               getStringSlice(oldSettings, "api_subscription_tiers", defaults.APISubscriptionTiers),
		CollectAllEndpoints:                getBool(oldSettings, "collect_all_endpoints", defaults.CollectAllEndpoints),
		DataDirectory:                      getString(oldSettings, "data_directory", defaults.DataDirectory),
		EnableDebug:                        getBool(oldSettings, "enable_debug", defaults.EnableDebug),
		EnableLogging:                      getBool(oldSettings, "enable_logging", defaults.EnableLogging),
		HideConsole:                        getBool(oldSettings, "hide_console", defaults.HideConsole),
		UseMarketTime:                      getBool(oldSettings, "use_market_time", defaults.UseMarketTime),
		Use24HourTime:                      getBool(oldSettings, "use_24_hour_time", defaults.Use24HourTime),
		CloseAfterMarketClose:              getBool(oldSettings, "close_after_market_close", defaults.CloseAfterMarketClose),
		StartBeforeMarketOpen:              getBool(oldSettings, "start_before_market_open", defaults.StartBeforeMarketOpen),
		HiddenPlots:                        getStringSlice(oldSettings, "hidden_plots", defaults.HiddenPlots),
		ShowDialogWarnings:                 getBool(oldSettings, "show_dialog_warnings", defaults.ShowDialogWarnings),
		CrosshairColor:                     getString(oldSettings, "crosshair_color", defaults.CrosshairColor),
		CrosshairTextSize:                  getInt(oldSettings, "crosshair_text_size", defaults.CrosshairTextSize),
		CrosshairTextPlacement:             getString(oldSettings, "crosshair_text_placement", defaults.CrosshairTextPlacement),
		CrosshairBackgroundOpacity:         getInt(oldSettings, "crosshair_background_opacity", defaults.CrosshairBackgroundOpacity),
		CrosshairAxisMarkersEnabled:        getBool(oldSettings, "crosshair_axis_markers_enabled", defaults.CrosshairAxisMarkersEnabled),
		CrosshairAxisMarkerSide:            getString(oldSettings, "crosshair_axis_marker_side", defaults.CrosshairAxisMarkerSide),
		AlertDisplayTimeoutMs:              getInt(oldSettings, "alert_display_timeout_ms", defaults.AlertDisplayTimeoutMs),
		PriceColor:                         getString(oldSettings, "price_color", defaults.PriceColor),
		LegendOpacity:                      getInt(oldSettings, "legend_opacity", defaults.LegendOpacity),
		LegendFontColor:                    getString(oldSettings, "legend_font_color", defaults.LegendFontColor),
		LegendFontSize:                     getInt(oldSettings, "legend_font_size", defaults.LegendFontSize),
		LegendBackgroundTransparent:        getBool(oldSettings, "legend_background_transparent", defaults.LegendBackgroundTransparent),
		LegendBackgroundColor:              getString(oldSettings, "legend_background_color", defaults.LegendBackgroundColor),
		PriceAxisLocation:                  getString(oldSettings, "price_axis_location", defaults.PriceAxisLocation),
		Alerts:                             getInterfaceSlice(oldSettings, "alerts"),
		ProfileSettings:                    getMapOr(oldSettings, "profile_settings", defaults.ProfileSettings),
		ProfileSampleSeconds:               getInt(oldSettings, "profile_sample_seconds", defaults.ProfileSampleSeconds),
		EODBackfillEnabled:                 getBool(oldSettings, "eod_backfill_enabled", defaults.EODBackfillEnabled),
		EODBackfillTime:                    getString(oldSettings, "eod_backfill_time", defaults.EODBackfillTime),
		IntradayBackfillEnabled:            getBool(oldSettings, "intraday_backfill_enabled", defaults.IntradayBackfillEnabled),
		IntradayBackfillIntervalMinutes:    getInt(oldSettings, "intraday_backfill_interval_minutes", defaults.IntradayBackfillIntervalMinutes),
		IntradayFillMaxRequestsPerCategory: getIntAny(oldSettings, []string{"intraday_fill_max_requests_per_category", "intraday_fill_max_requests_per_day"}, defaults.IntradayFillMaxRequestsPerCategory),
		IntradayFillMinGapSeconds:          getInt(oldSettings, "intraday_fill_min_gap_seconds", defaults.IntradayFillMinGapSeconds),
		ArchiveTaskEnabled:                 getBool(oldSettings, "archive_task_enabled", defaults.ArchiveTaskEnabled),
		ArchiveTaskTime:                    getString(oldSettings, "archive_task_time", defaults.ArchiveTaskTime),
		EODMaxLadderMB:                     getInt(oldSettings, "eod_max_ladder_mb", defaults.EODMaxLadderMB),
		DataRetentionDays:                  getInt(oldSettings, "data_retention_days", defaults.DataRetentionDays),
		MinFreeGB:                          getInt(oldSettings, "min_free_gb", defaults.MinFreeGB),
		AssumedLimitPerMin:                 getInt(oldSettings, "assumed_limit_per_min", defaults.AssumedLimitPerMin),
		MaxSampleAgeSeconds:                getInt(oldSettings, "max_sample_age_seconds", defaults.MaxSampleAgeSeconds),
		Classic:                            getMapOr(oldSettings, "classic", defaults.Classic),
		State:                              getMapOr(oldSettings, "state", defaults.State),
		Orderflow:                          getMapOr(oldSettings, "orderflow", defaults.Orderflow),
		Charts:                             getInterfaceSlice(oldSettings, "charts"),
		Tickers:                            getInterfaceSlice(oldSettings, "tickers"),
		TickerOrder:                        getStringSlice(oldSettings, "ticker_order", defaults.TickerOrder),
		ChartColors:                        getStringMap(oldSettings, "chart_colors", defaults.ChartColors),
		ChartColorsOff:                     getStringSlice(oldSettings, "chart_colors_off", defaults.ChartColorsOff),
		ChartZoomFilterPercent:             getFloat64(oldSettings, "chart_zoom_filter_percent", defaults.ChartZoomFilterPercent),
		AutoFollowBufferPx:                 getFloat64(oldSettings, "auto_follow_buffer_px", defaults.AutoFollowBufferPx),
		WindowWidth:                        getInt(oldSettings, "window_width", defaults.WindowWidth),
		WindowHeight:                       getInt(oldSettings, "window_height", defaults.WindowHeight),
	}

	// Migrate ticker_configs if present
	if tickerConfigsRaw, ok := oldSettings["ticker_configs"].(map[string]interface{}); ok {
		tickerConfigs := make(map[string]TickerConfig)
		for ticker, configRaw := range tickerConfigsRaw {
			if configMap, ok := configRaw.(map[string]interface{}); ok {
				tickerConfigs[ticker] = TickerConfig{
					Display:           getBool(configMap, "display", true),
					CollectionEnabled: getBool(configMap, "collection_enabled", true),
					Priority:          getString(configMap, "priority", "medium"),
					RefreshRateMs:     getIntPtr(configMap, "refresh_rate_ms"),
				}
			}
		}
		newSettings.TickerConfigs = tickerConfigs
	}

	// Create config directory
	configDir := filepath.Dir(newConfigPath)
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return false, fmt.Errorf("failed to create config directory: %w", err)
	}

	// Save new YAML config. SaveSettingsWithOptions keeps only a key already on
	// disk when saveAPIKey=false, and during migration that file does not exist
	// yet, so pass the migration key explicitly.
	manager := NewSettingsManager(newConfigPath)
	if err := manager.SaveSettingsWithOptions(newSettings, apiKey != ""); err != nil {
		return false, fmt.Errorf("failed to save new config: %w", err)
	}
	// The old JSON can still carry the API key. Keep it for rollback but make
	// it owner-only, matching the new config. Do not chmod through a symlink.
	if info, err := os.Lstat(oldSettingsPath); err == nil && info.Mode().IsRegular() {
		_ = os.Chmod(oldSettingsPath, 0600)
	}

	return true, nil
}

// Helper functions for type-safe extraction
func getString(m map[string]interface{}, key string, defaultValue string) string {
	if val, ok := m[key]; ok {
		if str, ok := val.(string); ok {
			return str
		}
	}
	return defaultValue
}

func getInt(m map[string]interface{}, key string, defaultValue int) int {
	if val, ok := m[key]; ok {
		switch v := val.(type) {
		case int:
			return v
		case float64:
			return int(v)
		}
	}
	return defaultValue
}

func getFloat64(m map[string]interface{}, key string, defaultValue float64) float64 {
	if val, ok := m[key]; ok {
		switch v := val.(type) {
		case float64:
			return v
		case int:
			return float64(v)
		}
	}
	return defaultValue
}

// getIntAny reads the first key that holds an integer, so a renamed setting can
// keep the value its old key carried.
func getIntAny(m map[string]interface{}, keys []string, defaultValue int) int {
	for _, key := range keys {
		if val, ok := m[key]; ok {
			switch v := val.(type) {
			case int:
				return v
			case float64:
				return int(v)
			}
		}
	}
	return defaultValue
}

func getBool(m map[string]interface{}, key string, defaultValue bool) bool {
	if val, ok := m[key]; ok {
		if b, ok := val.(bool); ok {
			return b
		}
	}
	return defaultValue
}

func getStringSlice(m map[string]interface{}, key string, defaultValue []string) []string {
	if val, ok := m[key]; ok {
		if arr, ok := val.([]interface{}); ok {
			result := make([]string, 0, len(arr))
			for _, item := range arr {
				if str, ok := item.(string); ok {
					result = append(result, str)
				}
			}
			return result
		}
	}
	return defaultValue
}

func getInterfaceSlice(m map[string]interface{}, key string) []interface{} {
	if val, ok := m[key]; ok {
		if arr, ok := val.([]interface{}); ok {
			return arr
		}
	}
	return []interface{}{}
}

func getMap(m map[string]interface{}, key string) map[string]interface{} {
	if val, ok := m[key]; ok {
		if m, ok := val.(map[string]interface{}); ok {
			return m
		}
	}
	return make(map[string]interface{})
}

// getMapOr keeps the caller's default map when the key is absent, so a
// defaults-seeded migration does not replace a populated default with {}.
func getMapOr(m map[string]interface{}, key string, fallback map[string]interface{}) map[string]interface{} {
	if val, ok := m[key]; ok {
		if mm, ok := val.(map[string]interface{}); ok {
			return mm
		}
	}
	return fallback
}

// getStringMap reads a string-valued map from old JSON settings.
func getStringMap(m map[string]interface{}, key string, fallback map[string]string) map[string]string {
	val, ok := m[key]
	if !ok {
		return fallback
	}
	raw, ok := val.(map[string]interface{})
	if !ok {
		return fallback
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func getIntPtr(m map[string]interface{}, key string) *int {
	if val, ok := m[key]; ok {
		switch v := val.(type) {
		case int:
			return &v
		case float64:
			i := int(v)
			return &i
		}
	}
	return nil
}
