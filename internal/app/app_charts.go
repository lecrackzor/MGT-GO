package app

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"market-terminal/internal/config"
	"market-terminal/internal/utils"
)

// createWindowFunc is set from main.go to create windows
// This avoids circular dependency issues with application types
var createWindowFunc func(application.WebviewWindowOptions) *application.WebviewWindow

// SetCreateWindowFunc sets the function to create windows (called from main.go)
func SetCreateWindowFunc(fn func(application.WebviewWindowOptions) *application.WebviewWindow) {
	createWindowFunc = fn
}

func createWindowFromApp(appRef interface{}, options application.WebviewWindowOptions) *application.WebviewWindow {
	if createWindowFunc != nil {
		return createWindowFunc(options)
	}
	return nil
}

// clampToWorkArea keeps a window inside the primary monitor's work area.
// InitialPosition WindowCentered then places that size in the middle of the screen.
func clampToWorkArea(appRef interface{}, width, height, minW, minH int) (int, int) {
	app, ok := appRef.(*application.App)
	if !ok || app == nil || app.Screen == nil {
		return width, height
	}
	screen := app.Screen.GetPrimary()
	if screen == nil || screen.WorkArea.Width <= 0 || screen.WorkArea.Height <= 0 {
		return width, height
	}
	maxW := screen.WorkArea.Width
	maxH := screen.WorkArea.Height
	if width > maxW {
		width = maxW
	}
	if height > maxH {
		height = maxH
	}
	if width < minW && minW <= maxW {
		width = minW
	}
	if height < minH && minH <= maxH {
		height = minH
	}
	return width, height
}

// applyRuntimeSettings pushes the current settings into the collectors that keep their own pointer.
func (a *App) applyRuntimeSettings(settings *config.Settings) {
	if settings == nil {
		return
	}
	if a.apiClient != nil && settings.APITKey != "" {
		a.apiClient.SetAPIKey(settings.APITKey)
	}
	if a.querySystem != nil {
		a.querySystem.SetSettings(settings)
	}
	if a.dataWriter != nil {
		a.dataWriter.SetSettings(settings)
	}
	if a.dataLoader != nil {
		a.dataLoader.SetSettings(settings)
	}
	if a.scheduler != nil {
		a.scheduler.SetSettings(settings)
	}
	a.syncAutoStart(settings)
	a.syncArchiveTask(settings)
}

func (a *App) unregisterChartTicker(ticker string) {
	if a.chartTracker != nil {
		a.chartTracker.UnregisterTicker(ticker)
		a.debugPrint(fmt.Sprintf("Unregistered ticker display: %s", ticker), "system")
	}
}

// releaseTickerDisplay drops high-priority polling only when neither window is open.
func (a *App) releaseTickerDisplay(ticker string) {
	// Keep the map check and the unregister under one write lock. Without it,
	// a close callback can pass the "no window" check, a new window can
	// register, and the callback then unregisters the new window's display.
	a.chartWindowsLock.Lock()
	_, chartOpen := a.chartWindows[ticker]
	_, profileOpen := a.profileWindows[ticker]
	if chartOpen || profileOpen {
		a.chartWindowsLock.Unlock()
		return
	}
	a.unregisterChartTicker(ticker)
	a.chartWindowsLock.Unlock()
}

// closeProfileWindows closes every detached profile window on shutdown. The
// profile windows hold their own ticker displays, so each one is released.
func (a *App) closeProfileWindows() {
	a.chartWindowsLock.Lock()
	count := len(a.profileWindows)
	toClose := make(map[string]*application.WebviewWindow, count)
	for ticker, window := range a.profileWindows {
		toClose[ticker] = window
	}
	a.profileWindows = make(map[string]*application.WebviewWindow)
	a.profileWindowDates = make(map[string]string)
	a.profileWindowLive = make(map[string]bool)
	a.chartWindowsLock.Unlock()
	for ticker, window := range toClose {
		if window != nil {
			a.debugPrint(fmt.Sprintf("ServiceShutdown: Closing profile window for %s", ticker), "system")
			window.Close()
		}
		a.releaseTickerDisplay(ticker)
	}
	if count > 0 {
		a.debugPrint(fmt.Sprintf("ServiceShutdown: Closed %d profile window(s)", count), "system")
	}
}

func (a *App) watchChartWindow(ticker string, window *application.WebviewWindow) {
	window.OnWindowEvent(events.Common.WindowClosing, func(event *application.WindowEvent) {
		a.chartWindowsLock.Lock()
		if current, ok := a.chartWindows[ticker]; ok && current == window {
			delete(a.chartWindows, ticker)
			delete(a.chartWindowDates, ticker)
			delete(a.chartWindowLive, ticker)
		}
		a.chartWindowsLock.Unlock()
		a.releaseTickerDisplay(ticker)
	})
}

// RegisterTickerDisplay registers a ticker as being displayed in the frontend
func (a *App) RegisterTickerDisplay(ticker string) {
	if a.chartTracker != nil {
		a.chartTracker.RegisterTicker(ticker)
		a.debugPrint(fmt.Sprintf("Registered ticker display: %s", ticker), "system")
	}
}

// SetApp sets the Wails application reference (called from main.go)
func (a *App) SetApp(app interface{}) {
	a.appRef = app
}

// OpenChartWindow creates and opens a new chart window for a ticker
// dateStr is optional - if empty, chart will use current market date
func (a *App) OpenChartWindow(ticker string, dateStr string) error {
	if a.appRef == nil {
		return fmt.Errorf("application not initialized")
	}
	a.windowOpenLock.Lock()
	defer a.windowOpenLock.Unlock()

	// Replace an existing window for this ticker. Drop it from the map
	// before Close() so the close callback does not race the new window.
	a.chartWindowsLock.Lock()
	existingWindow := a.chartWindows[ticker]
	if existingWindow != nil {
		delete(a.chartWindows, ticker)
		delete(a.chartWindowDates, ticker)
		delete(a.chartWindowLive, ticker)
	}
	a.chartWindowsLock.Unlock()
	if existingWindow != nil {
		a.debugPrint(fmt.Sprintf("OpenChartWindow: Closing existing window for %s before creating new one", ticker), "app")
		existingWindow.Close()
		a.releaseTickerDisplay(ticker)
	}

	return a.openChartWindow(ticker, dateStr, false)
}

func (a *App) openChartWindow(ticker string, dateStr string, dockProfile bool) error {
	if !config.ValidTicker(ticker) {
		return fmt.Errorf("unknown ticker %q", ticker)
	}
	page, resolvedDate, live := chartWindowPage(ticker, dateStr, dockProfile)

	// Create new window using chart.html file with ticker and date parameters
	// The chart.html file will be served by the asset server
	chartWidth, chartHeight := clampToWorkArea(a.appRef, 1200, 800, 600, 400)
	window := createWindowFromApp(a.appRef, application.WebviewWindowOptions{
		Title:            fmt.Sprintf("%s Chart", ticker),
		Width:            chartWidth,
		Height:           chartHeight,
		MinWidth:         600,
		MinHeight:        400,
		InitialPosition:  application.WindowCentered,
		URL:              page,
		BackgroundColour: application.NewRGB(30, 30, 30),
	})

	if window == nil {
		return fmt.Errorf("failed to create chart window")
	}

	a.watchChartWindow(ticker, window)

	// Two opens can pass the existence check above at the same time. The map
	// write decides the winner; the loser is closed so no orphan window stays
	// on screen holding a ticker display.
	a.chartWindowsLock.Lock()
	if current := a.chartWindows[ticker]; current != nil && current != window {
		a.chartWindowsLock.Unlock()
		window.Close()
		return nil
	}
	a.chartWindows[ticker] = window
	a.chartWindowDates[ticker] = resolvedDate
	if a.chartWindowLive == nil {
		a.chartWindowLive = make(map[string]bool)
	}
	a.chartWindowLive[ticker] = live
	a.chartWindowsLock.Unlock()

	a.RegisterTickerDisplay(ticker)
	return nil
}

// SetAlwaysOnTop pins or unpins the chart window for a ticker, so the chart can
// float above other windows from its header pin toggle.
func (a *App) SetAlwaysOnTop(ticker string, onTop bool) error {
	a.chartWindowsLock.RLock()
	window := a.chartWindows[ticker]
	a.chartWindowsLock.RUnlock()
	if window == nil {
		return fmt.Errorf("no chart window for %q", ticker)
	}
	window.SetAlwaysOnTop(onTop)
	return nil
}

// OpenProfileWindow opens a profile-only window. An existing one is focused.
// It does not replace the chart window for the same ticker.
func (a *App) OpenProfileWindow(ticker string, dateStr string) error {
	if a.appRef == nil {
		return fmt.Errorf("application not initialized")
	}
	a.windowOpenLock.Lock()
	defer a.windowOpenLock.Unlock()
	// An empty date means today: resolve it for the window key, but omit the
	// date parameter so the profile page keeps following the session rollover.
	page, requestedDate, live := profileWindowPage(ticker, dateStr)
	a.chartWindowsLock.RLock()
	existing := a.profileWindows[ticker]
	existingDate := a.profileWindowDates[ticker]
	existingLive := a.profileWindowLive[ticker]
	a.chartWindowsLock.RUnlock()
	if existing != nil {
		// Focus an existing window when it is showing the requested date (or
		// both are live session windows). Silently focusing an old fixed date
		// after the user picked another day is worse than replacing it.
		if (existingLive && live) || existingDate == requestedDate {
			existing.Restore()
			existing.Focus()
			return nil
		}
		a.chartWindowsLock.Lock()
		if a.profileWindows[ticker] == existing {
			delete(a.profileWindows, ticker)
			delete(a.profileWindowDates, ticker)
			delete(a.profileWindowLive, ticker)
		}
		a.chartWindowsLock.Unlock()
		existing.Close()
		a.releaseTickerDisplay(ticker)
	}
	width, height := a.profileWindowSize()
	x, y := a.profileWindowOrigin(width, height)
	window := createWindowFromApp(a.appRef, application.WebviewWindowOptions{
		Title:            fmt.Sprintf("%s Profile", ticker),
		Width:            width,
		Height:           height,
		MinWidth:         320,
		MinHeight:        420,
		InitialPosition:  application.WindowXY,
		X:                x,
		Y:                y,
		URL:              page,
		BackgroundColour: application.NewRGB(30, 30, 30),
	})
	if window == nil {
		return fmt.Errorf("failed to create profile window")
	}
	a.watchProfileWindow(ticker, window)

	// Same guard as the chart window: a double click (or two windows asking at
	// once) can create two profile windows for one ticker. Keep the first
	// registered and close the extra one instead of leaking it.
	a.chartWindowsLock.Lock()
	if current := a.profileWindows[ticker]; current != nil && current != window {
		a.chartWindowsLock.Unlock()
		window.Close()
		return nil
	}
	a.profileWindows[ticker] = window
	a.profileWindowDates[ticker] = requestedDate
	if a.profileWindowLive == nil {
		a.profileWindowLive = make(map[string]bool)
	}
	a.profileWindowLive[ticker] = live
	a.chartWindowsLock.Unlock()
	a.RegisterTickerDisplay(ticker)
	return nil
}

// profileWindowPage builds the profile URL, its resolved date key, and whether
// it is a live "today" window that follows the 08:30 ET rollover.
func profileWindowPage(ticker, dateStr string) (page, resolvedDate string, live bool) {
	rawDate := strings.TrimSpace(dateStr)
	resolvedDate = resolveProfileWindowDate(rawDate)
	live = rawDate == ""
	page = fmt.Sprintf("/profile.html?ticker=%s", url.QueryEscape(ticker))
	if !live {
		page += "&date=" + url.QueryEscape(resolvedDate)
	}
	return page, resolvedDate, live
}

// chartWindowPage builds the chart URL and its resolved date key. An empty date
// means "today": the URL omits the date so the chart keeps following market-date
// rollover, while the key stored for AttachProfileToChart is the date at open.
func chartWindowPage(ticker, dateStr string, dockProfile bool) (string, string, bool) {
	rawDate := strings.TrimSpace(dateStr)
	resolvedDate := resolveProfileWindowDate(rawDate)
	live := rawDate == ""
	page := fmt.Sprintf("/chart.html?ticker=%s", url.QueryEscape(ticker))
	if !live {
		page += "&date=" + url.QueryEscape(resolvedDate)
	}
	if dockProfile {
		page += "&dock=1"
	}
	return page, resolvedDate, live
}

// resolveProfileWindowDate turns the UI's optional date argument into the date
// key stored for a profile window. Empty means the current market date.
func resolveProfileWindowDate(dateStr string) string {
	dateStr = strings.TrimSpace(dateStr)
	if dateStr == "" {
		return utils.GetMarketDate().Format("2006-01-02")
	}
	return dateStr
}

// CloseProfileWindow closes the profile-only window for a ticker, if one is open.
func (a *App) CloseProfileWindow(ticker string) error {
	// Drop the map entry before Close. The closing callback then cannot observe
	// a half-closed window, and a quick reopen does not try to restore/focus a
	// window that is being destroyed.
	a.chartWindowsLock.Lock()
	existing := a.profileWindows[ticker]
	if existing != nil {
		delete(a.profileWindows, ticker)
		delete(a.profileWindowDates, ticker)
		delete(a.profileWindowLive, ticker)
	}
	a.chartWindowsLock.Unlock()
	if existing != nil {
		existing.Close()
		a.releaseTickerDisplay(ticker)
	}
	return nil
}

// AttachProfileToChart focuses the ticker's chart, or opens one docked to the side profile.
func (a *App) AttachProfileToChart(ticker string, dateStr string) error {
	if a.appRef == nil {
		return fmt.Errorf("application not initialized")
	}
	requestedDate := resolveProfileWindowDate(dateStr)
	// requestedDate is a fixed date unless the source profile window is live;
	// the latter attaches to a live chart regardless of the date string the
	// profile page reports.
	a.chartWindowsLock.RLock()
	existing := a.chartWindows[ticker]
	existingDate := a.chartWindowDates[ticker]
	existingLive := a.chartWindowLive[ticker]
	profileLive := a.profileWindowLive[ticker]
	a.chartWindowsLock.RUnlock()
	if existing != nil {
		if profileLive && existingLive {
			existing.Restore()
			existing.Focus()
			return nil
		}
		if !profileLive && existingDate == requestedDate {
			existing.Restore()
			existing.Focus()
			return nil
		}
		// The open chart is showing another date (or a fixed date while the
		// profile is live); replace it so the docked profile and chart agree.
		a.chartWindowsLock.Lock()
		if a.chartWindows[ticker] == existing {
			delete(a.chartWindows, ticker)
			delete(a.chartWindowDates, ticker)
			delete(a.chartWindowLive, ticker)
		}
		a.chartWindowsLock.Unlock()
		existing.Close()
		a.releaseTickerDisplay(ticker)
	}
	chartDate := requestedDate
	if profileLive {
		// A live profile attaches to a live chart that follows session rollover.
		chartDate = ""
	}
	return a.openChartWindow(ticker, chartDate, true)
}

func (a *App) watchProfileWindow(ticker string, window *application.WebviewWindow) {
	window.OnWindowEvent(events.Common.WindowClosing, func(event *application.WindowEvent) {
		a.chartWindowsLock.Lock()
		if current, ok := a.profileWindows[ticker]; ok && current == window {
			delete(a.profileWindows, ticker)
			delete(a.profileWindowDates, ticker)
			delete(a.profileWindowLive, ticker)
		}
		a.chartWindowsLock.Unlock()
		a.releaseTickerDisplay(ticker)
	})
}

func (a *App) profileWindowSize() (int, int) {
	widthPct := 28.0
	if a.settingsManager != nil {
		if settings := a.settingsManager.GetSettings(); settings != nil {
			if v, ok := config.LayoutNumber(settings.ProfileSettings["side_width_percent"]); ok && v > 0 {
				widthPct = config.ClampLayout(v, 12, 50)
			}
		}
	}
	workW, workH := 1400, 900
	if app, ok := a.appRef.(*application.App); ok && app != nil && app.Screen != nil {
		if screen := app.Screen.GetPrimary(); screen != nil {
			if screen.WorkArea.Width > 0 {
				workW = screen.WorkArea.Width
			}
			if screen.WorkArea.Height > 0 {
				workH = screen.WorkArea.Height
			}
		}
	}
	width := int(float64(workW) * widthPct / 100)
	height := int(float64(workH) * 0.86)
	return clampToWorkArea(a.appRef, width, height, 320, 420)
}

func (a *App) profileWindowOrigin(width, height int) (int, int) {
	a.chartWindowsLock.RLock()
	index := len(a.profileWindows)
	a.chartWindowsLock.RUnlock()
	workX, workY, workW, workH := 80, 40, 1600, 1000
	if app, ok := a.appRef.(*application.App); ok && app != nil && app.Screen != nil {
		if screen := app.Screen.GetPrimary(); screen != nil && screen.WorkArea.Width > 0 {
			workX = screen.WorkArea.X
			workY = screen.WorkArea.Y
			workW = screen.WorkArea.Width
			workH = screen.WorkArea.Height
		}
	}
	x := workX + (workW-width)/2 + (index%6)*28
	y := workY + (workH-height)/2 + (index%6)*28
	if x < workX {
		x = workX
	}
	if y < workY {
		y = workY
	}
	if x+width > workX+workW {
		x = workX + workW - width
	}
	if y+height > workY+workH {
		y = workY + workH - height
	}
	if x < workX {
		x = workX
	}
	if y < workY {
		y = workY
	}
	return x, y
}

func (a *App) resizeOpenProfiles() {
	width, _ := a.profileWindowSize()
	a.chartWindowsLock.RLock()
	windows := make([]*application.WebviewWindow, 0, len(a.profileWindows))
	for _, window := range a.profileWindows {
		windows = append(windows, window)
	}
	a.chartWindowsLock.RUnlock()
	for _, window := range windows {
		if window == nil {
			continue
		}
		window.SetSize(width, window.Height())
	}
}
