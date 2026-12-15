// Main JavaScript entry point for Market Terminal Gexbot

import {
    getDefaultChartColors,
    computeNetGamma
} from './js/shared/series.js';
import { describeHealth } from './js/shared/health.js';
import { updateIncompleteBadge } from './js/shared/incomplete_badge.js';
import { cellView } from './js/shared/table_cell.js';
import { settingsWithoutKey, redactCachedSettings } from './js/shared/settings_cache.js';

// Import App bindings and Events - the import map will route @wailsio/runtime to our shim
// We'll use dynamic import to handle any timing issues
let App = null;
let Events = null;
let initialized = false;

// Bound a poll that feeds a single-flight lock; one hung request otherwise
// freezes the header/table refreshes until reload.
function boundedFetch(url, options, timeoutMs) {
    const opts = Object.assign({ cache: 'no-store' }, options || {});
    if (typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function') {
        opts.signal = AbortSignal.timeout(timeoutMs || 5000);
    }
    return fetch(url, opts);
}

// Simple frontend logging function - sends logs to backend via HTTP endpoint
// This works immediately, no dependency on Wails runtime

async function logToBackend(level, message) {
    try {
        await fetch('/api/frontend-log', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ level, message })
        });
    } catch (err) {
        // Silently fail - we don't want logging failures to break the app
        console.error('[logToBackend] Failed:', err);
    }
}

// Wait for Wails runtime to be available
async function waitForWailsRuntime(maxAttempts = 100, delayMs = 100) {
    for (let i = 0; i < maxAttempts; i++) {
        // Check multiple possible locations for Wails runtime
        if (window._wails && window._wails.runtime && window._wails.runtime.Call) {
            return true;
        }
        if (window._wails && window._wails.Call) {
            return true;
        }
        if (window.Wails && window.Wails.Call) {
            return true;
        }
        await new Promise(resolve => setTimeout(resolve, delayMs));
    }
    console.warn('[Runtime] Wails runtime not detected after', maxAttempts * delayMs, 'ms, continuing anyway');
    console.warn('[Runtime] window._wails:', window._wails);
    console.warn('[Runtime] window.Wails:', window.Wails);
    return false;
}

// Load App bindings
// Note: Window is only created after backend is ready, so bindings should always be available
async function loadAppBindings() {
    try {
        
        // Wait for Wails runtime (should be ready since window is created after backend init)
        const appModule = await import('./bindings/market-terminal/internal/app/app.js');
        
        App = appModule;
        
        if (!App) {
            throw new Error('App module is null or undefined after import');
        }
        
        // Verify critical methods exist
        if (typeof App.IsMarketOpen !== 'function') {
            console.error('[Bindings] ERROR: IsMarketOpen method not found');
            console.error('[Bindings] App type:', typeof App);
            console.error('[Bindings] App keys:', Object.keys(App || {}));
            throw new Error('IsMarketOpen method not found in App bindings');
        }
        
        if (typeof App.GetNextMarketOpenLocalTime !== 'function') {
            console.error('[Bindings] ERROR: GetNextMarketOpenLocalTime method not found');
            throw new Error('GetNextMarketOpenLocalTime method not found in App bindings');
        }
        
        if (typeof App.GetVersion !== 'function') {
            console.error('[Bindings] ERROR: GetVersion method not found');
            throw new Error('GetVersion method not found in App bindings');
        }
        
        
        // Make App available globally for HTML script block IMMEDIATELY
        window._app = App;
        window._appReady = true;
        
        // Log successful binding load using HTTP endpoint
        await logToBackend('INFO', 'App bindings loaded successfully');
        
        return true;
    } catch (error) {
        console.error('[Bindings] ===== FAILED to load App bindings =====');
        console.error('[Bindings] Error name:', error.name);
        console.error('[Bindings] Error message:', error.message);
        console.error('[Bindings] Error stack:', error.stack);
        console.error('[Bindings] Error:', error);
        // Log error to backend terminal
        await logToBackend('ERROR', `Failed to load App bindings: ${error.message || error}`);
        // This should not happen since window is created after backend is ready
        // But handle it gracefully if it does
        App = null;
        return false;
    }
}

let tickerChart = null;
let tickerData = {};
// NOTE: displayedTickers tracking is handled by the backend ChartTracker for CHART WINDOWS only
// The main table rows do NOT affect polling priority

// Settings cache in localStorage
const SETTINGS_CACHE_KEY = 'market-terminal-settings-cache';

function setAppStatus(message, isError) {
    const status = document.getElementById('status');
    if (!status) return;
    status.textContent = message;
    status.style.color = isError ? '#f44336' : '';
}

// In-memory parsed settings cache; loadSettingsFromCache is called per cell
// per ticker on every 1 s table update and must not hit localStorage/JSON each time.
let inMemorySettingsCache = null;

// Load settings from localStorage cache
function loadSettingsFromCache() {
    if (inMemorySettingsCache !== null) return inMemorySettingsCache;
    try {
        const cached = localStorage.getItem(SETTINGS_CACHE_KEY);
        if (cached) {
            const parsed = JSON.parse(cached);
            const redacted = redactCachedSettings(parsed);
            if (redacted.changed) {
                localStorage.setItem(SETTINGS_CACHE_KEY, JSON.stringify(redacted.entry));
            }
            inMemorySettingsCache = redacted.entry;
            return inMemorySettingsCache;
        }
    } catch (error) {
        console.warn('[Settings Cache] Failed to load from cache:', error);
    }
    inMemorySettingsCache = null;
    return null;
}

// Save settings to localStorage cache
function saveSettingsToCache(settings) {
    try {
        const cacheData = {
            settings: settingsWithoutKey(settings),
            lastUpdated: new Date().toISOString()
        };
        localStorage.setItem(SETTINGS_CACHE_KEY, JSON.stringify(cacheData));
        inMemorySettingsCache = cacheData;
    } catch (error) {
        console.warn('[Settings Cache] Failed to save to cache:', error);
    }
}

// Get default settings (for immediate display)
function getDefaultSettings() {
    return {
        DataDirectory: 'Tickers',
        APISubscriptionTiers: ['classic'],
        TickerConfigs: {},
        UseMarketTime: false,
        Use24HourTime: true,
        EnableLogging: true,
        HiddenPlots: [],
        ChartColors: getDefaultChartColors(),
        ChartColorsOff: [],
        ChartZoomFilterPercent: 1.0,
        AutoFollowBufferPx: 16,
        PriceAxisLocation: 'left',
        ProfileSettings: { bar_width_percent: 22, profile_x_percent: 62, side_width_percent: 28, profile_side: 'right', show_priors: true, enabled: false }
    };
}

// Format time for display based on UseMarketTime setting
// If UseMarketTime is true, displays in Eastern Time (ET)
// Otherwise displays in user's local time
function formatTimeForDisplay(date, includeSeconds = true) {
    const cached = loadSettingsFromCache();
    const useMarketTime = cached?.settings?.UseMarketTime || false;
    
    const options = {
        hour: '2-digit',
        minute: '2-digit',
        hour12: false
    };
    
    if (includeSeconds) {
        options.second = '2-digit';
    }
    
    if (useMarketTime) {
        options.timeZone = 'America/New_York';
    }
    
    return date.toLocaleTimeString('en-US', options);
}

// Format date and time for display based on UseMarketTime setting
function formatDateTimeForDisplay(date) {
    const cached = loadSettingsFromCache();
    const useMarketTime = cached?.settings?.UseMarketTime || false;
    
    const options = {
        month: '2-digit',
        day: '2-digit',
        hour: '2-digit',
        minute: '2-digit',
        second: '2-digit',
        hour12: false
    };
    
    if (useMarketTime) {
        options.timeZone = 'America/New_York';
        options.timeZoneName = 'short';
    }
    
    return date.toLocaleString('en-US', options);
}

function trapModalFocus(modal, onEscape) {
    if (!modal || modal.dataset.focusTrap === '1') return;
    modal.dataset.focusTrap = '1';
    modal.addEventListener('keydown', (e) => {
        if (modal.style.display === 'none' || modal.hasAttribute('hidden')) return;
        if (e.key === 'Escape') {
            if (typeof onEscape === 'function') {
                e.preventDefault();
                onEscape();
            }
            return;
        }
        if (e.key !== 'Tab') return;
        const items = [...modal.querySelectorAll('button, [href], input, select, textarea')]
            .filter((el) => !el.disabled && el.tabIndex >= 0);
        if (items.length === 0) return;
        const first = items[0];
        const last = items[items.length - 1];
        if (e.shiftKey && document.activeElement === first) {
            e.preventDefault();
            last.focus();
        } else if (!e.shiftKey && document.activeElement === last) {
            e.preventDefault();
            first.focus();
        }
    });
}

// Initialize settings immediately (doesn't require backend)
function initializeSettingsImmediate() {
    async function openLog() {
            if (!App || typeof App.OpenLogWindow !== 'function') {
                return;
            }
            try {
                await App.OpenLogWindow();
            } catch (err) {
                console.error('Failed to open log window:', err);
            }
    }

    const logBtn = document.getElementById('log-btn');
    if (logBtn) {
        logBtn.addEventListener('click', openLog);
    }
    const backfillChip = document.getElementById('backfill-chip');
    if (backfillChip) {
        backfillChip.style.cursor = 'pointer';
        backfillChip.addEventListener('click', openLog);
    }
    const incompleteChip = document.getElementById('incomplete-chip');
    if (incompleteChip) {
        incompleteChip.style.cursor = 'pointer';
        incompleteChip.addEventListener('click', openLog);
    }

    // Settings open in their own window now.
    const settingsBtn = document.getElementById('settings-btn');
    if (settingsBtn) {
        settingsBtn.addEventListener('click', async () => {
            if (!App || typeof App.OpenSettingsWindow !== 'function') {
                console.error('OpenSettingsWindow not available');
                return;
            }
            try {
                await App.OpenSettingsWindow();
        } catch (err) {
                console.error('Failed to open settings window:', err);
            }
        });
    }
}

// Market countdown timer
let marketCountdownInterval = null;

// Date selector state
let selectedDate = null; // Stores selected date as "YYYY-MM-DD" string
// When selectedDate === lastKnownMarketDate, we consider the user to be viewing "today" and will auto-advance when the market date rolls over
let lastKnownMarketDate = null;

// Fetch current market date from backend (cache-bust + no-store so webview never uses cached value)
async function fetchMarketDate() {
    const response = await fetch('/api/market-date?t=' + Date.now(), { cache: 'no-store' });
    if (!response.ok) return null;
    const data = await response.json();
    return data.date || null;
}

// Cached next-market-open time: refreshed once a minute instead of calling
// the backend on every 1s countdown tick
let cachedNextOpenISO = null;
let cachedNextOpenFetchedAt = 0;
const NEXT_OPEN_CACHE_MS = 60000;

// Update market status and countdown (runs every second - keep it quiet)
async function updateMarketStatus() {
    const marketStatusEl = document.getElementById('market-status');
    if (!marketStatusEl) {
        console.error('[Market Status] ERROR: market-status element not found!');
        return;
    }
    
    if (!App || typeof App.IsMarketOpen !== 'function' || typeof App.GetNextMarketOpenLocalTime !== 'function') {
        const errorMsg = '[Market Status] ERROR: App or required methods not available - This is why you see "Checking market status..."';
        console.error(errorMsg);
        await logToBackend('ERROR', errorMsg);
        marketStatusEl.textContent = 'Backend not connected';
        marketStatusEl.style.background = 'rgba(244, 67, 54, 0.2)';
        marketStatusEl.style.color = '#f44336';
        return;
    }
    
    try {
        // Check if market is open
        const isOpen = await App.IsMarketOpen();
        
        if (isOpen) {
            // Market is open
            cachedNextOpenISO = null;
            marketStatusEl.textContent = 'Market Open';
            marketStatusEl.style.background = 'rgba(76, 175, 80, 0.2)';
            marketStatusEl.style.color = '#4CAF50';
            return;
        }
        
        // Market is closed - get next open time (cached, refreshed once a minute)
        let nextOpenISO = cachedNextOpenISO;
        if (!nextOpenISO || (Date.now() - cachedNextOpenFetchedAt) >= NEXT_OPEN_CACHE_MS) {
            try {
                nextOpenISO = await App.GetNextMarketOpenLocalTime();
                cachedNextOpenISO = nextOpenISO;
                cachedNextOpenFetchedAt = Date.now();
            } catch (error) {
                console.error('[Market Status] ERROR calling GetNextMarketOpenLocalTime:', error);
                marketStatusEl.textContent = 'Market status error';
                marketStatusEl.style.background = 'rgba(158, 158, 158, 0.2)';
                marketStatusEl.style.color = '#9E9E9E';
                return;
            }
        }
        
        if (!nextOpenISO) {
            console.error('[Market Status] GetNextMarketOpenLocalTime returned null/undefined');
            marketStatusEl.textContent = 'Market Closed';
            marketStatusEl.style.background = 'rgba(255, 193, 7, 0.2)';
            marketStatusEl.style.color = '#FFC107';
            return;
        }
        
        // Parse the RFC3339 string - JavaScript will automatically convert ET to browser's local timezone
        const nextOpen = new Date(nextOpenISO);
        const now = new Date();
        
        // Validate date
        if (isNaN(nextOpen.getTime())) {
            console.error('[Market Status] Invalid date:', nextOpenISO);
            cachedNextOpenISO = null;
            marketStatusEl.textContent = 'Market Closed';
            return;
        }
        
        // Calculate time difference (both dates are in browser's local timezone)
        const diff = nextOpen.getTime() - now.getTime();
        
        if (diff <= 0) {
            // Time has passed, market should be open - invalidate cache and re-check
            cachedNextOpenISO = null;
            const recheckOpen = await App.IsMarketOpen();
            if (recheckOpen) {
                marketStatusEl.textContent = 'Market Open';
                marketStatusEl.style.background = 'rgba(76, 175, 80, 0.2)';
                marketStatusEl.style.color = '#4CAF50';
            } else {
                // Still closed, show generic message
                marketStatusEl.textContent = 'Market Closed';
                marketStatusEl.style.background = 'rgba(255, 193, 7, 0.2)';
                marketStatusEl.style.color = '#FFC107';
            }
            return;
        }
        
        // Calculate hours, minutes, seconds
        const hours = Math.floor(diff / (1000 * 60 * 60));
        const minutes = Math.floor((diff % (1000 * 60 * 60)) / (1000 * 60));
        const seconds = Math.floor((diff % (1000 * 60)) / 1000);
        
        // Format next open time based on UseMarketTime setting
        const cached = loadSettingsFromCache();
        const useMarketTime = cached?.settings?.UseMarketTime || false;
        const timeOptions = {
            hour: 'numeric',
            minute: '2-digit',
            hour12: true,
            timeZoneName: 'short'
        };
        if (useMarketTime) {
            timeOptions.timeZone = 'America/New_York';
        }
        const openTimeStr = nextOpen.toLocaleTimeString('en-US', timeOptions);
        
        // Format countdown message
        let countdownText;
        if (hours >= 24) {
            const days = Math.floor(hours / 24);
            const remainingHours = hours % 24;
            countdownText = `Market Closed - Opens in ${days}d ${remainingHours}h ${minutes}m (${openTimeStr})`;
        } else if (hours > 0) {
            countdownText = `Market Closed - Opens in ${hours}h ${minutes}m ${seconds}s (${openTimeStr})`;
        } else if (minutes > 0) {
            countdownText = `Market Closed - Opens in ${minutes}m ${seconds}s (${openTimeStr})`;
        } else {
            countdownText = `Market Closed - Opens in ${seconds}s (${openTimeStr})`;
        }
        
        marketStatusEl.textContent = countdownText;
        marketStatusEl.style.background = 'rgba(255, 193, 7, 0.2)';
        marketStatusEl.style.color = '#FFC107';
        
    } catch (error) {
        console.error('[Market Status] Error:', error);
        marketStatusEl.textContent = 'Market status unavailable';
        marketStatusEl.style.background = 'rgba(158, 158, 158, 0.2)';
        marketStatusEl.style.color = '#9E9E9E';
    }
}

// Start market countdown timer - simple and clean
function startMarketCountdown() {
    logToBackend('INFO', '[Market Countdown] Starting market countdown timer');
    
    // Clear existing interval if any
    if (marketCountdownInterval) {
        clearInterval(marketCountdownInterval);
    }
    
    // Update immediately
    updateMarketStatus();
    
    // Update every second
    marketCountdownInterval = setInterval(() => {
        updateMarketStatus();
    }, 1000);
}

// Stop market countdown timer
function stopMarketCountdown() {
    if (marketCountdownInterval) {
        clearInterval(marketCountdownInterval);
        marketCountdownInterval = null;
    }
}

// Initialize UI with cached data when backend is unavailable
async function initializeUIWithCache() {
    // Hide loading overlay and show app even in error state
    const loadingOverlay = document.getElementById('loading-overlay');
    if (loadingOverlay) {
        loadingOverlay.style.display = 'none';
    }
    const appContainer = document.getElementById('app');
    if (appContainer) {
        appContainer.style.display = 'block';
    }
    
    const errorMsg = 'ERROR: initializeUIWithCache() called - backend initialization FAILED';
    console.error('========================================');
    console.error(errorMsg);
    console.error('Current App state:', App);
    console.error('Initialized flag:', initialized);
    console.error('Stack trace:', new Error().stack);
    console.error('========================================');
    
    // Log to backend terminal
    await logToBackend('ERROR', errorMsg);
    await logToBackend('ERROR', `App state: ${App ? 'exists' : 'null'}, Initialized: ${initialized}`);
    
    const tbody = document.getElementById('ticker-table-body');
    if (tbody) {
        tbody.innerHTML = '<tr><td colspan="9" style="text-align: center; color: #ff9800;">Backend unavailable - please restart the application</td></tr>';
        console.error('[Cache] Set error message in ticker table');
    } else {
        console.error('[Cache] ERROR: ticker-table-body element not found!');
    }
    
    const statusEl = document.getElementById('status');
    if (statusEl) {
        statusEl.textContent = 'Backend unavailable';
        statusEl.style.color = '#f44336';
        console.error('[Cache] Set status to "Backend unavailable"');
    } else {
        console.error('[Cache] ERROR: status element not found!');
    }
}

// Main initialization function - called when backend is ready
async function initializeApplication() {
    if (initialized) {
        return true;
    }
    
    try {
        // Load bindings - should always succeed since backend is ready
        const bindingsLoaded = await loadAppBindings();
        
        if (!bindingsLoaded) {
            console.error('========================================');
            console.error('[Init] Step 1 FAILED: Bindings failed to load');
            console.error('[Init] This is a CRITICAL failure');
            console.error('[Init] App state:', App);
            console.error('[Init] Will retry on next attempt');
            console.error('========================================');
            const statusEl = document.getElementById('status');
            if (statusEl) {
                statusEl.textContent = 'Loading backend...';
                statusEl.style.color = '#ff9800';
            } else {
                console.error('[Init] ERROR: status element not found!');
            }
            // Don't mark as initialized, allow retry
            return false;
        }
        
        
        // Log successful binding load using HTTP endpoint
        await logToBackend('INFO', '[Init] App bindings loaded successfully');
        
        
        // Connect to backend (bindings are ready, so this should work)
        await connectToBackend();
        
        // Log successful connection using HTTP endpoint
        await logToBackend('INFO', '[Init] Backend connection successful');
        
        
        // Mark as initialized only after successful connection
        initialized = true;
        
        // Start countdown after backend is connected
        startMarketCountdown();
        
        return true;
    } catch (error) {
        console.error('========================================');
        console.error('[Init] ===== Initialization FAILED =====');
        console.error('[Init] Error name:', error.name);
        console.error('[Init] Error message:', error.message);
        console.error('[Init] Error stack:', error.stack);
        console.error('[Init] Full error object:', error);
        console.error('========================================');
        return false;
    }
}

// CRITICAL: Initialize immediately when script loads (before DOMContentLoaded)
// This ensures we start trying to connect as soon as possible

// Wait for DOM to be ready
window.addEventListener('DOMContentLoaded', async () => {
    
    // Initialize the header buttons immediately (doesn't need backend)
    initializeSettingsImmediate();
    try {
        const settingsChannel = new BroadcastChannel('market-terminal-settings');
        settingsChannel.onmessage = (event) => {
            if (!event.data || event.data.type !== 'settings-updated') return;
            // A partial (ticker-order only) message lacks the full settings;
            // saving it would replace the cache with a tiny object.
            if (event.data.settings && event.data.settings.partial === true) return;
            if (event.data.settings) saveSettingsToCache(event.data.settings);
            // Settings changed in another window (the settings window). Refresh
            // the ticker table so enablement/order changes show up right away.
            refreshTickersFromSettings().catch((e) => console.warn('[Main] ticker refresh failed:', e));
        };
    } catch (e) {}
    
    // Since window is created AFTER backend is ready, we can initialize directly
    // Window creation happens in ServiceStartup() after all backend initialization
    
    // Try initialization with retries (in case Wails runtime needs a moment)
    let retryCount = 0;
    const maxRetries = 15; // More retries
    const retryDelay = 200; // Short backoff only after a failed call
    
    async function tryInitialize() {
        if (initialized) {
            return;
        }
        
        const success = await initializeApplication();
        
        if (success) {
        } else if (retryCount < maxRetries - 1) {
            retryCount++;
            setTimeout(tryInitialize, retryDelay);
        } else {
            console.error('[Init] ===== All initialization attempts failed =====');
            const statusEl = document.getElementById('status');
            if (statusEl) {
                statusEl.textContent = 'Failed to connect - check console';
                statusEl.style.color = '#f44336';
            }
            await initializeUIWithCache();
        }
    }
    
    // Start first attempt immediately (window is already created after backend is ready)
    tryInitialize();
});

window.addEventListener('beforeunload', () => {
    stopMarketCountdown();
});

// Connect to backend
// Note: App bindings should already be loaded before this is called
async function connectToBackend() {
    const statusEl = document.getElementById('status');
    if (!statusEl) {
        console.error('[Connect] CRITICAL ERROR: Status element not found!');
        throw new Error('Status element not found');
    }
    
    try {
        statusEl.textContent = 'Connecting...';
        statusEl.style.color = '#ff9800';
        
        // App should already be loaded, but verify
        if (!App) {
            console.error('========================================');
            console.error('[Connect] CRITICAL ERROR: App bindings not loaded!');
            console.error('[Connect] App is:', App);
            console.error('[Connect] App type:', typeof App);
            console.error('========================================');
            throw new Error('App bindings not loaded. App is: ' + typeof App);
        }
        
        if (typeof App.GetVersion !== 'function') {
            throw new Error('Backend service not available.');
        }
        const version = await App.GetVersion();
        await logToBackend('INFO', 'Backend connected, version ' + version);
        
        // Update status
        statusEl.textContent = 'Connected';
        statusEl.style.color = '#4CAF50';
        
        // Check if first run
        let isFirstRun = false;
        try {
            if (typeof App.CheckFirstRun === 'function') {
                isFirstRun = await App.CheckFirstRun();
            } else {
                console.warn('[Connect] CheckFirstRun method not available, assuming not first run');
            }
        } catch (error) {
            console.error('[Connect] Error checking first run:', error);
            // Assume not first run if check fails
        }
        
        if (isFirstRun) {
            // Clear any cached settings from previous installations
            try {
                localStorage.removeItem(SETTINGS_CACHE_KEY);
                inMemorySettingsCache = null;
            } catch (e) {
                console.warn('[Connect] Failed to clear cached settings:', e);
            }
            showStartupWizard();
        } else {
            // Initialize UI
            await initializeUI();
        }
        
        await logToBackend('INFO', 'Backend connection completed successfully');
    } catch (error) {
        console.error('========================================');
        console.error('[Connect] ===== Backend connection FAILED =====');
        console.error('[Connect] Error name:', error.name);
        console.error('[Connect] Error message:', error.message);
        console.error('[Connect] Error stack:', error.stack);
        console.error('[Connect] Full error:', error);
        console.error('[Connect] App state:', App);
        console.error('[Connect] This will trigger initializeUIWithCache()');
        console.error('========================================');
        statusEl.textContent = 'Connection error: ' + (error.message || 'Unknown error');
        statusEl.style.color = '#f44336';
        
        // Log error to backend
        await logToBackend('ERROR', `Backend connection failed: ${error.message || 'Unknown error'}`);
        
        // Try to load from cache as fallback
        await initializeUIWithCache();
        throw error; // Re-throw so caller knows it failed
    }
}

// Initialize UI components
async function initializeUI() {
    await logToBackend('INFO', '[InitializeUI] Starting UI initialization');
    
    // Hide loading overlay and show app
    const loadingOverlay = document.getElementById('loading-overlay');
    if (loadingOverlay) {
        loadingOverlay.style.display = 'none';
    }
    const appContainer = document.getElementById('app');
    if (appContainer) {
        appContainer.style.display = 'block';
    }
    
    try {
        // Check if App is available (should always be available since window is created after backend is ready)
        
        if (!App || typeof App.GetEnabledTickers !== 'function') {
            const errorMsg = '[InitializeUI] CRITICAL ERROR: App.GetEnabledTickers not available - This is why tickers are not showing!';
            console.error('========================================');
            console.error(errorMsg);
            console.error('[InitializeUI] App:', App);
            console.error('[InitializeUI] App type:', typeof App);
            console.error('[InitializeUI] App keys:', App ? Object.keys(App) : 'N/A');
            console.error('========================================');
            
            // Log to backend terminal
            await logToBackend('ERROR', errorMsg);
            await logToBackend('ERROR', `App: ${App ? 'exists' : 'null'}, GetEnabledTickers: ${typeof App?.GetEnabledTickers}, App keys: ${App ? Object.keys(App).join(', ') : 'N/A'}`);
            // Show error message in table
            const tbody = document.getElementById('ticker-table-body');
            if (tbody) {
                tbody.innerHTML = '<tr><td colspan="9" style="text-align: center; color: #f44336;">Backend error - please restart the application</td></tr>';
                console.error('[InitializeUI] Set error message in table');
            } else {
                console.error('[InitializeUI] ERROR: ticker-table-body element not found!');
            }
            return;
        }
        
        // Get enabled tickers
        let tickers = await App.GetEnabledTickers();
        cachedEnabledTickers = tickers; // seed the 1s-loop cache
        
        // Fetch settings even when the ticker list is empty: the time display
        // and market countdown read the local cache, and a fresh install has no
        // cache until something writes it.
        try {
            const settings = await App.GetSettings();
            if (settings) {
                saveSettingsToCache(settings);
                if (tickers && tickers.length > 0 && settings.TickerOrder && settings.TickerOrder.length > 0) {
                    tickers = sortTickersByOrder(tickers, settings.TickerOrder);
                }
            }
        } catch (e) {
            console.warn('[InitializeUI] Could not load settings, using cache/defaults:', e);
        }
        
        // The date selector and header/live loops do not depend on a non-empty
        // ticker list. Start them before the empty-tickers return; otherwise an
        // install with every ticker disabled keeps "Loading dates..." forever
        // and never polls the health, backfill or incomplete badges.
        await initializeDateSelector();
        await logToBackend('INFO', '[InitializeUI] Date selector initialized');
        startPeriodicUpdates();

        if (!tickers || tickers.length === 0) {
            console.warn('[InitializeUI] WARNING: No enabled tickers found');
            console.warn('[InitializeUI] This is why the table is empty!');
            const tbody = document.getElementById('ticker-table-body');
            if (tbody) {
                tbody.innerHTML = '<tr><td colspan="9" style="text-align: center; color: #ff9800;">No tickers enabled. Please configure tickers in Settings.</td></tr>';
            } else {
                console.error('[InitializeUI] ERROR: ticker-table-body element not found!');
            }
            return;
        }
        
        await logToBackend('INFO', `[InitializeUI] Initializing ticker table with ${tickers.length} tickers`);
        // Initialize ticker table
        initializeTickerTable(tickers);
        await logToBackend('INFO', '[InitializeUI] Ticker table initialized');
        
    } catch (error) {
        console.error('========================================');
        console.error('[InitializeUI] ===== UI initialization FAILED =====');
        console.error('[InitializeUI] Error name:', error.name);
        console.error('[InitializeUI] Error message:', error.message);
        console.error('[InitializeUI] Error stack:', error.stack);
        console.error('[InitializeUI] Full error:', error);
        console.error('========================================');
        const tbody = document.getElementById('ticker-table-body');
        if (tbody) {
            tbody.innerHTML = `<tr><td colspan="9" style="text-align: center; color: #f44336;">Error loading tickers: ${error.message}</td></tr>`;
        } else {
            console.error('[InitializeUI] ERROR: ticker-table-body element not found!');
        }
    }
}

// Initialize ticker table
function initializeTickerTable(tickers) {
    const tbody = document.getElementById('ticker-table-body');
    
    // NOTE: We no longer register/unregister tickers for the main table
    // RegisterTickerDisplay/UnregisterTickerDisplay is only for CHART WINDOWS
    // This ensures only tickers with open charts get high priority polling
    
    tbody.innerHTML = '';
    
    tickers.forEach(ticker => {
        const row = document.createElement('tr');
        row.id = `ticker-row-${ticker}`;
        row.dataset.ticker = ticker;
        row.draggable = true;
        row.style.cursor = 'pointer';
        row.title = `Click to open chart for ${ticker}`;
        row.innerHTML = `
            <td class="drag-cell"><span class="drag-handle" title="Drag to reorder">☰</span></td>
            <td><strong>${ticker}</strong></td>
            <td id="${ticker}-spot">-</td>
            <td id="${ticker}-zero-gamma">-</td>
            <td id="${ticker}-pos-gamma">-</td>
            <td id="${ticker}-neg-gamma">-</td>
            <td id="${ticker}-net">-</td>
            <td id="${ticker}-last-update">-</td>
            <td class="open-cell"><button class="chart-btn" data-ticker="${ticker}">Chart</button><button class="chart-btn profile-open-btn" data-ticker="${ticker}">Profile</button></td>
        `;
        
        // Add click handler to open chart
        row.addEventListener('click', (e) => {
            // Don't trigger if clicking the button or drag handle
            if (e.target.tagName !== 'BUTTON' && !e.target.classList.contains('drag-handle')) {
                openChart(ticker);
            }
        });
        
        // Button click handler
        const btn = row.querySelector('.chart-btn:not(.profile-open-btn)');
        if (btn) {
            btn.addEventListener('click', (e) => {
                e.stopPropagation();
                openChart(ticker);
            });
        }
        const profileBtn = row.querySelector('.profile-open-btn');
        if (profileBtn) {
            profileBtn.addEventListener('click', (e) => {
                e.stopPropagation();
                openProfile(ticker);
            });
        }
        
        // Drag event handlers for reordering
        row.addEventListener('dragstart', (e) => {
            row.classList.add('dragging');
            e.dataTransfer.effectAllowed = 'move';
            e.dataTransfer.setData('text/plain', ticker);
        });
        
        row.addEventListener('dragend', () => {
            row.classList.remove('dragging');
            // Remove drag-over class from all rows
            tbody.querySelectorAll('tr').forEach(r => r.classList.remove('drag-over'));
        });
        
        row.addEventListener('dragover', (e) => {
            e.preventDefault();
            e.dataTransfer.dropEffect = 'move';
            const draggingRow = tbody.querySelector('.dragging');
            if (draggingRow && draggingRow !== row) {
                row.classList.add('drag-over');
            }
        });
        
        row.addEventListener('dragleave', () => {
            row.classList.remove('drag-over');
        });
        
        row.addEventListener('drop', (e) => {
            e.preventDefault();
            row.classList.remove('drag-over');
            const draggedTicker = e.dataTransfer.getData('text/plain');
            const draggedRow = tbody.querySelector(`[data-ticker="${draggedTicker}"]`);
            if (draggedRow && draggedRow !== row) {
                // Insert before the drop target
                tbody.insertBefore(draggedRow, row);
                // Save the new order
                saveTickerOrder();
            }
        });
        
        tbody.appendChild(row);
    });
}

// Save ticker order to settings
async function saveTickerOrder() {
    try {
        const tbody = document.getElementById('ticker-table-body');
        const rows = tbody.querySelectorAll('tr[data-ticker]');
        const order = Array.from(rows).map(row => row.dataset.ticker);
        
        // Save only the order. Sending a full snapshot read here could overwrite
        // fields the Settings window saved after this read.
        await App.SaveTickerOrder(order);
        // The order is committed; a reload failure must not report it as lost.
        let settings = null;
        try {
            settings = await App.GetSettings();
        } catch (reloadError) {
            console.error('[Ticker Order] Saved, but reload failed:', reloadError);
        }
        if (settings) {
            saveSettingsToCache(settings);
            broadcastSettings(settings);
        } else {
            // The order is committed; tell other windows even when the reload
            // failed, or a later Settings save can restore the old order. The
            // partial flag keeps chart/profile listeners from treating missing
            // settings fields as defaults.
            broadcastSettings({ TickerOrder: order, partial: true });
        }
    } catch (error) {
        console.error('[Ticker Order] Error saving order:', error);
        setAppStatus('Ticker order was not saved', true);
    }
}

// Let other windows (the open Settings window) pick up the saved ticker order
// without leaking the API keys through the cache/broadcast payload.
function broadcastSettings(settings) {
    try {
        const channel = new BroadcastChannel('market-terminal-settings');
        channel.postMessage({ type: 'settings-updated', settings: settingsWithoutKey(settings) });
        channel.close();
    } catch (e) {}
}

// Sort tickers by saved order, putting unordered tickers at the end
function sortTickersByOrder(tickers, savedOrder) {
    if (!savedOrder || savedOrder.length === 0) {
        return tickers;
    }
    
    const orderMap = new Map();
    savedOrder.forEach((ticker, index) => {
        orderMap.set(ticker, index);
    });
    
    return [...tickers].sort((a, b) => {
        const orderA = orderMap.has(a) ? orderMap.get(a) : savedOrder.length + tickers.indexOf(a);
        const orderB = orderMap.has(b) ? orderMap.get(b) : savedOrder.length + tickers.indexOf(b);
        return orderA - orderB;
    });
}

// Resize main window to fit ticker count
// Load settings UI (doesn't require backend - uses provided settings object)
// Periodic updates interval
let periodicUpdateInterval = null;
// Market date rollover check: when user is viewing "today", advance to new date after rollover (e.g. market open)
let marketDateRolloverInterval = null;

// Cached enabled-tickers list: seeded at init and refreshed on settings save,
// so the 1s update loop doesn't ask the backend for it on every tick
let cachedEnabledTickers = null;

async function getEnabledTickersCached() {
    if (cachedEnabledTickers === null) {
        cachedEnabledTickers = await App.GetEnabledTickers();
    }
    return cachedEnabledTickers;
}

// Start periodic updates
// Re-read enabled tickers from the backend and rebuild the main table. Called
// when the settings window broadcasts a change so the table reflects it live.
async function refreshTickersFromSettings() {
    if (!App || typeof App.GetEnabledTickers !== 'function') return;
            try {
                let enabledTickers = await App.GetEnabledTickers();
        cachedEnabledTickers = enabledTickers;
        const settings = await App.GetSettings();
        if (settings && settings.TickerOrder && settings.TickerOrder.length > 0) {
                        enabledTickers = sortTickersByOrder(enabledTickers, settings.TickerOrder);
                    }
        if (enabledTickers && enabledTickers.length > 0) {
                    initializeTickerTable(enabledTickers);
            startPeriodicUpdates();
                } else {
                    const tbody = document.getElementById('ticker-table-body');
                    if (tbody) {
                        tbody.innerHTML = '<tr><td colspan="9" style="text-align: center; color: #ff9800;">No tickers enabled. Please configure tickers in Settings.</td></tr>';
                    }
                }
    } catch (e) {
        console.warn('[Main] Failed to refresh tickers after settings change:', e);
    }
}

// Feed and write health: the counters D1/MGT-003 already keep, aged against the
// server clock and shown in the header. A stalled feed or a failed write is red
// without anyone opening a log.
async function updateFeedHealth() {
    let payload = null;
    try {
        const res = await boundedFetch('/api/health', {}, 5000);
        if (res.ok) payload = await res.json();
    } catch (e) {}
    const chip = document.getElementById('feed-health-chip');
    if (!chip) return;
    const d = describeHealth(payload);
    chip.className = 'header-chip' + (d.level ? ' ' + d.level : '');
    chip.textContent = d.text;
    chip.title = d.title;
}

let headerStatusBusy = false;

// Update the header's API request counter and backfill chip.
async function updateHeaderStatus() {
    // Serialize the polls: out-of-order responses used to overwrite newer chips.
    if (headerStatusBusy) return;
    headerStatusBusy = true;
    try {
    try {
        const res = await boundedFetch('/api/request-count', {}, 5000);
        if (res.ok) {
            const d = await res.json();
            const b = document.querySelector('#request-counter b');
            if (b) b.textContent = (d.count ?? 0).toLocaleString('en-US');
        }
    } catch (e) {}
    await updateFeedHealth();
    try {
        const res = await boundedFetch('/api/backfill-status', {}, 5000);
        if (res.ok) {
            const d = await res.json();
            const chip = document.getElementById('backfill-chip');
            if (!chip || !d) return;
            const progress = `tickers=${d.tickers ?? 0} requests=${d.requests ?? 0} rows=${d.scalars ?? 0} ladders=${d.ladders ?? 0}`;
            if (d.paused) {
                // M3: recovery is held by the disk floor. Say so, and say it
                // resumes by itself, so nobody reads the idle chip as "done".
                const free = (d.free_gb ?? 0).toFixed(1);
                chip.className = 'header-chip err';
                chip.textContent = `Recovery paused: ${free} GB free`;
                chip.title = `${d.pause_reason || 'free space is below the floor'}. Intraday gap fill and the majors catch-up resume automatically when space returns. No data was deleted.`;
            } else if (d.running) {
                chip.className = 'header-chip pending';
                chip.textContent = `Backfill: ${d.phase || 'running'}…`;
                chip.title = `${progress} — running (click to open the log)`;
            } else if (d.busy) {
                chip.className = 'header-chip pending';
                chip.textContent = 'Backfill: busy';
                chip.title = `Another recovery process owns the archive pass. ${d.last_error || ''} (click to open the log)`;
            } else if (d.last_error) {
                chip.className = 'header-chip err';
                chip.textContent = 'Backfill: error';
                chip.title = `${d.last_error} (click to open the log)`;
            } else if ((d.deferred ?? 0) > 0) {
                chip.className = 'header-chip pending';
                chip.textContent = 'Backfill: waiting';
                chip.title = `${d.deferred} ticker-day(s) in retry backoff — ${progress} (click to open the log)`;
            } else if (d.phase && d.phase !== 'idle') {
                if ((d.recovered ?? 0) === 0) {
                    // A pass can complete without writing rows (already settled,
                    // or an intraday route the account cannot use). Do not paint
                    // that as a green "recovered" result.
                    chip.className = 'header-chip';
                    chip.textContent = `Backfill: ${d.phase} checked`;
                    chip.title = `${progress} — no rows added (click to open the log)`;
                } else {
                    chip.className = 'header-chip ok';
                    chip.textContent = `Backfill: ${d.date || d.phase} recovered`;
                    chip.title = `${progress} (click to open the log)`;
                }
            } else {
                chip.className = 'header-chip';
                chip.textContent = 'Backfill: idle';
                chip.title = 'No recovery pass has run this session. Click to open the log.';
            }
        }
    } catch (e) {}
    // The backfill chip shows the current/last pass; this badge shows the
    // retained days that are not complete, so a capped day from yesterday stays
    // visible after today's pass runs.
    await updateIncompleteBadge(document.getElementById('incomplete-chip'), boundedFetch);
    } finally {
        headerStatusBusy = false;
    }
}

let headerStatusInterval = null;

function startPeriodicUpdates() {
    // Clear existing interval if any
    if (periodicUpdateInterval) {
        clearInterval(periodicUpdateInterval);
        periodicUpdateInterval = null;
    }
    if (marketDateRolloverInterval) {
        clearInterval(marketDateRolloverInterval);
        marketDateRolloverInterval = null;
    }
    
    // Update every 1 second to reflect high-priority ticker updates
    periodicUpdateInterval = setInterval(async () => {
        await updateTickerData();
    }, 1000);

    // Header counter + backfill chip (separate cadence, cheap)
    if (!headerStatusInterval) {
        updateHeaderStatus();
        headerStatusInterval = setInterval(updateHeaderStatus, 3000);
    }
    
    // Check for market date rollover every 60s (e.g. app started before open; after 8:30 AM ET we should show today)
    marketDateRolloverInterval = setInterval(async () => {
        if (selectedDate === null || lastKnownMarketDate === null) return;
        if (selectedDate !== lastKnownMarketDate) return; // user is viewing a past date, don't auto-advance
        try {
            const currentMarketDate = await fetchMarketDate();
            if (!currentMarketDate) return;
            if (currentMarketDate === selectedDate) return; // no rollover
            // Market date rolled over (e.g. new day at 8:30 AM ET); switch to new date and refresh list
            lastKnownMarketDate = currentMarketDate;
            selectedDate = currentMarketDate;
            await loadAvailableDates();
            // Ensure dropdown and state show the new date (loadAvailableDates may have picked another if new date wasn't in list yet)
            selectedDate = currentMarketDate;
            const dateSelector = document.getElementById('date-selector');
            if (dateSelector) {
                for (let i = 0; i < dateSelector.options.length; i++) {
                    if (dateSelector.options[i].value === currentMarketDate) {
                        dateSelector.selectedIndex = i;
                        break;
                    }
                }
            }
            await updateTickerData();
        } catch (e) {
            // ignore
        }
    }, 60000);
    
    // Initial update
    updateTickerData();
}

// Update ticker data (parallelized for performance)
const loggedNoData = new Set();

let tickerUpdateGeneration = 0;
let tickerUpdateBusy = false;
let tickerUpdateQueued = false;

async function updateTickerData() {
    // One poll in flight: a batch slower than the 1 s timer used to be
    // superseded by every next tick, so the table never updated. A request
    // arriving while busy queues exactly one follow-up, so a date change is
    // rendered as soon as the current batch finishes.
    if (tickerUpdateBusy) { tickerUpdateQueued = true; return; }
    tickerUpdateBusy = true;
    try {
    const generation = ++tickerUpdateGeneration;
    try {
        const tickers = await getEnabledTickersCached();
        // Determine which date to use for loading data
        let dateStr = selectedDate;
        const viewingToday = (selectedDate === lastKnownMarketDate);
        const useBackendToday = !dateStr || viewingToday;

        if (!dateStr) {
            try {
                const fetched = await fetchMarketDate();
                if (fetched) {
                    dateStr = fetched;
                    lastKnownMarketDate = fetched;
                } else {
                    dateStr = new Date().toISOString().split('T')[0];
                }
            } catch (error) {
                console.warn('[UpdateTickerData] Failed to get market date, using today:', error);
                dateStr = new Date().toISOString().split('T')[0];
            }
        }
        // Note: when viewing "today", market-date rollover is handled by the
        // 60s marketDateRolloverInterval - no per-second fetch here.

        // When showing "today", pass "" so backend resolves current market date at request time (rollover without restart)
        const dateStrForRequest = useBackendToday ? '' : dateStr;
        // Fetch all tickers in parallel for better performance
        const promises = tickers.map(ticker => 
            App.GetTickerData(ticker, dateStrForRequest)
                .then(data => ({ ticker, data, error: null }))
                .catch(error => ({ ticker, data: null, error }))
        );
        
        // Wait for all requests to complete
        const results = await Promise.all(promises);
        if (generation !== tickerUpdateGeneration) {
            return;
        }
        
        // Process results
        results.forEach(({ ticker, data, error }) => {
            if (error) {
                console.error(`Error loading data for ${ticker}:`, error);
                clearTickerRow(ticker);
                const row = document.getElementById(`${ticker}-spot`);
                if (row) {
                    row.textContent = 'Error';
                    row.title = error.message;
                }
            } else if (data && data.timestamp && Array.isArray(data.timestamp) && data.timestamp.length > 0) {
                updateTickerRow(ticker, data);
            } else {
                const noDataKey = ticker + '|' + (dateStrForRequest === '' ? 'today' : dateStr);
                if (!loggedNoData.has(noDataKey)) {
                    loggedNoData.add(noDataKey);
                }
                clearTickerRow(ticker);
                const row = document.getElementById(`${ticker}-spot`);
                if (row) {
                    row.textContent = 'No data';
                    row.title = '';
                }
            }
        });
    } catch (error) {
        console.error('Error updating ticker data:', error);
    }
    } finally {
        tickerUpdateBusy = false;
        if (tickerUpdateQueued) {
            tickerUpdateQueued = false;
            updateTickerData();
        }
    }
}

// Clear every value cell for a ticker when a fetch fails or the selected day
// has no rows. Leaving yesterday's numbers under an error/No-data spot cell
// makes the row look like mixed-date data.
function clearTickerRow(ticker) {
    for (const id of ['zero-gamma', 'pos-gamma', 'neg-gamma', 'net']) {
        setCell(`${ticker}-${id}`, null, null);
    }
    setCell(`${ticker}-spot`, null, null);
    const lastUpdate = document.getElementById(`${ticker}-last-update`);
    if (lastUpdate) {
        lastUpdate.textContent = '-';
        lastUpdate.title = '';
    }
}

// Update ticker row in table
function updateTickerRow(ticker, data) {
    // NOTE: Do NOT register tickers here - RegisterTickerDisplay is only for CHART WINDOWS
    // The main table rows should NOT be treated as "displayed" for priority scheduling
    // Chart windows call RegisterTickerDisplay when opened via OpenChartWindow
    
    const spot = getLatestValue(data, 'spot');
    const zeroGamma = getLatestValue(data, 'zero_gamma');
    const posGamma = getLatestValue(data, 'major_pos_vol');
    const negGamma = getLatestValue(data, 'major_neg_vol');
    const netGamma = computeNetGamma(spot, posGamma, negGamma);

    // Each field carries its own as-of time. A value older than three polling
    // intervals is greyed with its age so a stale number is not read as live;
    // "—" means no recent value at all.
    const spotAge = asOfAgeSeconds(data, 'spot');
    const posAge = asOfAgeSeconds(data, 'major_pos_vol');
    const negAge = asOfAgeSeconds(data, 'major_neg_vol');
    setCell(`${ticker}-spot`, spot, spotAge);
    setCell(`${ticker}-zero-gamma`, zeroGamma, asOfAgeSeconds(data, 'zero_gamma'));
    setCell(`${ticker}-pos-gamma`, posGamma, posAge);
    setCell(`${ticker}-neg-gamma`, negGamma, negAge);
    // Net is derived from spot and the two majors: it is only as fresh as its
    // oldest input, so grey it whenever any of them is stale (M2).
    const netAge = staleAge([spotAge, posAge, negAge]);
    setCell(`${ticker}-net`, netGamma, netAge);
    
    // Get API timestamp from data (when the data was actually collected).
    // The table can be rebuilt by a settings broadcast while this update is
    // in flight, so the row (and its cells) may already be gone.
    const lastUpdate = document.getElementById(`${ticker}-last-update`);
    if (lastUpdate) {
        const timestamps = data.timestamp;
        if (timestamps && Array.isArray(timestamps) && timestamps.length > 0) {
            const latestTimestamp = timestamps[timestamps.length - 1];
            // Convert Unix timestamp (seconds) to readable time
            const date = new Date(latestTimestamp * 1000);
            lastUpdate.textContent = formatTimeForDisplay(date);
        } else {
            // Fallback to current time if no timestamp available
            lastUpdate.textContent = formatTimeForDisplay(new Date());
        }
    }
}

// Get latest value from data array
function getLatestValue(data, field) {
    if (!data[field] || !Array.isArray(data[field]) || data[field].length === 0) {
        return null;
    }
    const values = data[field];
    return values[values.length - 1];
}

// Age in seconds of a field's own value, from "<field>_asof", or null when the
// field has no value or no as-of time.
function asOfAgeSeconds(data, field) {
    const asof = data[field + '_asof'];
    if (!Array.isArray(asof) || asof.length === 0 || asof[0] == null) {
        return null;
    }
    const ts = Number(asof[0]);
    if (!Number.isFinite(ts)) {
        return null;
    }
    return Math.max(0, Math.round(Date.now() / 1000 - ts));
}

// The age a derived value inherits from its inputs: the oldest known age, so a
// derived cell is grey whenever any input is. A missing age is ignored here
// because the derived value itself is then null.
function staleAge(ages) {
    let oldest = null;
    for (const age of ages) {
        if (typeof age !== 'number') continue;
        if (oldest === null || age > oldest) oldest = age;
    }
    return oldest;
}

// Write a value into a table cell, or "—" when the field is null. A stale value
// is greyed, but its age goes in the tooltip, not the cell text: the Last
// Update column is the one place a time belongs in the row.
function setCell(elementId, value, ageSeconds) {
    const cell = document.getElementById(elementId);
    if (!cell) {
        return;
    }
    const view = cellView(value, ageSeconds, formatNumber);
    cell.textContent = view.text;
    cell.title = view.title;
    cell.className = view.stale ? 'stale' : '';
}

// Format number for display
function formatNumber(value) {
    if (value === null || value === undefined) {
        return '-';
    }
    if (typeof value === 'number') {
        return value.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 });
    }
    return String(value);
}

// Today stays empty so the window resolves the session date on each read.
// A historical selection is pinned to that calendar day.
function windowDateArg() {
    if (!selectedDate || selectedDate === lastKnownMarketDate) {
        return '';
    }
    return selectedDate;
}

// Open chart for a ticker in a new window
async function openChart(ticker) {
    try {
        
        if (!App.OpenChartWindow) {
            throw new Error('OpenChartWindow method not found in App service. Try restarting the application.');
        }
        
        await App.OpenChartWindow(ticker, windowDateArg());
    } catch (error) {
        console.error(`Error opening chart for ${ticker}:`, error);
        alert(`Error opening chart: ${error.message}`);
    }
}

// Open a profile-only window. The chart for this ticker stays as it is.
async function openProfile(ticker) {
    try {
        if (!App.OpenProfileWindow) {
            throw new Error('OpenProfileWindow method not found. Restart the application to load it.');
        }
        await App.OpenProfileWindow(ticker, windowDateArg());
    } catch (error) {
        console.error(`Error opening profile for ${ticker}:`, error);
        alert(`Error opening profile: ${error.message}`);
    }
}

// Initialize date selector
async function initializeDateSelector() {
    const dateSelector = document.getElementById('date-selector');
    const todayBtn = document.getElementById('today-btn');
    
    if (!dateSelector) {
        console.error('[Date Selector] date-selector element not found');
        return;
    }
    
    // Load available dates
    await loadAvailableDates();
    
    // Set up change handler
    dateSelector.addEventListener('change', async (e) => {
        const index = e.target.selectedIndex;
        if (index >= 0) {
            const option = e.target.options[index];
            const dateStr = option.value;
            if (dateStr) {
                await onDateChanged(dateStr);
            }
        }
    });
    
    // Set up Today button
    if (todayBtn) {
        todayBtn.addEventListener('click', async () => {
            await setDateToToday();
        });
    }
}

// Load available dates from backend
async function loadAvailableDates() {
    const dateSelector = document.getElementById('date-selector');
    if (!dateSelector) return;
    
    try {
        dateSelector.innerHTML = '<option>Loading dates...</option>';
        
        const response = await fetch('/api/available-dates');
        if (!response.ok) {
            throw new Error(`HTTP ${response.status}: ${response.statusText}`);
        }
        
        const dates = await response.json();
        
        // Get current market date for comparison
        let todayStr = null;
        try {
            todayStr = await fetchMarketDate();
        } catch (error) {
            console.warn('[Date Selector] Failed to get market date:', error);
        }
        
        // Clear and populate dropdown
        dateSelector.innerHTML = '';
        
        if (dates.length === 0) {
            dateSelector.innerHTML = '<option>No dates available</option>';
            selectedDate = null;
            return;
        }
        
        dates.forEach(dateStr => {
            const option = document.createElement('option');
            option.value = dateStr;
            
            // Format date as "MM/DD/YYYY"
            const [year, month, day] = dateStr.split('-');
            const formattedDate = `${month}/${day}/${year}`;
            
            // Add "(Today)" suffix if it's today
            if (dateStr === todayStr) {
                option.textContent = `${formattedDate} (Today)`;
            } else {
                option.textContent = formattedDate;
            }
            
            dateSelector.appendChild(option);
        });
        
        // Select today by default if available, otherwise select first (newest) date
        let defaultIndex = 0;
        if (todayStr) {
            for (let i = 0; i < dates.length; i++) {
                if (dates[i] === todayStr) {
                    defaultIndex = i;
                    break;
                }
            }
        }
        
        dateSelector.selectedIndex = defaultIndex;
        selectedDate = dates[defaultIndex];
        // Track "today" so we can auto-advance when market date rolls over (e.g. at market open)
        // If todayStr is null (fetch failed), treat selected date as "today" so we still use live date when available
        lastKnownMarketDate = todayStr || selectedDate;
        
        
        // Trigger initial date change to load data
        await onDateChanged(selectedDate);
        
    } catch (error) {
        console.error('[Date Selector] Error loading dates:', error);
        dateSelector.innerHTML = '<option>Error loading dates</option>';
        selectedDate = null;
    }
}

// Handle date change
async function onDateChanged(dateStr) {
    selectedDate = dateStr;
    // Invalidate any in-flight poll: its result belongs to the old date and
    // must not paint under the new selection. The call below queues a refresh
    // if the poll is still busy.
    tickerUpdateGeneration++;
    // Refresh ticker table with new date
    await updateTickerData();
}

// Set date selector to today
async function setDateToToday() {
    try {
        const todayStr = await fetchMarketDate();
        if (!todayStr) {
            throw new Error('Failed to get market date');
        }
        lastKnownMarketDate = todayStr;
        selectedDate = todayStr;

        const dateSelector = document.getElementById('date-selector');
        if (!dateSelector) return;

        // Refresh date list first (backend always includes current market date now)
        await loadAvailableDates();

        // Ensure today is selected (list may have been rebuilt by loadAvailableDates)
        for (let i = 0; i < dateSelector.options.length; i++) {
            if (dateSelector.options[i].value === todayStr) {
                dateSelector.selectedIndex = i;
                selectedDate = todayStr;
                await updateTickerData();
                return;
            }
        }

        // If today still not in dropdown, add it and select (fallback)
        const option = document.createElement('option');
        option.value = todayStr;
        const [y, m, d] = todayStr.split('-');
        option.textContent = `${m}/${d}/${y} (Today)`;
        dateSelector.insertBefore(option, dateSelector.options[0]);
        dateSelector.selectedIndex = 0;
        selectedDate = todayStr;
        await updateTickerData();
    } catch (error) {
        console.error('[Date Selector] Error setting to today:', error);
    }
}

// Show startup wizard
function showStartupWizard() {
    // Hide loading overlay
    const loadingOverlay = document.getElementById('loading-overlay');
    if (loadingOverlay) {
        loadingOverlay.style.display = 'none';
    }
    
    // Show the app container (needed for the modal to be visible)
    const appContainer = document.getElementById('app');
    if (appContainer) {
        appContainer.style.display = 'block';
    }
    
    const wizardModal = document.getElementById('startup-wizard-modal');
    if (!wizardModal) {
        console.error('Startup wizard modal not found');
        return;
    }
    
    // Show modal - ensure it's visible
    wizardModal.removeAttribute('hidden');
    wizardModal.style.display = 'block';
    wizardModal.style.visibility = 'visible';
    wizardModal.style.opacity = '1';
    wizardModal.style.pointerEvents = 'auto';
    const wizardKey = document.getElementById('wizard-api-key');
    if (wizardKey) wizardKey.focus();
    trapModalFocus(wizardModal, null);
    
    // Handle wizard completion - use addEventListener to avoid multiple handlers
    const completeBtn = document.getElementById('wizard-complete');
    if (completeBtn) {
        // Remove any existing listeners by replacing the button
        const newCompleteBtn = completeBtn.cloneNode(true);
        completeBtn.parentNode.replaceChild(newCompleteBtn, completeBtn);
        
        // Get reference to the new button
        const btn = document.getElementById('wizard-complete');
        btn.addEventListener('click', async () => {
            try {
                const apiKey = document.getElementById('wizard-api-key').value.trim();
                const tiers = [];
                if (document.getElementById('wizard-tier-classic').checked) tiers.push('classic');
                if (document.getElementById('wizard-tier-state').checked) tiers.push('state');
                if (document.getElementById('wizard-tier-orderflow').checked) tiers.push('orderflow');
                
                if (!apiKey) {
                    alert('Please enter your API key');
                    return;
                }
                
                if (tiers.length === 0) {
                    alert('Please select at least one subscription tier');
                    return;
                }
                
                // Disable button during setup
                btn.disabled = true;
                btn.textContent = 'Saving...';
                
                
                if (apiKey.length === 0) {
                    console.error('ERROR: API key is empty before calling CompleteSetup!');
                    alert('API key cannot be empty!');
                    btn.disabled = false;
                    btn.textContent = 'Save & Continue';
                    return;
                }
                
                // Complete setup (use default tickers)
                try {
                    const result = await App.CompleteSetup(apiKey, tiers, []);
                } catch (setupError) {
                    console.error('Setup error:', setupError);
                    alert('Error completing setup: ' + (setupError.message || String(setupError)));
                    btn.disabled = false;
                    btn.textContent = 'Save & Continue';
                    return;
                }
                
                // Close modal IMMEDIATELY - don't wait for verification
                wizardModal.style.display = 'none';
                wizardModal.style.visibility = 'hidden';
                wizardModal.style.opacity = '0';
                wizardModal.style.pointerEvents = 'none';
                wizardModal.setAttribute('hidden', 'true');
                
                // Also hide the modal content
                const modalContent = wizardModal.querySelector('.modal-content');
                if (modalContent) {
                    modalContent.style.display = 'none';
                }
                
                // Force a reflow
                void wizardModal.offsetHeight;
                
                // Initialize UI immediately
                try {
                    await initializeUI();
                } catch (uiError) {
                    console.error('Error initializing UI:', uiError);
                    alert('Setup completed but there was an error initializing the UI: ' + (uiError.message || String(uiError)));
                }
            } catch (error) {
                console.error('Error completing setup:', error);
                alert('Error completing setup: ' + error.message);
                // Re-enable button on error
                btn.disabled = false;
                btn.textContent = 'Save & Continue';
            }
        });
    }
    
    // Allow closing by clicking outside (on backdrop)
    wizardModal.addEventListener('click', (e) => {
        if (e.target === wizardModal) {
            // Don't allow closing by clicking outside during first run
            // User must complete setup
        }
    });
}
