package config

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// Settings represents the application settings
// Concurrent access is protected by SettingsManager.mu, not by the struct itself
type Settings struct {
	// API Key is loaded from environment variable GEXBOT_API_KEY first, then from config file
	// Note: omitempty is removed so API key is always written when present
	APITKey string `yaml:"api_key" json:"APITKey,omitempty"`
	// NinjaAPIKey is the user's NinjaTrader integration key. Historical call and put gamma
	// require it. It is stored in the local config and is not part of the app.
	NinjaAPIKey                        string                  `yaml:"ninja_api_key" json:"NinjaAPIKey,omitempty"`
	HasAPIKey                          bool                    `yaml:"-" json:"HasAPIKey"`
	HasNinjaAPIKey                     bool                    `yaml:"-" json:"HasNinjaAPIKey"`
	APISubscriptionTiers               []string                `yaml:"api_subscription_tiers"`
	CollectAllEndpoints                bool                    `yaml:"collect_all_endpoints"` // true = collect all available data, false = chart data only
	DataDirectory                      string                  `yaml:"data_directory"`
	EnableDebug                        bool                    `yaml:"enable_debug"`
	EnableLogging                      bool                    `yaml:"enable_logging"`
	HideConsole                        bool                    `yaml:"hide_console"`
	UseMarketTime                      bool                    `yaml:"use_market_time"`  // Display times in ET instead of local time
	Use24HourTime                      bool                    `yaml:"use_24_hour_time"` // Chart times: true = 24-hour (14:30), false = 12-hour AM/PM (2:30 PM)
	CloseAfterMarketClose              bool                    `yaml:"close_after_market_close"`
	StartBeforeMarketOpen              bool                    `yaml:"start_before_market_open"`
	HiddenPlots                        []string                `yaml:"hidden_plots"` // Plots hidden by default on charts
	ShowDialogWarnings                 bool                    `yaml:"show_dialog_warnings"`
	CrosshairColor                     string                  `yaml:"crosshair_color"`
	CrosshairTextSize                  int                     `yaml:"crosshair_text_size"`
	CrosshairTextPlacement             string                  `yaml:"crosshair_text_placement"`
	CrosshairBackgroundOpacity         int                     `yaml:"crosshair_background_opacity"`
	CrosshairAxisMarkersEnabled        bool                    `yaml:"crosshair_axis_markers_enabled"`
	CrosshairAxisMarkerSide            string                  `yaml:"crosshair_axis_marker_side"`
	AlertDisplayTimeoutMs              int                     `yaml:"alert_display_timeout_ms"`
	PriceColor                         string                  `yaml:"price_color"`
	LegendOpacity                      int                     `yaml:"legend_opacity"`
	LegendFontColor                    string                  `yaml:"legend_font_color"`
	LegendFontSize                     int                     `yaml:"legend_font_size"`
	LegendBackgroundTransparent        bool                    `yaml:"legend_background_transparent"`
	LegendBackgroundColor              string                  `yaml:"legend_background_color"`
	PriceAxisLocation                  string                  `yaml:"price_axis_location"`
	Alerts                             []interface{}           `yaml:"alerts"`
	ProfileSettings                    map[string]interface{}  `yaml:"profile_settings"`
	ProfileSampleSeconds               int                     `yaml:"profile_sample_seconds"` // how often a ladder is stored; chart scalars keep the poll cadence
	EODBackfillEnabled                 bool                    `yaml:"eod_backfill_enabled"`
	EODBackfillTime                    string                  `yaml:"eod_backfill_time"`                       // ET, after the nightly export exists
	IntradayBackfillEnabled            bool                    `yaml:"intraday_backfill_enabled"`               // periodic gap fill while the market is open
	IntradayBackfillIntervalMinutes    int                     `yaml:"intraday_backfill_interval_minutes"`      // how often to sweep gaps during the session
	IntradayFillMaxRequestsPerCategory int                     `yaml:"intraday_fill_max_requests_per_category"` // cap per category per sweep
	IntradayFillMinGapSeconds          int                     `yaml:"intraday_fill_min_gap_seconds"`
	ArchiveTaskEnabled                 bool                    `yaml:"archive_task_enabled"` // scheduled headless archive run that exits when done
	ArchiveTaskTime                    string                  `yaml:"archive_task_time"`    // ET, when the headless archive run starts
	EODMaxLadderMB                     int                     `yaml:"eod_max_ladder_mb"`
	DataRetentionDays                  int                     `yaml:"data_retention_days"`    // 0 keeps every day folder
	MinFreeGB                          int                     `yaml:"min_free_gb"`            // hold recovery below this many GB free; 0 disables the floor
	AssumedLimitPerMin                 int                     `yaml:"assumed_limit_per_min"`  // request ceiling assumed when the API sends no rate-limit header; 0 uses the default
	MaxSampleAgeSeconds                int                     `yaml:"max_sample_age_seconds"` // reject a live sample whose vendor time is older than this; 0 uses the default
	Classic                            map[string]interface{}  `yaml:"classic"`
	State                              map[string]interface{}  `yaml:"state"`
	Orderflow                          map[string]interface{}  `yaml:"orderflow"`
	Charts                             []interface{}           `yaml:"charts"`
	Tickers                            []interface{}           `yaml:"tickers"`
	TickerConfigs                      map[string]TickerConfig `yaml:"ticker_configs"`
	TickerOrder                        []string                `yaml:"ticker_order,omitempty"`    // User-defined ticker display order
	ChartColors                        map[string]string       `yaml:"chart_colors"`              // Color preferences for chart data series
	ChartColorsOff                     []string                `yaml:"chart_colors_off"`          // Series hidden on charts via color settings (still collected)
	ChartZoomFilterPercent             float64                 `yaml:"chart_zoom_filter_percent"` // Default Y-axis zoom filter as % of current spot price
	AutoFollowBufferPx                 float64                 `yaml:"auto_follow_buffer_px"`     // Empty pixels after the latest bar. Reset and auto-follow both use it.
	WindowWidth                        int                     `yaml:"window_width,omitempty"`    // Last saved window width
	WindowHeight                       int                     `yaml:"window_height,omitempty"`   // Last saved window height
}

// SettingsManager manages loading and saving settings
type SettingsManager struct {
	configFile string
	settings   *Settings
	mu         sync.RWMutex
}

// GetConfigDir returns the user config directory path
func GetConfigDir() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("failed to get user config directory: %w", err)
	}
	return filepath.Join(configDir, ConfigDirName), nil
}

// GetConfigPath returns the full path to the config file (canonical: UserConfigDir/market-terminal/config.yaml)
func GetConfigPath() (string, error) {
	configDir, err := GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, ConfigFileName), nil
}

// getCanonicalConfigPath returns the single canonical config path. Never uses current directory
// to avoid duplicate configs when the app is run from different folders.
func getCanonicalConfigPath() string {
	path, err := GetConfigPath()
	if err == nil {
		return path
	}
	// Fallback: same directory as executable, then market-terminal/config.yaml
	exe, err := os.Executable()
	if err == nil {
		exeDir := filepath.Dir(exe)
		return filepath.Join(exeDir, ConfigDirName, ConfigFileName)
	}
	// Last resort: temp dir (avoid cwd so we never create config.yaml in random folders)
	dir := os.TempDir()
	return filepath.Join(dir, ConfigDirName, ConfigFileName)
}

// NewSettingsManager creates a new settings manager.
// If configFile is empty, uses the canonical path only (never current directory) to prevent duplicate configs.
func NewSettingsManager(configFile string) *SettingsManager {
	if configFile == "" {
		configFile = getCanonicalConfigPath()
	} else {
		// Resolve to absolute path so we always use one canonical location
		if abs, err := filepath.Abs(configFile); err == nil {
			configFile = abs
		}
	}

	return &SettingsManager{
		configFile: configFile,
		settings:   getDefaultSettings(),
	}
}

// knownAlternateConfigPaths returns paths where a duplicate config might exist (cwd, exe dir)
func knownAlternateConfigPaths() []string {
	var out []string
	if cwd, err := os.Getwd(); err == nil {
		out = append(out, filepath.Join(cwd, ConfigFileName))
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		out = append(out, filepath.Join(exeDir, ConfigFileName))
		out = append(out, filepath.Join(exeDir, ConfigDirName, ConfigFileName))
	}
	return out
}

// detectAndMigrateDuplicateConfig checks for config in alternate locations; if canonical doesn't exist
// but a duplicate does, copies duplicate into canonical and logs. Ensures only one config is used.
func (sm *SettingsManager) detectAndMigrateDuplicateConfig() {
	canonicalAbs, err := filepath.Abs(sm.configFile)
	if err != nil {
		return
	}
	if _, err := os.Stat(canonicalAbs); err == nil {
		// Canonical exists; just warn if duplicates exist
		for _, alt := range knownAlternateConfigPaths() {
			altAbs, _ := filepath.Abs(alt)
			if altAbs != canonicalAbs {
				if _, err := os.Stat(alt); err == nil {
					log.Printf("Config: duplicate config file found at %s; app uses canonical config at %s. Consider removing the duplicate to avoid confusion.", alt, canonicalAbs)
				}
			}
		}
		return
	}
	// Canonical doesn't exist; migrate from first duplicate found
	for _, alt := range knownAlternateConfigPaths() {
		altAbs, _ := filepath.Abs(alt)
		if altAbs == canonicalAbs {
			continue
		}
		if _, err := os.Stat(alt); err != nil {
			continue
		}
		data, err := os.ReadFile(alt)
		if err != nil {
			continue
		}
		// Validate before installing a duplicate as canonical: a corrupt file
		// copied here would fail LoadSettings and later SaveSettings refuses
		// to overwrite it, wedging every save until it is manually removed.
		var parsed Settings
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			log.Printf("Config: skipping corrupt duplicate config at %s: %v", alt, err)
			continue
		}
		dir := filepath.Dir(canonicalAbs)
		if err := os.MkdirAll(dir, 0755); err != nil {
			continue
		}
		// Refuse to write through a pre-created symlink, and use the atomic
		// writer: a crash mid-copy must not leave a truncated canonical config
		// that the next start treats as already migrated.
		if info, err := os.Lstat(canonicalAbs); err == nil && info.Mode()&os.ModeSymlink != 0 {
			log.Printf("Config: refusing to migrate over symlink at %s", canonicalAbs)
			continue
		}
		if err := writeFileAtomic(canonicalAbs, data, 0600); err != nil {
			continue
		}
		log.Printf("Config: migrated config from duplicate at %s to canonical %s. You can remove the duplicate.", alt, canonicalAbs)
		sm.configFile = canonicalAbs
		return
	}
}

// LoadSettings loads settings from file
// API key is loaded from environment variable GEXBOT_API_KEY first, then from config file
func (sm *SettingsManager) LoadSettings() (*Settings, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// Protect against duplicate configs: use only canonical path and migrate if duplicate found
	sm.detectAndMigrateDuplicateConfig()

	// Check if config file exists
	if _, err := os.Stat(sm.configFile); os.IsNotExist(err) {
		// File doesn't exist - check for old JSON file and migrate
		oldSettingsPath := filepath.Join(".", OldSettingsFileName)
		if migrated, err := MigrateOldSettings(oldSettingsPath, sm.configFile); err != nil {
			return nil, fmt.Errorf("migration failed: %w", err)
		} else if !migrated {
			// No old file, return defaults. Apply the same environment keys the
			// file path applies, or a first run ignores the Ninja key.
			sm.settings = getDefaultSettings()
			sm.settings.APITKey = os.Getenv(APIKeyEnvVar)
			sm.settings.NinjaAPIKey = strings.TrimSpace(os.Getenv(NinjaAPIKeyEnvVar))
			return sm.settings, nil
		}
		// Migration succeeded, continue to load new file
	}

	// Read config file
	data, err := os.ReadFile(sm.configFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	// Parse YAML over the defaults. Unmarshaling into a zero struct would turn
	// every key a file does not mention into a Go zero value, disabling
	// defaults such as file logging or 24-hour chart times on an older config.
	settings := *getDefaultSettings()
	if err := yaml.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}
	// A manual edit or migrated config can name an unknown symbol. It would be
	// interpolated into authenticated API paths and can produce an empty data
	// path, so drop any key that is not a valid ticker.
	for ticker := range settings.TickerConfigs {
		if !ValidTicker(ticker) {
			delete(settings.TickerConfigs, ticker)
		}
	}
	var raw map[string]interface{}
	if yaml.Unmarshal(data, &raw) == nil {
		if _, ok := raw["auto_follow_buffer_px"]; !ok || settings.AutoFollowBufferPx < 0 {
			settings.AutoFollowBufferPx = 16
		}
		// This key was renamed from the misleading intraday_fill_max_requests_per_day,
		// which was never a daily total, and a zero cap means unlimited, so an
		// existing file needs a value here. Prefer the new key whenever it is
		// present; the old key only fills an otherwise-missing value.
		if _, present := raw["intraday_fill_max_requests_per_category"]; !present {
			settings.IntradayFillMaxRequestsPerCategory = getIntAny(raw, []string{"intraday_fill_max_requests_per_day"}, settings.IntradayFillMaxRequestsPerCategory)
		}
		if settings.IntradayFillMaxRequestsPerCategory <= 0 {
			settings.IntradayFillMaxRequestsPerCategory = 8
		}
	}

	// A 0 or negative ladder cap used to mean "unlimited", which let a recovered
	// ticker-day add hundreds of MB. Treat it as the explicit default instead.
	if settings.EODMaxLadderMB <= 0 {
		settings.EODMaxLadderMB = DefaultEODMaxLadderMB
	}
	// The free-space floor is opt-in. 0 disables it, so a config without the
	// key does not silently hold recovery on a new install; a negative value
	// is treated as off rather than as "unlimited gigabytes".
	if settings.MinFreeGB < 0 {
		settings.MinFreeGB = 0
	}
	// A 0 assumed request ceiling would leave the poll unbounded when the API
	// sends no headers; use the default so a ceiling always exists.
	if settings.AssumedLimitPerMin <= 0 {
		settings.AssumedLimitPerMin = DefaultAssumedLimitPerMin
	}
	// A 0 sample-age limit would accept any staleness; use the default.
	if settings.MaxSampleAgeSeconds <= 0 {
		settings.MaxSampleAgeSeconds = DefaultMaxSampleAgeSeconds
	}
	// Neither the nightly recovery nor the headless archive task can recover
	// today's export before 17:00 ET; a configured earlier clock would target
	// the previous session and leave today's archive for the next day. Normalize
	// both to valid ET times so the UI and effective schedule agree.
	settings.EODBackfillTime = normalizeArchiveTaskTime(settings.EODBackfillTime)
	settings.ArchiveTaskTime = normalizeArchiveTaskTime(settings.ArchiveTaskTime)

	// Load API key from environment variable first, fallback to config file
	apiKey := os.Getenv(APIKeyEnvVar)
	if apiKey == "" {
		// Use API key from config file
		apiKey = settings.APITKey
		if apiKey == "" {
			log.Printf("WARNING: API key is empty in both environment variable and config file")
		}
	} else {
		// If env var is set, use it but also preserve the one from config file for fallback
		if settings.APITKey != "" && settings.APITKey != apiKey {
			log.Printf("NOTE: Environment variable API key differs from config file, using env var")
		}
	}
	settings.APITKey = apiKey
	settings.NinjaAPIKey = strings.TrimSpace(settings.NinjaAPIKey)
	if settings.NinjaAPIKey == "" {
		settings.NinjaAPIKey = strings.TrimSpace(os.Getenv(NinjaAPIKeyEnvVar))
	}

	// An empty tier list is Classic everywhere else; normalize it here so the
	// settings UI does not enable every State/Greek layer the backend drops.
	if len(settings.APISubscriptionTiers) == 0 {
		settings.APISubscriptionTiers = []string{"classic"}
	}

	// Initialize TickerConfigs if nil
	if settings.TickerConfigs == nil {
		settings.TickerConfigs = make(map[string]TickerConfig)
	}

	sm.settings = &settings
	return sm.settings, nil
}

// normalizeArchiveTaskTime validates an ET HH:MM clock and clamps times before
// the 17:00 ET archive publication to 17:00.
func normalizeArchiveTaskTime(value string) string {
	value = strings.TrimSpace(value)
	parts := strings.SplitN(value, ":", 2)
	if len(parts) != 2 || !allDigits(parts[0]) || len(parts[0]) > 2 || len(parts[1]) != 2 || !allDigits(parts[1]) {
		return "17:15"
	}
	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour > 23 {
		return "17:15"
	}
	minute, err := strconv.Atoi(parts[1])
	if err != nil || minute > 59 {
		return "17:15"
	}
	if hour < 17 {
		return "17:00"
	}
	return fmt.Sprintf("%02d:%02d", hour, minute)
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// SaveSettings saves settings to file
// Note: API key is NOT saved to file (should be in environment variable)
// If saveAPIKey is true, the API key will be saved (for first-time setup only)
func (sm *SettingsManager) SaveSettings(settings *Settings) error {
	return sm.SaveSettingsWithOptions(settings, false)
}

// SaveSettingsWithOptions saves settings with options
// saveAPIKey: if true, saves the API key to file (for first-time setup)
func (sm *SettingsManager) SaveSettingsWithOptions(settings *Settings, saveAPIKey bool) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// Create directory if it doesn't exist
	dir := filepath.Dir(sm.configFile)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	// Create a copy for saving
	saveSettings := *settings
	// Never persist a ticker key that cannot be used in a data path or API URL.
	for ticker := range saveSettings.TickerConfigs {
		if !ValidTicker(ticker) {
			delete(saveSettings.TickerConfigs, ticker)
		}
	}
	// Apply the same normalization LoadSettings applies, so the published
	// snapshot used after a failed post-save reload has the effective values.
	if saveSettings.IntradayFillMaxRequestsPerCategory <= 0 {
		saveSettings.IntradayFillMaxRequestsPerCategory = 8
	}
	if saveSettings.EODMaxLadderMB <= 0 {
		saveSettings.EODMaxLadderMB = DefaultEODMaxLadderMB
	}
	if saveSettings.MinFreeGB < 0 {
		saveSettings.MinFreeGB = 0
	}
	if saveSettings.AssumedLimitPerMin <= 0 {
		saveSettings.AssumedLimitPerMin = DefaultAssumedLimitPerMin
	}
	if saveSettings.MaxSampleAgeSeconds <= 0 {
		saveSettings.MaxSampleAgeSeconds = DefaultMaxSampleAgeSeconds
	}
	if len(saveSettings.APISubscriptionTiers) == 0 {
		saveSettings.APISubscriptionTiers = []string{"classic"}
	}
	saveSettings.NinjaAPIKey = strings.TrimSpace(saveSettings.NinjaAPIKey)
	saveSettings.EODBackfillTime = normalizeArchiveTaskTime(saveSettings.EODBackfillTime)
	saveSettings.ArchiveTaskTime = normalizeArchiveTaskTime(saveSettings.ArchiveTaskTime)

	existingKey, existingNinja := "", ""
	existingData, readErr := os.ReadFile(sm.configFile)
	if readErr == nil {
		var existingSettings Settings
		if err := yaml.Unmarshal(existingData, &existingSettings); err != nil {
			// Refuse to overwrite an existing file we cannot parse: a routine
			// save would replace it with a keyless, partially zero config.
			return fmt.Errorf("existing config could not be parsed; refusing to overwrite: %w", err)
		}
		existingKey = existingSettings.APITKey
		existingNinja = strings.TrimSpace(existingSettings.NinjaAPIKey)
	} else if !os.IsNotExist(readErr) {
		// A transient read error is not "no existing key"; do not overwrite.
		return fmt.Errorf("existing config could not be read; refusing to overwrite: %w", readErr)
	}
	if !saveAPIKey {
		// For normal saves, preserve the API key already on disk (or leave it
		// absent): an environment-provided key must not be silently persisted
		// into config.yaml by a routine settings save.
		saveSettings.APITKey = existingKey
	} else if saveSettings.APITKey == "" {
		log.Printf("ERROR: SaveSettingsWithOptions called with saveAPIKey=true but API key is empty!")
	}
	// A Ninja key can also come from the environment. Clear it from the saved
	// copy when it was env-only and nothing is already on disk; this must also
	// apply to first-run/API-key saves, not only routine saves. A user-typed
	// key differs from the env value and is still persisted.
	if existingNinja == "" && saveSettings.NinjaAPIKey == strings.TrimSpace(os.Getenv(NinjaAPIKeyEnvVar)) {
		saveSettings.NinjaAPIKey = ""
	}

	// Marshal to YAML
	data, err := yaml.Marshal(&saveSettings)
	if err != nil {
		return fmt.Errorf("failed to marshal settings: %w", err)
	}

	// Verify API key is in the marshaled data
	if saveSettings.APITKey != "" {
		// Check if API key appears in YAML string with a non-empty value
		dataStr := string(data)
		// Check for both "api_key:" and that it's not just "api_key: \"\""
		hasApiKeyField := strings.Contains(dataStr, "api_key:")
		hasEmptyApiKey := strings.Contains(dataStr, "api_key: \"\"") || strings.Contains(dataStr, "api_key: ''")

		if !hasApiKeyField || (hasApiKeyField && hasEmptyApiKey && saveAPIKey) {
			log.Printf("WARNING: API key not found or empty in marshaled YAML data! Forcing inclusion.")
			// Force include API key by creating a map and marshaling
			settingsMap := make(map[string]interface{})
			if err := yaml.Unmarshal(data, &settingsMap); err == nil {
				settingsMap["api_key"] = saveSettings.APITKey
				if newData, err := yaml.Marshal(&settingsMap); err == nil {
					data = newData
					if !strings.Contains(string(newData), "api_key:") || strings.Contains(string(newData), "api_key: \"\"") {
						log.Printf("ERROR: SaveSettingsWithOptions: API key still not properly in YAML after forcing!")
					}
				} else {
					log.Printf("ERROR: SaveSettingsWithOptions: Failed to marshal settings map with API key: %v", err)
				}
			} else {
				log.Printf("ERROR: SaveSettingsWithOptions: Failed to unmarshal data to map: %v", err)
			}
		}
	}

	// Write to file atomically. 0600 keeps the API key in the user profile from
	// other accounts; the rename means an interrupted save cannot leave a
	// truncated/empty config that would load as all-zero settings.
	if err := writeFileAtomic(sm.configFile, data, 0600); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	// Verify file was actually written
	if _, err := os.Stat(sm.configFile); os.IsNotExist(err) {
		return fmt.Errorf("config file was not created: %s", sm.configFile)
	}

	// Publish the saved snapshot only after the file write succeeds, so a
	// failed save cannot silently change in-memory settings. Keep the caller's
	// in-memory API key even when saveAPIKey=false deliberately kept it out of
	// the file (for example an environment-supplied key).
	published := saveSettings
	published.APITKey = settings.APITKey
	published.NinjaAPIKey = settings.NinjaAPIKey
	sm.settings = &published

	// Log success
	log.Printf("Settings file written successfully: %s (size: %d bytes)", sm.configFile, len(data))

	return nil
}

// writeFileAtomic writes data to a unique temp file in the destination
// directory, syncs it, then renames it over path.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	// Never replace a symlink with a regular file: a user-managed config link
	// would be silently destroyed. The duplicate-migration path has the same
	// guard; applying it here covers every settings write.
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write through symlinked config %s", path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer func() {
		_ = os.Remove(tempName)
	}()
	if err := temp.Chmod(perm); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, path); err != nil {
		return err
	}
	// Make the rename durable across a power loss. Directory sync is not
	// supported on every platform, so this is best-effort.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// GetConfigPath returns the config file path
func (sm *SettingsManager) GetConfigPath() string {
	return sm.configFile
}

// SetSettings updates the internal settings (thread-safe)
// Note: This preserves the API key if the new settings don't have one
func (sm *SettingsManager) SetSettings(settings *Settings) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// Preserve API key if new settings don't have one
	if settings.APITKey == "" && sm.settings != nil && sm.settings.APITKey != "" {
		settings.APITKey = sm.settings.APITKey
	}

	sm.settings = settings
}

// GetSettings returns current settings (thread-safe).
// Callers that write maps must CloneSettings first. This pointer is shared
// with the collector until the next save publishes a new object.
func (sm *SettingsManager) GetSettings() *Settings {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.settings
}

// CloneSettings deep-copies settings so a mutator can edit maps without
// racing readers that still hold the published pointer.
func CloneSettings(settings *Settings) (*Settings, error) {
	if settings == nil {
		return nil, fmt.Errorf("settings are not ready")
	}
	data, err := yaml.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("clone settings: %w", err)
	}
	var out Settings
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("clone settings: %w", err)
	}
	if out.TickerConfigs == nil {
		out.TickerConfigs = map[string]TickerConfig{}
	}
	return &out, nil
}

// RedactedSettings is the copy sent to the webview and /api/settings.
// The API key stays in the config file and on the published settings object.
func RedactedSettings(settings *Settings) *Settings {
	if settings == nil {
		return &Settings{}
	}
	out, err := CloneSettings(settings)
	if err != nil {
		return &Settings{HasAPIKey: strings.TrimSpace(settings.APITKey) != ""}
	}
	out.HasAPIKey = strings.TrimSpace(settings.APITKey) != ""
	out.HasNinjaAPIKey = strings.TrimSpace(settings.NinjaAPIKey) != ""
	out.APITKey = ""
	out.NinjaAPIKey = ""
	return out
}

// SaveWindowDimensions saves only window dimensions without full settings reload
// This is a lightweight operation for use during window resize
func (sm *SettingsManager) SaveWindowDimensions(width, height int) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// Read existing file to preserve all other settings.
	existingData, err := os.ReadFile(sm.configFile)
	if err != nil {
		// If file doesn't exist, create it with current settings (including window dimensions).
		if os.IsNotExist(err) {
			log.Printf("Config file doesn't exist, creating with window dimensions: %dx%d", width, height)
			base := sm.settings
			if base == nil {
				base = getDefaultSettings()
			}
			settingsToSave := *base
			settingsToSave.WindowWidth = width
			settingsToSave.WindowHeight = height
			settingsToSave.EODBackfillTime = normalizeArchiveTaskTime(settingsToSave.EODBackfillTime)
			settingsToSave.ArchiveTaskTime = normalizeArchiveTaskTime(settingsToSave.ArchiveTaskTime)
			// There is no file on disk yet, so keys held only from the
			// environment or before setup must not be written into it.
			settingsToSave.APITKey = ""
			settingsToSave.NinjaAPIKey = ""

			configDir := filepath.Dir(sm.configFile)
			if err := os.MkdirAll(configDir, 0755); err != nil {
				return fmt.Errorf("failed to create config directory: %w", err)
			}
			data, err := yaml.Marshal(&settingsToSave)
			if err != nil {
				return fmt.Errorf("failed to marshal settings: %w", err)
			}
			if err := writeFileAtomic(sm.configFile, data, 0600); err != nil {
				return fmt.Errorf("failed to write config file: %w", err)
			}
			// Publish a fresh copy after the write succeeds; readers holding the
			// old pointer must never observe an in-place mutation. Keep the
			// in-memory keys even though they were not persisted.
			published := settingsToSave
			published.APITKey = base.APITKey
			published.NinjaAPIKey = base.NinjaAPIKey
			sm.settings = &published
			log.Printf("Window dimensions saved to new config file: %dx%d", width, height)
			return nil
		}
		return fmt.Errorf("failed to read config file: %w", err)
	}

	// Parse existing settings over the defaults, so a file that predates a key
	// keeps that key's default instead of writing a zero back to disk.
	existingSettings := *getDefaultSettings()
	if err := yaml.Unmarshal(existingData, &existingSettings); err != nil {
		return fmt.Errorf("failed to parse config file: %w", err)
	}
	existingSettings.WindowWidth = width
	existingSettings.WindowHeight = height
	existingSettings.EODBackfillTime = normalizeArchiveTaskTime(existingSettings.EODBackfillTime)
	existingSettings.ArchiveTaskTime = normalizeArchiveTaskTime(existingSettings.ArchiveTaskTime)

	data, err := yaml.Marshal(&existingSettings)
	if err != nil {
		return fmt.Errorf("failed to marshal settings: %w", err)
	}
	if err := writeFileAtomic(sm.configFile, data, 0600); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}
	if sm.settings != nil {
		next := *sm.settings
		next.WindowWidth = width
		next.WindowHeight = height
		sm.settings = &next
	}
	log.Printf("Window dimensions saved: %dx%d", width, height)
	return nil
}

// GetDefaultSettings returns default settings (exported for use in app.go)
func GetDefaultSettings() *Settings {
	return getDefaultSettings()
}

// getDefaultSettings returns default settings
func getDefaultSettings() *Settings {
	return &Settings{
		APITKey:                     "", // Loaded from environment variable
		APISubscriptionTiers:        []string{"classic"},
		CollectAllEndpoints:         true, // Default to collecting all available data
		DataDirectory:               "Tickers",
		EnableDebug:                 false,
		EnableLogging:               true,
		HideConsole:                 true,
		UseMarketTime:               false, // Default to local time
		Use24HourTime:               true,  // Default to 24-hour chart times
		CloseAfterMarketClose:       false,
		StartBeforeMarketOpen:       false,
		HiddenPlots:                 []string{}, // No plots hidden by default
		ShowDialogWarnings:          true,
		CrosshairColor:              "808080",
		CrosshairTextSize:           12,
		CrosshairTextPlacement:      "top_center",
		CrosshairBackgroundOpacity:  180,
		CrosshairAxisMarkersEnabled: true,
		CrosshairAxisMarkerSide:     "right",
		AlertDisplayTimeoutMs:       60000,
		PriceColor:                  "ffffff",
		LegendOpacity:               100,
		LegendFontColor:             "ffffff",
		LegendFontSize:              12,
		LegendBackgroundTransparent: true,
		LegendBackgroundColor:       "000000",
		PriceAxisLocation:           "left",
		ChartZoomFilterPercent:      1.0, // Default 1% of current spot price
		AutoFollowBufferPx:          16,  // Default 16px after the latest bar
		Alerts:                      []interface{}{},
		ProfileSettings: map[string]interface{}{
			"center_x":             0.5,
			"bar_width_percent":    22.0,
			"profile_x_percent":    62.0,
			"bar_direction":        "both",
			"show_priors":          true,
			"show_reference_lines": true,
			"enabled":              false,
		},
		ProfileSampleSeconds:               5,
		EODBackfillEnabled:                 true,
		EODBackfillTime:                    "17:15",
		IntradayBackfillEnabled:            true,
		IntradayBackfillIntervalMinutes:    30,
		IntradayFillMaxRequestsPerCategory: 8,
		IntradayFillMinGapSeconds:          45,
		ArchiveTaskEnabled:                 false,
		ArchiveTaskTime:                    "17:15",
		EODMaxLadderMB:                     200,
		DataRetentionDays:                  0,
		MinFreeGB:                          DefaultMinFreeGB, // free-space floor is opt-in; 0 disables it
		AssumedLimitPerMin:                 DefaultAssumedLimitPerMin,
		MaxSampleAgeSeconds:                DefaultMaxSampleAgeSeconds,
		Classic: map[string]interface{}{
			"colors": map[string]interface{}{
				"zero_gamma":                     "fcb103",
				"pos_gamma":                      "00ff00",
				"neg_gamma":                      "ff0000",
				"major_pos_oi":                   "00942a",
				"major_neg_oi":                   "b10000",
				"classic_zero_majors_zero_gamma": "fcb103",
				"classic_one_majors_zero_gamma":  "fcb103",
				"classic_full_majors_zero_gamma": "fcb103",
			},
			"symbols": map[string]interface{}{},
		},
		State: map[string]interface{}{
			"colors": map[string]interface{}{
				"long_gamma":                 "00ffff",
				"short_gamma":                "ae4ad5",
				"major_positive":             "00ff00",
				"major_negative":             "ff0000",
				"state_zero_majors_mpos_vol": "00ff80",
				"state_zero_majors_mneg_vol": "ff0080",
				"state_one_majors_mpos_vol":  "00ffa0",
				"state_one_majors_mneg_vol":  "00ffa0",
				"state_full_majors_mpos_vol": "00ffc0",
				"state_full_majors_mneg_vol": "ff00c0",
			},
			"symbols": map[string]interface{}{},
		},
		Orderflow: map[string]interface{}{
			"colors": map[string]interface{}{
				"delta":                        "00ffff",
				"volume":                       "808080",
				"orderflow_zero_majors_delta":  "00ff80",
				"orderflow_zero_majors_volume": "808080",
				"orderflow_one_majors_delta":   "00ffa0",
				"orderflow_one_majors_volume":  "808080",
				"orderflow_full_majors_delta":  "00ffc0",
				"orderflow_full_majors_volume": "808080",
			},
			"symbols": map[string]interface{}{},
		},
		Charts:         []interface{}{},
		Tickers:        []interface{}{},
		TickerConfigs:  make(map[string]TickerConfig),
		ChartColorsOff: []string{},
		ChartColors: map[string]string{
			"spot":              "#4CAF50",
			"zero_gamma":        "#FF9800",
			"major_pos_vol":     "#2196F3",
			"major_neg_vol":     "#F44336",
			"net":               "#00FFFF",
			"major_long_gamma":  "#9C27B0",
			"major_short_gamma": "#00BCD4",
			"major_positive":    "#8BC34A",
			"major_negative":    "#FF5722",
			"major_pos_oi":      "#3F51B5",
			"major_neg_oi":      "#E91E63",
		},
	}
}
