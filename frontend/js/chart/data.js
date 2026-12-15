import { logToBackend } from '../shared/logging.js';

// Optimize data points if dataset is too large for performance.
// When over maxPoints we keep the last maxPoints only (sliding window) so that
// existing points never change when new data arrives - charts stay immutable.
// Returns a shallow copy so callers never mutate the cache.
export async function optimizeDataPoints(data, maxPoints = 30000) {
    if (!data.timestamp || data.timestamp.length === 0) {
        return data;
    }
    const len = data.timestamp.length;
    if (len <= maxPoints) {
        const copy = {};
        for (const key in data) {
            copy[key] = Array.isArray(data[key]) ? data[key].slice(0) : data[key];
        }
        return copy;
    }
    const drop = len - maxPoints;
    const trimmed = {};
    for (const key in data) {
        if (Array.isArray(data[key])) {
            trimmed[key] = data[key].slice(drop);
        } else {
            trimmed[key] = data[key];
        }
    }
    await logToBackend('info', `[Chart] Optimized data: ${len} -> ${trimmed.timestamp.length} points (kept last ${maxPoints})`);
    return trimmed;
}

// Function to get market date from backend
export async function getMarketDate(dateFromURL) {
    // First check if date was passed via URL parameter (from date selector)
    if (dateFromURL) {
        await logToBackend('info', `[Chart] Using date from URL parameter: ${dateFromURL}`);
        return dateFromURL;
    }
    
    // Otherwise, get current market date from backend API
    try {
        const response = await fetch('/api/market-date');
        if (response.ok) {
            const data = await response.json();
            await logToBackend('info', `[Chart] Using market date from API: ${data.date}`);
            return data.date || new Date().toISOString().split('T')[0];
        }
    } catch (error) {
        await logToBackend('warn', `[Chart] Could not fetch market date, using current date: ${error.message || error}`);
    }
    // Fallback to current date
    const fallbackDate = new Date().toISOString().split('T')[0];
    await logToBackend('warn', `[Chart] Using fallback date: ${fallbackDate}`);
    return fallbackDate;
}

// Resolve timezone offset (e.g. "-04:00") for a specific zone/date.
// Uses Intl so DST transitions are handled correctly.
export function getOffsetForZoneAtDate(timeZone, date) {
    const parts = new Intl.DateTimeFormat('en-US', {
        timeZone,
        timeZoneName: 'longOffset',
        year: 'numeric',
        month: '2-digit',
        day: '2-digit',
        hour: '2-digit',
        minute: '2-digit',
        second: '2-digit',
        hour12: false
    }).formatToParts(date);
    const tzPart = parts.find(p => p.type === 'timeZoneName');
    const raw = tzPart && tzPart.value ? tzPart.value : 'GMT-05:00';
    const normalized = raw.replace(/^GMT/, '');
    return /^[-+]\d{2}:\d{2}$/.test(normalized) ? normalized : '-05:00';
}

// Convert an ET wall-clock time (HH:MM) to local HH:MM for today's ET date.
export function convertETClockToLocalHHMM(hour, minute, referenceDate = new Date()) {
    const etDateParts = new Intl.DateTimeFormat('en-CA', {
        timeZone: 'America/New_York',
        year: 'numeric',
        month: '2-digit',
        day: '2-digit'
    }).format(referenceDate); // "YYYY-MM-DD"
    const etOffset = getOffsetForZoneAtDate('America/New_York', referenceDate);
    const etInstant = new Date(`${etDateParts}T${String(hour).padStart(2, '0')}:${String(minute).padStart(2, '0')}:00${etOffset}`);
    return `${String(etInstant.getHours()).padStart(2, '0')}:${String(etInstant.getMinutes()).padStart(2, '0')}`;
}

function etDateForInstant(instant) {
    return new Intl.DateTimeFormat('en-CA', {
        timeZone: 'America/New_York',
        year: 'numeric',
        month: '2-digit',
        day: '2-digit'
    }).format(instant);
}

// Convert an ET wall-clock HH:MM on a specific market date to a Date instant.
// The offset is resolved for that date so historical DST differences are right.
export function etWallTimeInstant(dateStr, hhmm) {
    const [hour, minute] = String(hhmm || '').split(':').map(Number);
    const h = Number.isFinite(hour) ? hour : 9;
    const m = Number.isFinite(minute) ? minute : 30;
    const hh = String(h).padStart(2, '0');
    const mm = String(m).padStart(2, '0');
    const naive = new Date(`${dateStr}T${hh}:${mm}:00Z`);
    const offset = getOffsetForZoneAtDate('America/New_York', naive);
    return new Date(`${dateStr}T${hh}:${mm}:00${offset}`);
}

// Session bounds as absolute instants for a market date and ET clock hours.
export function marketSessionBounds(dateStr, hours) {
    let day = dateStr;
    if (!day || !/^\d{4}-\d{2}-\d{2}$/.test(day)) {
        day = etDateForInstant(new Date());
    }
    return {
        open: etWallTimeInstant(day, (hours && hours.open) || '09:30'),
        close: etWallTimeInstant(day, (hours && hours.close) || '16:00'),
    };
}

const marketHoursETCache = new Map();

// Market open/close ET clock strings for a specific chart date.
export async function getMarketHoursET(dateStr) {
    const key = dateStr || etDateForInstant(new Date());
    if (marketHoursETCache.has(key)) return marketHoursETCache.get(key);
    try {
        const response = await fetch(`/api/market-hours-local?date=${encodeURIComponent(key)}`);
        if (response.ok) {
            const data = await response.json();
            const hours = { open: data.open || '09:30', close: data.close || '16:00' };
            marketHoursETCache.set(key, hours);
            return hours;
        }
    } catch (error) {
        await logToBackend('warn', `[Chart] Could not fetch market hours for ${key}: ${error.message || error}`);
    }
    // Mark the fallback: callers that cache the session close must not treat a
    // failed fetch as an authoritative 16:00 (early-close days differ).
    return { open: '09:30', close: '16:00', fallback: true };
}

// Function to get market hours in local timezone
export async function getMarketHoursLocal() {
    try {
        const response = await fetch('/api/market-hours-local');
        if (response.ok) {
            const data = await response.json();
            await logToBackend('info', `[Chart] Fetched market hours from API (ET): ${data.open} - ${data.close}`);
            const [etOpenHour, etOpenMin] = data.open.split(':').map(Number);
            const [etCloseHour, etCloseMin] = data.close.split(':').map(Number);
            const localOpen = convertETClockToLocalHHMM(etOpenHour, etOpenMin);
            const localClose = convertETClockToLocalHHMM(etCloseHour, etCloseMin);
            // Prefer the server's absolute session instants so a local date
            // that differs from the ET session date still anchors to the right
            // local day.
            const fallbackBounds = marketSessionBounds(etDateForInstant(new Date()), { open: data.open, close: data.close });
            const openAt = typeof data.open_at === 'string' && data.open_at ? data.open_at : fallbackBounds.open.toISOString();
            const closeAt = typeof data.close_at === 'string' && data.close_at ? data.close_at : fallbackBounds.close.toISOString();
            await logToBackend('info', `[Chart] Converted ET to local: ${data.open} ET -> ${localOpen} local, ${data.close} ET -> ${localClose} local`);
            return { open: localOpen, close: localClose, openAt, closeAt };
        }
    } catch (error) {
        await logToBackend('warn', `[Chart] Could not fetch market hours, using defaults: ${error.message || error}`);
    }
    // Fallback: Market hours are 9:30 AM - 4:00 PM ET (DST-aware conversion).
    const localOpen = convertETClockToLocalHHMM(9, 30);
    const localClose = convertETClockToLocalHHMM(16, 0);
    const bounds = marketSessionBounds(etDateForInstant(new Date()), { open: '09:30', close: '16:00' });
    await logToBackend('warn', `[Chart] Using fallback market hours: 09:30 ET -> ${localOpen} local, 16:00 ET -> ${localClose} local`);
    return { open: localOpen, close: localClose, openAt: bounds.open.toISOString(), closeAt: bounds.close.toISOString(), fallback: true };
}

// Function to filter data to a market date's ET session, working in absolute
// instants so timezones where the ET session crosses local midnight work too.
// marketHours are ET clock strings for dateStr; dateStr is the market date.
export async function filterToMarketHours(labels, data, marketHours, dateStr) {
    if (!labels || labels.length === 0) {
        return { labels, data };
    }
    let day = dateStr;
    if (!day || !/^\d{4}-\d{2}-\d{2}$/.test(day)) {
        day = labels[0] ? etDateForInstant(labels[0]) : etDateForInstant(new Date());
    }
    const bounds = marketSessionBounds(day, marketHours || { open: '09:30', close: '16:00' });
    // The backend accepts rows within 60 s of the session edges (clock skew);
    // filter with the same slack or those bars vanish from the chart.
    const SESSION_SLACK_MS = 60 * 1000;
    const marketOpen = new Date(bounds.open.getTime() - SESSION_SLACK_MS);
    const marketClose = new Date(bounds.close.getTime() + SESSION_SLACK_MS);

    // Filter labels and all data arrays.
    const filteredLabels = [];
    const filteredData = {};

    for (const key in data) {
        filteredData[key] = [];
    }

    for (let i = 0; i < labels.length; i++) {
        const labelTime = labels[i] instanceof Date ? labels[i] : new Date(labels[i]);
        if (labelTime >= marketOpen && labelTime <= marketClose) {
            filteredLabels.push(labels[i]);
            for (const key in data) {
                if (Array.isArray(data[key]) && i < data[key].length) {
                    filteredData[key].push(data[key][i]);
                }
            }
        }
    }

    await logToBackend('info', `[Chart] Filtered to ${day} session: ${filteredLabels.length} points (from ${labels.length})`);
    return { labels: filteredLabels, data: filteredData };
}
