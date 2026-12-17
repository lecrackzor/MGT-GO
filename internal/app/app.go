package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"gopkg.in/yaml.v3"

	"market-terminal/internal/api"
	"market-terminal/internal/backfill"
	"market-terminal/internal/charts"
	"market-terminal/internal/config"
	"market-terminal/internal/coordinator"
	"market-terminal/internal/database"
	"market-terminal/internal/scheduler"
	"market-terminal/internal/utils"
)

// App struct represents the main application
type App struct {
	ctx                context.Context
	bgCtx              context.Context
	bgCancel           context.CancelFunc
	bgWG               sync.WaitGroup
	bgLock             sync.Mutex
	bgStop             bool
	appRef             interface{} // Reference to Wails application (set via SetApp)
	settingsManager    *config.SettingsManager
	dataWriter         *database.DataWriter
	dataLoader         *database.DataLoader
	apiClient          *api.Client
	querySystem        *api.QuerySystem
	scheduler          *scheduler.UnifiedAdaptiveScheduler
	perTickerScheduler *scheduler.PerTickerScheduler
	coordinator        *coordinator.DataCollectionCoordinator
	backfillManager    *backfill.Manager
	recoveryController *recoveryController
	recoveryLock       sync.Mutex
	chartTracker       *charts.ChartTracker
	enabledTickers     []string // live-polled tickers (scheduler + coordinator)
	collectionTickers  []string // all collection-enabled tickers, incl. archive-only
	shuttingDown       bool
	shutdownLock       sync.RWMutex
	// settingsMu serializes full-settings mutations so two windows cannot
	// interleave a read-modify-write and lose each other's fields.
	settingsMu         sync.Mutex
	debugPrint         func(string, string)
	chartWindows       map[string]*application.WebviewWindow // Track open chart windows
	chartWindowDates   map[string]string                     // Date shown by each chart window
	chartWindowLive    map[string]bool                       // Chart window follows the session date
	profileWindows     map[string]*application.WebviewWindow // Profile-only windows, separate from charts
	profileWindowDates map[string]string                     // Date shown by each profile window
	profileWindowLive  map[string]bool                       // Profile window follows the session date
	chartWindowsLock   sync.RWMutex
	windowOpenLock     sync.Mutex // serializes window open check-create-store sequences
	logWindow          *application.WebviewWindow
	logWindowLock      sync.Mutex
	settingsWindow     *application.WebviewWindow // Dedicated settings window
	settingsWindowLock sync.Mutex
	mainWindow         *application.WebviewWindow // Main application window
	windowSizeTimer    *time.Timer
	windowSizeLock     sync.Mutex

	// The scheduled start task only needs rewriting when the setting flips.
	// Remembering the last applied value keeps a normal settings save from
	// shelling out to schtasks, which would delay the window closing.
	autoStartLock    sync.Mutex
	autoStartKnown   bool
	autoStartEnabled bool
	autoStartOffset  int

	// Same for the scheduled headless archive task: skip schtasks unless the
	// enabled flag or the run time actually changed.
	archiveTaskLock    sync.Mutex
	archiveTaskKnown   bool
	archiveTaskEnabled bool
	archiveTaskTime    string
	archiveTaskOffset  int

	// Tracks last logged market-open state so the 1s frontend poll
	// only produces a log line on state changes
	lastLoggedMarketOpen *bool
	lastLoggedNextOpen   string
	marketOpenLogLock    sync.Mutex
	// Ingest log change tracking: cumulative reject counters must not emit a
	// new [INGEST] line every minute once any historical rejection exists.
	ingestLogLock   sync.Mutex
	ingestLogTotals [5]int64
	ingestLogKnown  bool

	// Ninja historical majors cache, keyed by ticker and date.
	majorsMu     sync.Mutex
	majorsCache  map[string]*majorsEntry
	majorsErr    map[string]error
	majorsStored map[string]string // sample+row fingerprint last stored per cache key
	// majorsFetch overrides the client call in tests; nil uses apiClient.
	majorsFetch func(ctx context.Context, apiKey, ticker string, start, end int64) ([]api.HistMajor, error)
}

// NewApp creates a new App instance
func NewApp() *App {
	// Initialize settings manager (uses default user config directory)
	settingsManager := config.NewSettingsManager("")

	// Load settings
	settings, err := settingsManager.LoadSettings()
	if err != nil {
		log.Printf("Warning: Failed to load settings: %v. Using defaults.", err)
		settings = config.GetDefaultSettings()
	}

	// Debug print function - uses file logger.
	// Only errors and system events are always logged; everything else
	// (hot-path scheduler/coordinator/writer chatter) requires EnableDebug.
	debugOn := func(category string) bool {
		if category == "error" || category == "system" || category == "backfill" {
			return true
		}
		// Read the live settings: a runtime EnableDebug change must not leave
		// the writer/loader/API gates on the startup value.
		current := settingsManager.GetSettings()
		return current != nil && current.EnableDebug
	}
	debugPrint := func(msg, category string) {
		if debugOn(category) {
			// Use file logger for all debug messages
			utils.Logf("[%s] %s", category, msg)
		}
	}

	// Get enabled tickers from settings. Live tickers drive the scheduler and
	// coordinator; the full set (incl. archive-only) is kept so a newly enabled
	// archive-only ticker can trigger an immediate backfill.
	enabledTickers := getLiveTickers(settings)
	collectionTickers := getEnabledTickers(settings)

	// MISSION CRITICAL: Log current time when App is created
	nowSystem := time.Now()
	nowMarket := utils.NowMarketTime()
	utils.Logf("[system] App created at - System: %s, Market (ET): %s",
		nowSystem.Format("2006-01-02 15:04:05 MST"),
		nowMarket.Format("2006-01-02 15:04:05 MST"))

	// Initialize database components
	dataWriter := database.NewDataWriter(settings, debugPrint)
	dataWriter.SetDebugGate(debugOn)
	dataLoader := database.NewDataLoader(settings, debugPrint)
	dataLoader.SetDebugGate(debugOn)

	// Initialize API client and query planner
	apiClient := api.NewClient(settings.APITKey, debugPrint)
	apiClient.SetDebugGate(debugOn)
	querySystem := api.NewQuerySystem(settings, apiClient)

	// Initialize scheduler (interval policy + rate limiter; loops are per-ticker)
	adaptiveScheduler := scheduler.NewUnifiedAdaptiveScheduler(settings)
	adaptiveScheduler.SetEnabledTickers(enabledTickers)
	// Log what the limiter believes alongside the request rate, so an unknown
	// limit is visible in the session log rather than implied by silence.
	apiClient.SetLimiterStatus(adaptiveScheduler.LimiterStatusLine)

	// Initialize chart tracker
	chartTracker := charts.NewChartTracker()

	// Create app instance first (will be fully initialized below)
	app := &App{
		settingsManager:    settingsManager,
		dataWriter:         dataWriter,
		dataLoader:         dataLoader,
		apiClient:          apiClient,
		querySystem:        querySystem,
		scheduler:          adaptiveScheduler,
		chartTracker:       chartTracker,
		enabledTickers:     enabledTickers,
		collectionTickers:  collectionTickers,
		debugPrint:         debugPrint,
		chartWindows:       make(map[string]*application.WebviewWindow),
		chartWindowDates:   make(map[string]string),
		chartWindowLive:    make(map[string]bool),
		profileWindows:     make(map[string]*application.WebviewWindow),
		profileWindowDates: make(map[string]string),
		profileWindowLive:  make(map[string]bool),
	}

	// Initialize data collection coordinator (with reference to app)
	getShuttingDown := func() bool {
		app.shutdownLock.RLock()
		defer app.shutdownLock.RUnlock()
		return app.shuttingDown
	}

	getOpenCharts := func() []interface{} {
		// Get displayed tickers from chart tracker
		displayedTickers := chartTracker.GetDisplayedTickers()
		// Convert to []interface{} for compatibility
		result := make([]interface{}, len(displayedTickers))
		for i, ticker := range displayedTickers {
			result[i] = ticker
		}
		return result
	}

	coordinator := coordinator.NewDataCollectionCoordinator(
		querySystem,
		dataWriter,
		adaptiveScheduler,
		enabledTickers,
		getShuttingDown,
		getOpenCharts,
		debugPrint,
	)
	coordinator.SetDebugGate(debugOn)
	app.coordinator = coordinator

	// After-hours collection is NOT allowed - only poll during market hours
	allowAfterHours := false

	// Initialize per-ticker scheduler (more idiomatic Go)
	perTickerScheduler := scheduler.NewPerTickerScheduler(
		adaptiveScheduler,
		getOpenCharts,
		func(ticker string) {
			if debugOn("scheduler") {
				debugPrint(fmt.Sprintf("onTickerReady called for: %s", ticker), "scheduler")
			}
			coordinator.ProcessTickerBatch([]string{ticker})
		},
		debugPrint,
		allowAfterHours,
	)
	perTickerScheduler.SetDebugGate(debugOn)
	perTickerScheduler.UpdateTickers(enabledTickers)
	app.perTickerScheduler = perTickerScheduler

	// Set per-ticker scheduler reference in coordinator for date rollover handling
	coordinator.SetPerTickerScheduler(perTickerScheduler)

	// Recovery passes. They read the same settings object the rest of the app
	// uses, so a tier change or a new ticker applies without a restart.
	app.backfillManager = backfill.New(apiClient, dataWriter, settingsManager.GetSettings, debugPrint)
	// The archive, intraday and catch-up passes fill the historical major
	// levels for the rows they recover. The feed forgets old sessions, so this
	// is what keeps a day that was only ever recovered (never charted) from
	// losing them.
	app.backfillManager.SetMajorLevelStore(func(ctx context.Context, ticker string, date time.Time) (backfill.MajorsResult, error) {
		return app.syncMajorLevels(ctx, ticker, date)
	})

	return app
}

// getEnabledTickers extracts enabled tickers from settings
// Returns empty array if no tickers are enabled (doesn't crash)
func getEnabledTickers(settings *config.Settings) []string {
	// Parse from ticker_configs if available
	if settings != nil && len(settings.TickerConfigs) > 0 {
		enabled := config.GetEnabledTickers(settings.TickerConfigs)
		if len(enabled) > 0 {
			return enabled
		}
	}

	// Return empty array if no tickers enabled (don't use fallback - let user configure)
	return []string{}
}

// getLiveTickers extracts the tickers that are polled live: collection-enabled
// and not archive-only. Archive-only tickers are recovered from the EOD archive
// instead of being polled intraday, so they must not reach the scheduler.
func getLiveTickers(settings *config.Settings) []string {
	if settings != nil && len(settings.TickerConfigs) > 0 {
		return config.GetLiveTickers(settings.TickerConfigs)
	}
	return []string{}
}

// ServiceStartup is called when the app starts (implements ServiceStartup interface)
func (a *App) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	a.ctx = ctx
	a.bgCtx, a.bgCancel = context.WithCancel(ctx)

	// MISSION CRITICAL: Log current time immediately on startup
	nowSystem := time.Now()
	nowMarket := utils.NowMarketTime()
	isMarketOpen := utils.IsMarketOpen()
	marketOpenET, marketCloseET := utils.MarketOpenCloseTimes(nowMarket)

	log.Printf("=== SYSTEM TIME ON STARTUP ===")
	log.Printf("[TIME] System local time: %s (%s)",
		nowSystem.Format("2006-01-02 15:04:05 MST"), nowSystem.Location().String())
	log.Printf("[TIME] Market time (ET): %s (%s)",
		nowMarket.Format("2006-01-02 15:04:05 MST"), nowMarket.Location().String())
	log.Printf("[TIME] Time difference: %s",
		nowSystem.Sub(nowMarket.In(nowSystem.Location())).String())
	log.Printf("[TIME] Market is open: %v", isMarketOpen)
	log.Printf("[TIME] Market hours today: %s - %s ET",
		marketOpenET.Format("15:04:05"), marketCloseET.Format("15:04:05"))

	utils.Logf("[system] === SYSTEM TIME ON STARTUP ===")
	utils.Logf("[system] System local time: %s (%s)",
		nowSystem.Format("2006-01-02 15:04:05 MST"), nowSystem.Location().String())
	utils.Logf("[system] Market time (ET): %s (%s)",
		nowMarket.Format("2006-01-02 15:04:05 MST"), nowMarket.Location().String())
	utils.Logf("[system] Time difference: %s",
		nowSystem.Sub(nowMarket.In(nowSystem.Location())).String())
	utils.Logf("[system] Market is open: %v", isMarketOpen)
	utils.Logf("[system] Market hours today: %s - %s ET",
		marketOpenET.Format("15:04:05"), marketCloseET.Format("15:04:05"))

	utils.Logf("ServiceStartup called - window should be visible now")
	a.debugPrint("Market Terminal Gexbot (Go/Wails) starting up...", "system")

	// Create today's data directory (like Python version does)
	settings := a.settingsManager.GetSettings()
	dataDir := settings.DataDirectory
	if dataDir == "" {
		dataDir = "Tickers"
	}

	dataDirPath := database.MarketDataDir(dataDir, utils.GetMarketDate())

	// A relative data directory is pinned to the executable, so a copy started
	// from a build folder finds no day folders and opens an empty window.
	if hint := database.MissingDataHint(dataDir); hint != "" {
		utils.Logf("WARNING: %s", hint)
		a.debugPrint(hint, "system")
	}

	// Create directory if it doesn't exist
	if err := os.MkdirAll(dataDirPath, 0755); err != nil {
		utils.Logf("WARNING: Failed to create data directory %s: %v", dataDirPath, err)
	} else {
		utils.Logf("Data directory ready: %s", dataDirPath)
		a.debugPrint(fmt.Sprintf("Data directory: %s", dataDirPath), "system")
	}

	// Retention is off by default. When it is on, whole day folders older than
	// the window are removed before collection starts, and never today's.
	if settings.DataRetentionDays > 0 {
		removed, err := database.PruneOldDays(settings.DataDirectory, settings.DataRetentionDays, time.Now())
		if err != nil {
			utils.Logf("[system] Retention: %v", err)
		}
		if len(removed) > 0 {
			utils.Logf("[system] Retention: removed %d day folder(s) older than %d days", len(removed), settings.DataRetentionDays)
			a.debugPrint(fmt.Sprintf("Retention: removed %d day folder(s)", len(removed)), "system")
		}
	}

	// Start per-ticker scheduler to begin data collection (non-blocking).
	// Track it in bgWG so shutdown cannot close the writer while the delayed
	// starter is still bringing up the scheduler or major sync.
	startupCtx := a.bgCtx
	if startupCtx == nil {
		startupCtx = context.Background()
	}
	if a.addBackground() {
		go func() {
			defer a.bgWG.Done()
			// Small delay to ensure window is fully initialized.
			timer := time.NewTimer(500 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-startupCtx.Done():
				return
			case <-timer.C:
			}
			if startupCtx.Err() != nil {
				return
			}
			if a.perTickerScheduler != nil {
				// Check if scheduler is already running
				if a.perTickerScheduler.IsRunning() {
					utils.Logf("Per-ticker scheduler already running")
					return
				}

				a.perTickerScheduler.Start()
				a.debugPrint("Per-ticker scheduler started", "system")
				utils.Logf("Per-ticker scheduler started - data collection should begin")

				// Verify it's actually running
				if a.perTickerScheduler.IsRunning() {
					utils.Logf("✓ Per-ticker scheduler confirmed running with %d active tickers", a.perTickerScheduler.GetActiveTickerCount())
				} else {
					utils.Logf("✗ WARNING: Per-ticker scheduler Start() called but IsRunning() returns false")
				}

				// Start date rollover monitor
				if a.coordinator != nil {
					a.coordinator.StartDateRolloverMonitor()
					utils.Logf("Date rollover monitor started")
				}

				// Keep the historical major gamma levels for live tickers even
				// when no chart of them is open.
				a.startMajorLevelsSync(a.bgCtx)
				utils.Logf("Major level sync started")

				// Check API key
				apiKey := settings.APITKey
				if apiKey == "" {
					utils.Logf("WARNING: API key not configured. Set GEXBOT_API_KEY environment variable or configure in settings.")
					a.debugPrint("API key not configured - data collection will fail", "error")
				} else {
					utils.Logf("API key configured")
					utils.Logf("Enabled tickers: %v (count: %d)", a.enabledTickers, len(a.enabledTickers))
					utils.Logf("Subscription tiers: %v", settings.APISubscriptionTiers)
				}
			} else {
				utils.Logf("WARNING: perTickerScheduler is nil")
			}
		}()
	}

	// Create main window now that backend is fully initialized and Wails runtime is ready
	utils.Logf("Creating main window - backend is ready, bindings will be available")

	// Use saved window dimensions or defaults
	windowWidth := 900
	windowHeight := 900
	currentSettings := a.settingsManager.GetSettings()
	if currentSettings != nil {
		// Use saved dimensions if they're valid (>= minimum size)
		// If saved dimensions are 0 or invalid, use defaults
		if currentSettings.WindowWidth >= 600 {
			windowWidth = currentSettings.WindowWidth
			utils.Logf("Using saved window width: %d", windowWidth)
		} else {
			utils.Logf("Saved window width (%d) is invalid, using default: %d", currentSettings.WindowWidth, windowWidth)
		}
		if currentSettings.WindowHeight >= 400 {
			windowHeight = currentSettings.WindowHeight
			utils.Logf("Using saved window height: %d", windowHeight)
		} else {
			utils.Logf("Saved window height (%d) is invalid, using default: %d", currentSettings.WindowHeight, windowHeight)
		}
		utils.Logf("Window dimensions: %dx%d (saved: %dx%d)", windowWidth, windowHeight, currentSettings.WindowWidth, currentSettings.WindowHeight)
	} else {
		utils.Logf("Window dimensions: Using defaults %dx%d (settings not loaded)", windowWidth, windowHeight)
	}

	windowWidth, windowHeight = clampToWorkArea(a.appRef, windowWidth, windowHeight, 600, 400)

	mainWindow := createWindowFromApp(a.appRef, application.WebviewWindowOptions{
		Title:            "Market Terminal Gexbot",
		Width:            windowWidth,
		Height:           windowHeight,
		MinWidth:         600,
		MinHeight:        400,
		InitialPosition:  application.WindowCentered,
		URL:              "/index.html", // Use embedded filesystem
		BackgroundColour: application.NewRGB(30, 30, 30),
	})

	if mainWindow == nil {
		utils.Logf("ERROR: Main window creation failed")
		a.debugPrint("Failed to create main window", "error")
		// Continue anyway - user might see error in logs
	} else {
		a.mainWindow = mainWindow
		a.watchMainWindow(mainWindow)
		utils.Logf("Main window created successfully - frontend will load with bindings ready")
		a.debugPrint("Main window created - backend ready", "system")
		// Note: Frontend will initialize automatically since window is created after backend is ready
		// The frontend has a timeout fallback that will trigger initialization
	}

	a.syncAutoStart(a.settingsManager.GetSettings())
	a.syncArchiveTask(a.settingsManager.GetSettings())
	a.watchMarketClose()
	a.watchBackfill()

	utils.Logf("ServiceStartup completed successfully")
	return nil
}

// ServiceShutdown is called when the app shuts down (implements ServiceShutdown interface)
func (a *App) ServiceShutdown() error {
	a.debugPrint("Shutting down...", "system")

	// Set shutting down flag and stop background recovery loops before the
	// writer/API handles are closed. Wails cancels its context first, but the
	// loops must actually finish before Close.
	a.shutdownLock.Lock()
	a.shuttingDown = true
	a.shutdownLock.Unlock()
	a.bgLock.Lock()
	a.bgStop = true
	if a.bgCancel != nil {
		a.bgCancel()
	}
	a.bgLock.Unlock()
	a.bgWG.Wait()

	// Close chart windows without holding the map lock across Close(),
	// because the close callback also updates the map.
	a.chartWindowsLock.Lock()
	chartWindowCount := len(a.chartWindows)
	toClose := make(map[string]*application.WebviewWindow, chartWindowCount)
	for ticker, window := range a.chartWindows {
		toClose[ticker] = window
	}
	a.chartWindows = make(map[string]*application.WebviewWindow)
	a.chartWindowDates = make(map[string]string)
	a.chartWindowLive = make(map[string]bool)
	a.chartWindowsLock.Unlock()
	for ticker, window := range toClose {
		a.unregisterChartTicker(ticker)
		if window != nil {
			a.debugPrint(fmt.Sprintf("ServiceShutdown: Closing chart window for %s", ticker), "system")
			window.Close()
		}
	}
	if chartWindowCount > 0 {
		a.debugPrint(fmt.Sprintf("ServiceShutdown: Closed %d chart window(s)", chartWindowCount), "system")
	}
	a.closeLogWindow()
	a.closeSettingsWindow()
	a.closeProfileWindows()

	// Stop date rollover monitor
	if a.coordinator != nil {
		// Cancel in-flight batches first so a slow API retry does not hold quit.
		a.coordinator.Stop()
		a.coordinator.StopDateRolloverMonitor()
		a.debugPrint("Date rollover monitor stopped", "system")
	}

	// Stop per-ticker scheduler
	if a.perTickerScheduler != nil {
		a.perTickerScheduler.Stop()
		a.perTickerScheduler.Wait()
	}

	// Close database connections (this will flush pending writes and checkpoint WAL files)
	// This ensures .db-wal and .db-shm files are cleaned up on shutdown.
	// Close the reader pool first: a read-only handle still holding a WAL read
	// mark makes the writer's TRUNCATE checkpoint return busy, leaving committed
	// rows stranded in a .db-wal that immutable audit tools cannot see.
	a.debugPrint("ServiceShutdown: Closing database connections and flushing pending writes", "system")
	if a.dataLoader != nil {
		if err := a.dataLoader.Close(); err != nil {
			a.debugPrint(fmt.Sprintf("ServiceShutdown: Warning - error closing data loader: %v", err), "error")
		} else {
			a.debugPrint("ServiceShutdown: Data loader closed successfully", "system")
		}
	}
	if a.dataWriter != nil {
		if err := a.dataWriter.Close(); err != nil {
			a.debugPrint(fmt.Sprintf("ServiceShutdown: Warning - error closing data writer: %v", err), "error")
		} else {
			a.debugPrint("ServiceShutdown: Data writer closed successfully", "system")
		}
	}
	a.debugPrint("ServiceShutdown: Database cleanup completed", "system")

	// Close API client
	if a.apiClient != nil {
		a.apiClient.Close()
	}
	// The clean shutdown succeeded; drop the session marker so a later
	// scheduled launch does not mistake this exit for a crash.
	utils.ClearSession()

	return nil
}

// Version is the application version. It is "dev" in a plain `go build` and is
// replaced at build time with the release tag:
//
//	go build -ldflags "-X market-terminal/internal/app.Version=$(git describe --tags --dirty)"
//
// so the displayed version and the tag cannot drift apart.
var Version = "dev"

// GetVersion returns the application version.
func (a *App) GetVersion() string {
	return Version
}

// FocusMainWindow brings the main window to the foreground.
// Used when a second app instance is launched (single-instance guard).
func (a *App) FocusMainWindow() {
	if a.mainWindow != nil {
		a.mainWindow.Restore()
		a.mainWindow.Focus()
	}
}

// SaveWindowSize saves the current window dimensions to settings
// Uses lightweight SaveWindowDimensions to avoid full settings reload
func (a *App) SaveWindowSize(width, height int) error {
	if width < 600 || height < 400 {
		return nil // Don't save invalid sizes
	}
	// Serialize with full settings saves; otherwise a stale clone overwrites
	// the new dimensions (or this update overwrites newer fields).
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	current := a.settingsManager.GetSettings()
	if current != nil && current.WindowWidth == width && current.WindowHeight == height {
		return nil
	}

	if err := a.settingsManager.SaveWindowDimensions(width, height); err != nil {
		a.debugPrint(fmt.Sprintf("Failed to save window size: %v", err), "error")
		return err
	}

	return nil
}

// CheckFirstRun checks if this is the first run (no API key configured)
func (a *App) CheckFirstRun() bool {
	// LoadSettings merges the environment key and performs the old-settings
	// migration, so a missing config file is not by itself a first run: an
	// environment-only deployment must not be pushed through the wizard.
	settings, err := a.settingsManager.LoadSettings()
	if err != nil {
		log.Printf("CheckFirstRun: Failed to load settings: %v", err)
		return true // Assume first run if we can't load
	}

	apiKey := settings.APITKey
	if apiKey == "" {
		log.Printf("CheckFirstRun: no API key in settings or environment")
	}

	// Show wizard if API key is missing, regardless of tiers
	// This ensures users can always set their API key even if tiers were previously configured
	return apiKey == ""
}

// CompleteSetup completes the first-time setup
// apiKey: API key (will be set as environment variable or in config)
// subscriptionTiers: List of subscription tiers (e.g., ["classic", "state"])
// initialTickers: List of initial tickers to enable
func (a *App) CompleteSetup(apiKey string, subscriptionTiers []string, initialTickers []string) error {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	settings, err := config.CloneSettings(a.settingsManager.GetSettings())
	if err != nil {
		return err
	}

	// Update API key (prefer environment variable, but allow config for now)
	if apiKey != "" {
		settings.APITKey = apiKey
		a.debugPrint(fmt.Sprintf("CompleteSetup: Setting API key in settings (length: %d)", len(apiKey)), "app")
		a.debugPrint("API key saved to config. For production, set GEXBOT_API_KEY environment variable.", "app")
	} else {
		log.Printf("ERROR: CompleteSetup called with empty API key!")
		return fmt.Errorf("API key cannot be empty")
	}

	// Update subscription tiers
	if len(subscriptionTiers) > 0 {
		settings.APISubscriptionTiers = subscriptionTiers
	} else {
		// Default to classic if none selected
		settings.APISubscriptionTiers = []string{"classic"}
	}

	// Initialize ticker configs if needed
	if settings.TickerConfigs == nil {
		settings.TickerConfigs = make(map[string]config.TickerConfig)
	}

	// Enable initial tickers
	defaultTickers := []string{"SPX", "ES_SPX", "SPY", "QQQ", "NDX", "NQ_NDX", "IWM", "VIX"}
	tickersToEnable := initialTickers
	if len(tickersToEnable) == 0 {
		tickersToEnable = defaultTickers
	}

	for _, ticker := range tickersToEnable {
		if _, exists := settings.TickerConfigs[ticker]; !exists {
			refreshRate := 5000
			settings.TickerConfigs[ticker] = config.TickerConfig{
				Display:           true,
				CollectionEnabled: true,
				Priority:          "medium",
				RefreshRateMs:     &refreshRate,
			}
		} else {
			// Update existing config
			tickerConfig := settings.TickerConfigs[ticker]
			tickerConfig.Display = true
			tickerConfig.CollectionEnabled = true
			settings.TickerConfigs[ticker] = tickerConfig
		}
	}

	a.debugPrint(fmt.Sprintf("CompleteSetup: About to save - API key length: %d", len(settings.APITKey)), "app")
	if settings.APITKey == "" {
		log.Printf("ERROR: CompleteSetup: settings.APITKey is empty before save!")
		return fmt.Errorf("API key is empty in settings before save")
	}

	// Save settings - for first-time setup, we need to save the API key
	// Use SaveSettingsWithOptions to save the API key during setup
	a.debugPrint(fmt.Sprintf("CompleteSetup: Saving settings with API key (length: %d)", len(settings.APITKey)), "app")
	if err := a.settingsManager.SaveSettingsWithOptions(settings, true); err != nil {
		log.Printf("ERROR: Failed to save settings: %v", err)
		return fmt.Errorf("failed to save settings: %w", err)
	}

	a.debugPrint(fmt.Sprintf("CompleteSetup: Settings saved to %s (tiers: %v)", a.settingsManager.GetConfigPath(), subscriptionTiers), "app")

	// Verify the file was written correctly - read it back and check API key
	configPath := a.settingsManager.GetConfigPath()
	if verifyData, err := os.ReadFile(configPath); err == nil {
		var verifySettings config.Settings
		if err := yaml.Unmarshal(verifyData, &verifySettings); err == nil {
			if verifySettings.APITKey == "" {
				log.Printf("ERROR: CompleteSetup: API key verification failed - file contains empty API key!")
				return fmt.Errorf("API key was not saved to file - verification failed")
			} else if verifySettings.APITKey != apiKey {
				log.Printf("ERROR: CompleteSetup: API key mismatch! Expected length %d, got length %d", len(apiKey), len(verifySettings.APITKey))
				return fmt.Errorf("API key mismatch in saved file")
			} else {
				a.debugPrint(fmt.Sprintf("CompleteSetup: Verified API key in saved file (length: %d)", len(verifySettings.APITKey)), "app")
			}
		} else {
			log.Printf("ERROR: CompleteSetup: Failed to parse saved file for verification: %v", err)
			return fmt.Errorf("failed to verify saved settings: %w", err)
		}
	} else {
		log.Printf("ERROR: CompleteSetup: Failed to read saved file for verification: %v", err)
		return fmt.Errorf("failed to verify saved file exists: %w", err)
	}

	// Reload settings to ensure consistency
	reloadedSettings, err := a.settingsManager.LoadSettings()
	if err != nil {
		log.Printf("WARNING: Failed to reload settings: %v", err)
		// Continue with current settings, but ensure API key is set
		reloadedSettings = settings
		if apiKey != "" {
			reloadedSettings.APITKey = apiKey
			a.debugPrint("CompleteSetup: Restored API key in settings after reload failure", "app")
		}
	} else {
		// Ensure API key is set in reloaded settings (it should be from file now)
		if reloadedSettings.APITKey == "" {
			log.Printf("WARNING: API key was lost during reload - restoring it")
			reloadedSettings.APITKey = apiKey
			// Save again to ensure it persists
			if err := a.settingsManager.SaveSettingsWithOptions(reloadedSettings, true); err != nil {
				log.Printf("ERROR: Failed to re-save API key after reload: %v", err)
			} else {
				a.debugPrint("CompleteSetup: Re-saved API key after reload", "app")
			}
		} else if reloadedSettings.APITKey != apiKey {
			log.Printf("WARNING: API key mismatch after reload - expected length %d, got length %d", len(apiKey), len(reloadedSettings.APITKey))
			reloadedSettings.APITKey = apiKey
			// Save again to ensure correct key persists
			if err := a.settingsManager.SaveSettingsWithOptions(reloadedSettings, true); err != nil {
				log.Printf("ERROR: Failed to re-save correct API key: %v", err)
			}
		}
		a.debugPrint(fmt.Sprintf("CompleteSetup: Settings reloaded - API key length: %d, tiers: %v", len(reloadedSettings.APITKey), reloadedSettings.APISubscriptionTiers), "app")
	}
	a.settingsManager.SetSettings(reloadedSettings)
	a.applyRuntimeSettings(reloadedSettings)

	// Update enabled tickers (live poll set and the full collection set)
	a.enabledTickers = getLiveTickers(reloadedSettings)
	a.collectionTickers = getEnabledTickers(reloadedSettings)
	if a.scheduler != nil {
		a.scheduler.SetEnabledTickers(a.enabledTickers)
	}
	if a.perTickerScheduler != nil {
		a.perTickerScheduler.UpdateTickers(a.enabledTickers)
	}
	if a.coordinator != nil {
		a.coordinator.UpdateEnabledTickers(a.enabledTickers)
	}

	// The startup CatchUp may have run before the wizard created the ticker
	// list and armed its 15-minute throttle. Kick off recovery for the newly
	// enabled tickers now, like a normal settings save does.
	if a.backfillManager != nil && len(a.collectionTickers) > 0 {
		if a.addBackground() {
			go func() {
				defer a.bgWG.Done()
				a.backfillAfterEnable()
			}()
		}
	}

	a.debugPrint("First-time setup completed", "system")
	return nil
}

// ErrInvalidProfileLayers marks a client-supplied layer set that is incomplete
// or empty, so the HTTP layer can answer 400 instead of reporting a save error.
var ErrInvalidProfileLayers = errors.New("invalid profile layers")

// UpdateProfileLayers saves which ladders chart-data mode should collect.
func (a *App) UpdateProfileLayers(layers map[string]bool) error {
	if len(layers) == 0 {
		return fmt.Errorf("%w: profile layers are required", ErrInvalidProfileLayers)
	}
	for _, id := range config.ProfileLayerIDs {
		if _, ok := layers[id]; !ok {
			return fmt.Errorf("%w: missing profile layer %q", ErrInvalidProfileLayers, id)
		}
	}
	return a.mutateSettings(func(current *config.Settings) error {
		if current.ProfileSettings == nil {
			current.ProfileSettings = map[string]interface{}{}
		}
		raw := make(map[string]interface{}, len(config.ProfileLayerIDs))
		for _, id := range config.ProfileLayerIDs {
			raw[id] = layers[id]
		}
		current.ProfileSettings["layers"] = raw
		return nil
	})
}

// UpdateProfileLayout saves the side and on-chart placement fields.
func (a *App) UpdateProfileLayout(body map[string]interface{}) error {
	err := a.mutateSettings(func(current *config.Settings) error {
		if current.ProfileSettings == nil {
			current.ProfileSettings = map[string]interface{}{}
		}
		config.MergeProfileLayout(current.ProfileSettings, body)
		return nil
	})
	if err != nil {
		return err
	}
	if _, ok := body["side_width_percent"]; ok {
		a.resizeOpenProfiles()
	}
	return nil
}

// UpdateProfilePriors saves whether lookback dots are drawn.
func (a *App) UpdateProfilePriors(show bool) error {
	return a.mutateSettings(func(current *config.Settings) error {
		if current.ProfileSettings == nil {
			current.ProfileSettings = map[string]interface{}{}
		}
		current.ProfileSettings["show_priors"] = show
		return nil
	})
}

// GetSettings returns current settings for the webview.
// The API key is omitted. Internal callers use settingsManager.GetSettings.
func (a *App) GetSettings() *config.Settings {
	return config.RedactedSettings(a.settingsManager.GetSettings())
}

// DebugEnabled reports the current debug flag without cloning the whole
// settings tree. The chart-data route polls often, and RedactedSettings does a
// YAML marshal/unmarshal per call.
func (a *App) DebugEnabled() bool {
	if a.settingsManager == nil {
		return false
	}
	settings := a.settingsManager.GetSettings()
	return settings != nil && settings.EnableDebug
}

// SaveTickerOrder updates only the ticker display order. The main window used
// to send a full settings snapshot read before the Settings window saved; that
// stale copy overwrote the other window's fields. This touches one field from
// the current settings under the manager's save path.
func (a *App) SaveTickerOrder(order []string) error {
	return a.mutateSettings(func(current *config.Settings) error {
		current.TickerOrder = append([]string(nil), order...)
		return nil
	})
}

// SaveSettings saves settings
// Note: API key is preserved from existing settings (not overwritten by frontend)
func (a *App) SaveSettings(settings *config.Settings) error {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	return a.saveSettingsLocked(settings)
}

// mutateSettings applies one field change to a fresh clone while holding the
// save lock, so a concurrent full save cannot overwrite it.
func (a *App) mutateSettings(mutate func(*config.Settings) error) error {
	if a.settingsManager == nil {
		return fmt.Errorf("settings are not ready")
	}
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	current, err := config.CloneSettings(a.settingsManager.GetSettings())
	if err != nil {
		return err
	}
	if err := mutate(current); err != nil {
		return err
	}
	return a.saveSettingsLocked(current)
}

// saveSettingsLocked is SaveSettings with the save lock already held.
func (a *App) saveSettingsLocked(settings *config.Settings) error {
	a.debugPrint(fmt.Sprintf("SaveSettings called - saving to: %s", a.settingsManager.GetConfigPath()), "app")

	// Debug: Log incoming ticker configs
	a.debugPrint(fmt.Sprintf("SaveSettings: Received settings with %d ticker configs", len(settings.TickerConfigs)), "app")
	for ticker, config := range settings.TickerConfigs {
		refreshRateStr := "nil"
		if config.RefreshRateMs != nil {
			refreshRateStr = fmt.Sprintf("%d", *config.RefreshRateMs)
		}
		a.debugPrint(fmt.Sprintf("SaveSettings: Ticker %s - CollectionEnabled=%v, Display=%v, Priority=%v, RefreshRateMs=%v",
			ticker, config.CollectionEnabled, config.Display, config.Priority, refreshRateStr), "app")
	}

	// Preserve existing API key when frontend doesn't send one (e.g. user didn't change it)
	currentSettings := a.settingsManager.GetSettings()
	if settings.APITKey == "" && currentSettings.APITKey != "" {
		settings.APITKey = currentSettings.APITKey
		a.debugPrint(fmt.Sprintf("SaveSettings: Preserved existing API key (length: %d)", len(settings.APITKey)), "app")
	}
	if strings.TrimSpace(settings.NinjaAPIKey) == "" && strings.TrimSpace(currentSettings.NinjaAPIKey) != "" {
		settings.NinjaAPIKey = currentSettings.NinjaAPIKey
	}
	settings.NinjaAPIKey = strings.TrimSpace(settings.NinjaAPIKey)

	// A settings frontend that predates the backfill controls sends the whole
	// block unset (enabled=false + empty time). Preserve a configured block so a
	// normal save does not silently disable recovery.
	if !settings.EODBackfillEnabled && settings.EODBackfillTime == "" && currentSettings.EODBackfillEnabled {
		settings.EODBackfillEnabled = currentSettings.EODBackfillEnabled
		settings.EODBackfillTime = currentSettings.EODBackfillTime
		settings.EODMaxLadderMB = currentSettings.EODMaxLadderMB
	}

	// When user provided a new API key, persist it to file and use saveAPIKey=true so poller and all consumers get it
	saveAPIKey := settings.APITKey != "" && settings.APITKey != currentSettings.APITKey
	if saveAPIKey {
		a.debugPrint(fmt.Sprintf("SaveSettings: New API key provided (length: %d), will save to file and update runtime", len(settings.APITKey)), "app")
	}
	if err := a.settingsManager.SaveSettingsWithOptions(settings, saveAPIKey); err != nil {
		a.debugPrint(fmt.Sprintf("ERROR: SaveSettings failed: %v", err), "error")
		return err
	}

	a.debugPrint("Settings saved successfully", "app")

	// Reload settings to ensure consistency. A reload failure does not undo the
	// save: use the saved snapshot as canonical so runtime components and the
	// ticker lists do not stay on pre-save values until restart.
	reloadedSettings, err := a.settingsManager.LoadSettings()
	if err != nil {
		a.debugPrint(fmt.Sprintf("WARNING: Failed to reload settings after save: %v", err), "error")
		// SaveSettingsWithOptions already published the normalized snapshot;
		// reuse it instead of rebuilding from the raw caller object, which would
		// bypass clock, tier, limit and ticker-key normalization.
		if published := a.settingsManager.GetSettings(); published != nil {
			reloadedSettings = published
		} else {
			saved := *settings
			if saved.IntradayFillMaxRequestsPerCategory <= 0 {
				saved.IntradayFillMaxRequestsPerCategory = 8
			}
			if saved.EODMaxLadderMB <= 0 {
				saved.EODMaxLadderMB = config.DefaultEODMaxLadderMB
			}
			saved.NinjaAPIKey = strings.TrimSpace(saved.NinjaAPIKey)
			reloadedSettings = &saved
		}
	}
	// Preserve API key in reloaded settings when it wasn't written to file (normal save)
	if reloadedSettings.APITKey == "" && settings.APITKey != "" {
		reloadedSettings.APITKey = settings.APITKey
		a.debugPrint(fmt.Sprintf("SaveSettings: Restored API key in reloaded settings (length: %d)", len(reloadedSettings.APITKey)), "app")
	}
	a.settingsManager.SetSettings(reloadedSettings)
	a.applyRuntimeSettings(reloadedSettings)
	a.debugPrint("SaveSettings: Updated runtime settings", "app")

	// Debug: Log reloaded ticker configs
	a.debugPrint(fmt.Sprintf("SaveSettings: Reloaded settings has %d ticker configs", len(reloadedSettings.TickerConfigs)), "app")
	for ticker, config := range reloadedSettings.TickerConfigs {
		refreshRateStr := "nil"
		if config.RefreshRateMs != nil {
			refreshRateStr = fmt.Sprintf("%d", *config.RefreshRateMs)
		}
		a.debugPrint(fmt.Sprintf("SaveSettings: Reloaded ticker %s - CollectionEnabled=%v, Display=%v, Priority=%v, RefreshRateMs=%v",
			ticker, config.CollectionEnabled, config.Display, config.Priority, refreshRateStr), "app")
	}

	// Update enabled tickers - always check if they changed (not just length).
	// Live tickers drive the scheduler; the full set detects a newly enabled
	// archive-only ticker so backfill can start immediately.
	newEnabledTickers := getLiveTickers(reloadedSettings)
	newCollectionTickers := getEnabledTickers(reloadedSettings)
	a.debugPrint(fmt.Sprintf("SaveSettings: live tickers %d: %v", len(newEnabledTickers), newEnabledTickers), "app")

	// Check if tickers actually changed (compare sets, not just length).
	oldTickersSet := make(map[string]bool, len(a.enabledTickers))
	for _, ticker := range a.enabledTickers {
		oldTickersSet[ticker] = true
	}
	addedTickers := make([]string, 0)
	for _, ticker := range newEnabledTickers {
		if !oldTickersSet[ticker] {
			addedTickers = append(addedTickers, ticker)
		}
	}
	tickersChanged := len(addedTickers) > 0 || len(newEnabledTickers) != len(a.enabledTickers)

	// Newly enabled for collection (live or archive-only) should kick off a
	// backfill so a weekend enable recovers the last session right away.
	addedCollection := make([]string, 0)
	oldCollectionSet := make(map[string]bool, len(a.collectionTickers))
	for _, ticker := range a.collectionTickers {
		oldCollectionSet[ticker] = true
	}
	for _, ticker := range newCollectionTickers {
		if !oldCollectionSet[ticker] {
			addedCollection = append(addedCollection, ticker)
		}
	}

	if tickersChanged {
		a.debugPrint(fmt.Sprintf("Enabled tickers changed: %v -> %v", a.enabledTickers, newEnabledTickers), "app")
		a.enabledTickers = newEnabledTickers
		if a.scheduler != nil {
			a.scheduler.SetEnabledTickers(newEnabledTickers)
		}
		if a.perTickerScheduler != nil {
			a.perTickerScheduler.UpdateTickers(newEnabledTickers)
			a.debugPrint(fmt.Sprintf("PerTickerScheduler: Updated to %d enabled tickers", len(newEnabledTickers)), "app")
		}
		// Also update the query planner via the coordinator
		if a.coordinator != nil {
			a.coordinator.UpdateEnabledTickers(newEnabledTickers)
			a.debugPrint(fmt.Sprintf("Coordinator: Updated enabled tickers to %d", len(newEnabledTickers)), "app")
		}
	} else {
		a.debugPrint(fmt.Sprintf("Enabled tickers unchanged: %v", newEnabledTickers), "app")
	}

	// A ticker enabled outside market hours has no collected rows and the
	// live poll is idle, so attempt archive recovery right away instead of
	// waiting for the next open or the next start. The ledger makes the
	// pass idempotent and the manager refuses to run two passes at once.
	a.collectionTickers = newCollectionTickers
	if len(addedCollection) > 0 && a.backfillManager != nil {
		a.debugPrint(fmt.Sprintf("Backfill: %d ticker(s) newly enabled, attempting archive recovery", len(addedCollection)), "backfill")
		if a.addBackground() {
			go func() {
				defer a.bgWG.Done()
				a.backfillAfterEnable()
			}()
		}
	}

	return nil
}

// GetEnabledTickers returns the list of enabled tickers
// Returns empty array if no tickers are enabled (doesn't crash)
// Always reads from current settings to ensure it reflects the latest state
func (a *App) GetEnabledTickers() []string {
	// Always read from current settings, not cached value
	// This ensures it reflects the latest state even if a.enabledTickers is stale
	settings := a.settingsManager.GetSettings()

	// Debug logging
	a.debugPrint(fmt.Sprintf("GetEnabledTickers: Settings has %d ticker configs", len(settings.TickerConfigs)), "app")
	for ticker, config := range settings.TickerConfigs {
		a.debugPrint(fmt.Sprintf("GetEnabledTickers: Ticker %s - CollectionEnabled=%v, Display=%v",
			ticker, config.CollectionEnabled, config.Display), "app")
	}

	enabled := getEnabledTickers(settings)
	a.debugPrint(fmt.Sprintf("GetEnabledTickers: Returning %d enabled tickers: %v", len(enabled), enabled), "app")

	return enabled
}
