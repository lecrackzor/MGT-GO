package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // Embed IANA timezone database for Windows compatibility

	"github.com/wailsapp/wails/v3/pkg/application"

	"market-terminal/internal/app"
	"market-terminal/internal/archiverun"
	"market-terminal/internal/config"
	"market-terminal/internal/platform"
	"market-terminal/internal/utils"
)

//go:embed all:frontend
var frontend embed.FS

func scheduledStartShouldExit(args []string) bool {
	return scheduledStartDecision(args, utils.NowMarketTime())
}

// scheduledRestartPending is a variable so the gate tests can simulate a
// crashed earlier session without touching the real per-user marker file.
var scheduledRestartPending = utils.SessionRestartPending

// scheduledStartDecision is the scheduled-start gate. It exits when a
// --scheduled-start launch is outside the useful window, and returns false
// (start the terminal) inside it.
func scheduledStartDecision(args []string, now time.Time) bool {
	for _, arg := range args {
		if arg == "--scheduled-start" {
			if utils.SessionSkipsOpen(now) {
				return true
			}
			// A Persistent/StartWhenAvailable task can catch up at any boot
			// time. A pre-open launch is only useful in the short window before
			// the open; an extra DST-offset trigger that lands an hour early
			// exits instead of opening the terminal at the wrong hour.
			open, close := utils.MarketOpenCloseTimes(now)
			if now.Before(open.Add(-15 * time.Minute)) {
				return true
			}
			if !now.Before(open) && now.Before(close) {
				// The units restart on failure (systemd Restart=on-failure, the
				// Windows task's RestartOnFailure). A crash after the open must
				// relaunch: refusing it left the terminal dead for the rest of
				// the session on 2026-12-16 08:45 after the Wails cgo SIGSEGV.
				// A DST-misaligned extra Windows trigger also fires in this
				// window, so accept a mid-session launch only when today's
				// session marker shows a dead owner (the crashed instance). No
				// marker, another day's marker, or a live owner exits.
				return !scheduledRestartPending(now)
			}
			// A launch at/after the close is refused.
			return !now.Before(close)
		}
	}
	return false
}

func archiveRunRequested(args []string) bool {
	for _, arg := range args {
		if arg == "--archive-run" {
			return true
		}
	}
	return false
}

func versionRequested(args []string) bool {
	for _, arg := range args {
		if arg == "--version" || arg == "-version" {
			return true
		}
	}
	return false
}

// installCrashOutput writes unrecovered panics/fatal errors to a log file. The
// scheduled-start unit's exit-status-2 crash left no stack in journald; stderr
// goes nowhere for a desktop service, so capture it explicitly.
func requireJSONSameOrigin(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))), "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return false
		}
	}
	return true
}

// apiRequestAllowed keeps the local API on loopback. A web page can rebind a
// DNS name to 127.0.0.1; the browser then sends Host: attacker.example and a
// matching Origin, so comparing Origin with Host alone accepts it. Requiring a
// loopback Host (Wails serves the window as localhost on Linux and
// wails.localhost on Windows) blocks rebinding, and an Origin header must
// still match the request host.
func apiRequestAllowed(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	switch host {
	case "localhost", "127.0.0.1", "::1", "wails.localhost":
	default:
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func main() {
	if versionRequested(os.Args[1:]) {
		fmt.Println(app.Version)
		return
	}
	if archiveRunRequested(os.Args[1:]) {
		archiverun.Run()
		return
	}
	if scheduledStartShouldExit(os.Args[1:]) {
		return
	}
	// Record a live session; ServiceShutdown removes this marker on a clean
	// exit so a scheduled mid-session launch can tell a crash restart from an
	// extra DST-shifted trigger.
	utils.MarkSessionStart()
	platform.Hide()

	// Create the Wails application before loading settings or constructing the
	// backend. application.New resolves the single-instance name and exits a
	// second launch here, before this process opens a log file, constructs a
	// DataWriter (which takes the writer lock and starts a flusher) or creates
	// an API usage logger. The asset handler is a lazy delegate filled once
	// appInstance exists; the API service is registered just before Run.
	var appInstance *app.App
	var apiHandler http.Handler
	wailsApp := application.New(application.Options{
		Name:        "Market Terminal Gexbot",
		Description: "Market data terminal for GEXBot API",
		Assets: application.AssetOptions{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if apiHandler == nil {
					http.Error(w, "application starting", http.StatusServiceUnavailable)
					return
				}
				apiHandler.ServeHTTP(w, r)
			}),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "com.market-terminal.gexbot",
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				utils.Logf("Second instance launch detected - focusing existing window")
				if appInstance != nil {
					appInstance.FocusMainWindow()
				}
			},
		},
	})

	// Load settings first to check EnableLogging
	settingsManager := config.NewSettingsManager("")
	settings, err := settingsManager.LoadSettings()
	enableLogging := true // Default to true
	if err == nil && settings != nil {
		enableLogging = settings.EnableLogging
	}

	// Initialize file logger conditionally based on EnableLogging setting
	if enableLogging {
		utils.InstallCrashOutput()
		if err := utils.InitLogger("./logs"); err != nil {
			log.Printf("WARNING: Failed to initialize file logger: %v. Continuing with console logging only.", err)
		} else {
			utils.Logf("File logger initialized - logs will be written to ./logs/ directory")
		}
	} else {
		// Install a console-only global logger: without it the first Logf
		// lazily creates ./logs even though file logging is disabled.
		utils.InitConsoleLogger()
		log.Printf("File logging disabled by user setting")
	}

	// Create app instance (after the single-instance check in application.New)
	appInstance = app.NewApp()

	// Create custom handler that serves assets and API routes
	assetHandler := application.AssetFileServerFS(frontend)

	// Wrap handler to add API routes
	// IMPORTANT: Don't intercept /wails/* paths - let Wails handle them
	apiHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// API routes expose local settings and data (including /api/log). Refuse
		// non-loopback Host values (DNS rebinding) and cross-origin callers on
		// every API route, read routes included.
		if strings.HasPrefix(r.URL.Path, "/api/") && !apiRequestAllowed(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		// Let Wails handle its own runtime endpoints
		if strings.HasPrefix(r.URL.Path, "/wails/") {
			// Pass through to Wails' internal handler
			assetHandler.ServeHTTP(w, r)
			return
		}

		// Handle frontend logging endpoint - allows frontend to log to backend terminal and log file
		if r.URL.Path == "/api/frontend-log" && r.Method == "POST" {
			if !requireJSONSameOrigin(w, r) {
				return
			}
			var logData struct {
				Level   string `json:"level"`
				Message string `json:"message"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
			if err := decoder.Decode(&logData); err != nil {
				http.Error(w, "Invalid JSON", http.StatusBadRequest)
				return
			}
			// Always log warnings/errors; info/debug chatter only when EnableDebug is set
			level := strings.ToLower(strings.TrimSpace(logData.Level))
			switch level {
			case "info", "warn", "warning", "error", "debug":
			default:
				level = "info"
			}
			// Strip CR/LF and control characters so a message cannot forge
			// extra log lines, and bound its size.
			message := strings.Map(func(r rune) rune {
				if r == '\n' || r == '\r' || r < 0x20 || r == 0x7f {
					return ' '
				}
				return r
			}, logData.Message)
			if len(message) > 2048 {
				message = message[:2048]
			}
			logIt := level == "warn" || level == "warning" || level == "error"
			if !logIt {
				if appInstance.DebugEnabled() {
					logIt = true
				}
			}
			if logIt {
				// Log to terminal (stdout) - uppercase format for visibility
				log.Println(fmt.Sprintf("[FRONTEND-%s] %s", strings.ToUpper(level), message))
				// Log to file via utils.Logf - writes to both console and log file
				utils.Logf("[frontend-%s] %s", level, message)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}

		// Handle API routes
		if r.URL.Path == "/api/log" {
			path, text, ok := utils.CurrentLogTail(80_000)
			if !ok {
				path = ""
				text = ""
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(map[string]string{"path": path, "text": text})
			return
		}

		if r.URL.Path == "/api/market-date" {
			// Get current market date (never cache - date rolls over at 8:30 AM ET)
			marketDate := appInstance.GetCurrentMarketDate()
			nowET := utils.NowMarketTime()
			log.Printf("[api/market-date] requested -> %s (now ET: %s)", marketDate, nowET.Format("2006-01-02 15:04:05 MST"))
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			json.NewEncoder(w).Encode(map[string]string{"date": marketDate})
			return
		}

		if r.URL.Path == "/api/tickers" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"tickers": config.KnownTickerList,
				"groups":  config.TickerGroups,
			})
			return
		}

		if r.URL.Path == "/api/request-count" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(map[string]int64{"count": appInstance.RequestCount()})
			return
		}

		if r.URL.Path == "/api/health" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(appInstance.HealthStatus())
			return
		}

		if r.URL.Path == "/api/backfill-status" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			if report := appInstance.BackfillStatus(); report != nil {
				_ = json.NewEncoder(w).Encode(report)
			} else {
				w.Write([]byte(`{}`))
			}
			return
		}

		if r.URL.Path == "/api/ledger-incomplete" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"incomplete": appInstance.BackfillIncomplete(),
			})
			return
		}

		if r.URL.Path == "/api/market-hours-local" {
			// Get market hours for the requested date (ET clock strings; the
			// frontend converts to its own timezone). Default is the current
			// market date.
			marketDate := utils.GetMarketDate()
			if dateStr := strings.TrimSpace(r.URL.Query().Get("date")); dateStr != "" {
				d, err := utils.ParseDateInET(dateStr)
				if err != nil {
					http.Error(w, "invalid date", http.StatusBadRequest)
					return
				}
				marketDate = d
			}
			openET, closeET := utils.MarketOpenCloseTimes(marketDate)
			w.Header().Set("Content-Type", "application/json")
			// Early-close days change these hours; never let the webview reuse a
			// previous session's cached values.
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(map[string]string{
				"open":     openET.Format("15:04"),
				"close":    closeET.Format("15:04"),
				"open_at":  openET.Format(time.RFC3339),
				"close_at": closeET.Format(time.RFC3339),
			})
			return
		}

		if r.URL.Path == "/api/settings" {
			// Get settings (for chart windows to access colors)
			settings := appInstance.GetSettings()
			w.Header().Set("Content-Type", "application/json")
			// Chart/profile windows fetch this route directly; a cached response
			// would keep stale settings after the Settings window saves.
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(settings)
			return
		}

		if r.URL.Path == "/api/profile-layers" && r.Method == http.MethodPost {
			if !requireJSONSameOrigin(w, r) {
				return
			}
			var layers map[string]bool
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
			if err := decoder.Decode(&layers); err != nil {
				http.Error(w, "invalid profile layers", http.StatusBadRequest)
				return
			}
			if err := appInstance.UpdateProfileLayers(layers); err != nil {
				utils.Logf("[HTTP] ERROR: profile layers failed: %v", err)
				status := http.StatusInternalServerError
				if errors.Is(err, app.ErrInvalidProfileLayers) {
					status = http.StatusBadRequest
				}
				http.Error(w, err.Error(), status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))
			return
		}

		if r.URL.Path == "/api/profile-layout" && r.Method == http.MethodPost {
			if !requireJSONSameOrigin(w, r) {
				return
			}
			var body map[string]interface{}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12))
			if err := decoder.Decode(&body); err != nil {
				http.Error(w, "invalid profile layout", http.StatusBadRequest)
				return
			}
			if err := appInstance.UpdateProfileLayout(body); err != nil {
				utils.Logf("[HTTP] ERROR: profile layout failed: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))
			return
		}

		if r.URL.Path == "/api/profile-priors" && r.Method == http.MethodPost {
			if !requireJSONSameOrigin(w, r) {
				return
			}
			var body struct {
				ShowPriors *bool `json:"show_priors"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12))
			if err := decoder.Decode(&body); err != nil || body.ShowPriors == nil {
				http.Error(w, "invalid profile priors", http.StatusBadRequest)
				return
			}
			if err := appInstance.UpdateProfilePriors(*body.ShowPriors); err != nil {
				utils.Logf("[HTTP] ERROR: profile priors failed: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))
			return
		}

		if r.URL.Path == "/api/available-dates" {
			// Get available dates (includes current market date so "Today" is always selectable)
			dates := appInstance.GetAvailableDates()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
			json.NewEncoder(w).Encode(dates)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/api/profile/") {
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/profile/"), "/")
			if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
				if !config.ValidTicker(parts[0]) {
					http.Error(w, "unknown ticker", http.StatusBadRequest)
					return
				}
				snap, err := appInstance.GetProfile(parts[0], parts[1], r.URL.Query().Get("at"), r.URL.Query().Get("endpoints"))
				if err != nil {
					utils.Logf("[HTTP] ERROR: GetProfile failed for %s: %v", parts[0], err)
					status := http.StatusInternalServerError
					if errors.Is(err, app.ErrInvalidDate) {
						status = http.StatusBadRequest
					}
					http.Error(w, err.Error(), status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				if err := json.NewEncoder(w).Encode(snap); err != nil {
					http.Error(w, "Failed to encode response", http.StatusInternalServerError)
				}
				return
			}
			http.Error(w, "Invalid API path", http.StatusBadRequest)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/api/chart-data/") {
			// Per-request logging only when debugging - chart windows poll this
			// endpoint every 1.5s and the log lines add up fast
			httpDebug := appInstance.DebugEnabled()

			// Parse path: /api/chart-data/{ticker}/{date}
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/chart-data/"), "/")
			if len(parts) >= 2 {
				ticker := parts[0]
				if !config.ValidTicker(ticker) {
					http.Error(w, "unknown ticker", http.StatusBadRequest)
					return
				}
				dateStr := parts[1]
				sinceStr := r.URL.Query().Get("since")

				if httpDebug {
					utils.Logf("[HTTP] chart-data request: ticker=%s, date=%s, since=%s", ticker, dateStr, sinceStr)
				}

				// Call GetChartData method (since optional for incremental load)
				data, err := appInstance.GetChartData(ticker, dateStr, sinceStr)
				if err != nil {
					utils.Logf("[HTTP] ERROR: GetChartData failed for %s: %v", ticker, err)
					status := http.StatusInternalServerError
					if errors.Is(err, app.ErrInvalidDate) {
						status = http.StatusBadRequest
					}
					http.Error(w, err.Error(), status)
					return
				}

				if httpDebug {
					utils.Logf("[HTTP] GetChartData succeeded for %s: %d timestamps", ticker, app.SeriesLen(data["timestamp"]))
				}

				// Return JSON
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				if err := json.NewEncoder(w).Encode(data); err != nil {
					utils.Logf("[HTTP] ERROR: Failed to encode JSON for %s: %v", ticker, err)
					http.Error(w, "Failed to encode response", http.StatusInternalServerError)
					return
				}
				return
			}
			utils.Logf("[HTTP] ERROR: Invalid API path format: %s (expected /api/chart-data/{ticker}/{date})", r.URL.Path)
			http.Error(w, "Invalid API path", http.StatusBadRequest)
			return
		}

		// Serve static assets
		assetHandler.ServeHTTP(w, r)
	})

	// Register the API service now that the single-instance check has passed;
	// a second launch never reaches this point (application.New exits it).
	wailsApp.RegisterService(application.NewService(appInstance))

	// Set function to create windows in appInstance
	app.SetCreateWindowFunc(func(options application.WebviewWindowOptions) *application.WebviewWindow {
		return wailsApp.Window.NewWithOptions(options)
	})
	appInstance.SetApp(wailsApp)

	utils.Logf("Application created, services registered")
	utils.Logf("Starting app - window will be created in ServiceStartup after backend initialization")

	// wailsApp.Run() will start the Wails runtime and call ServiceStartup
	// ServiceStartup will create the main window after backend is ready
	if err := wailsApp.Run(); err != nil {
		log.Fatal(err)
	}
}
