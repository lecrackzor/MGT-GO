// Main-window table cell rendering.
//
// The Last Update column is the one place a time is shown in a row. A value
// cell keeps only its number; when the field's own as-of time is old enough to
// matter, the age moves to the cell's tooltip instead of being appended under
// every data point.

export const STALE_AFTER_SECONDS = 15; // 3 x a ~5 s refreshed row; the server also drops >15 min fallbacks

// A compact age label: 45s, 12m, 1h05m.
export function formatAgeLabel(seconds) {
    if (seconds < 60) return `${seconds}s`;
    const m = Math.floor(seconds / 60);
    if (m < 60) return `${m}m`;
    const h = Math.floor(m / 60);
    const rem = m % 60;
    return rem ? `${h}h${String(rem).padStart(2, '0')}m` : `${h}h`;
}

export function isStale(ageSeconds) {
    return typeof ageSeconds === 'number' && ageSeconds > STALE_AFTER_SECONDS;
}

// cellView resolves one value cell to its text and tooltip. formatValue is the
// caller's number formatter, kept out so this module stays pure.
export function cellView(value, ageSeconds, formatValue) {
    if (value === null || value === undefined) {
        return { text: '—', title: '', stale: false };
    }
    const stale = isStale(ageSeconds);
    return {
        text: formatValue(value),
        title: stale ? `Reported ${formatAgeLabel(ageSeconds)} ago` : '',
        stale: stale,
    };
}
