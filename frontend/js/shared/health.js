// Feed health classification, shared by the main window and the chart window.
//
// The backend serves /api/health with the server clock, whether the session is
// open, the writer's per-ticker last_committed/write_errors (D1, MGT-019) and the
// ingest gate's counters (MGT-003). Everything is aged against the server clock,
// so a chart left open overnight or a PC whose clock drifts cannot make a stalled
// feed look fresh.

// A committed sample older than this during an open session is a stalled feed.
// It is three live polling intervals (the 5 s ladder cadence plus slack), the
// same threshold the main table uses for a stale cell.
export const FEED_STALL_SECONDS = 15;

function numberOrNull(value) {
    const n = Number(value);
    return Number.isFinite(n) ? n : null;
}

function sumCounts(map) {
    if (!map || typeof map !== 'object') return 0;
    let total = 0;
    for (const key of Object.keys(map)) {
        const n = numberOrNull(map[key]);
        if (n !== null) total += n;
    }
    return total;
}

function newestCommitted(lastCommitted) {
    let newest = null;
    if (!lastCommitted || typeof lastCommitted !== 'object') return newest;
    for (const key of Object.keys(lastCommitted)) {
        const n = numberOrNull(lastCommitted[key]);
        if (n !== null && (newest === null || n > newest)) newest = n;
    }
    return newest;
}

export function ageLabel(seconds) {
    const s = Math.max(0, Math.round(Number(seconds) || 0));
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    if (m < 60) return `${m}m`;
    const h = Math.floor(m / 60);
    const rem = m % 60;
    return rem ? `${h}h${String(rem).padStart(2, '0')}m` : `${h}h`;
}

function clockSkew(stale) {
    return {
        level: 'err',
        stalled: false,
        text: 'Samples rejected: clock?',
        title: `${stale} sample(s) were rejected as stale. The PC clock may be more than 2 minutes from the vendor's, and every sample is dropped until it is corrected.`,
    };
}

// describeHealth turns one /api/health payload into the chip text the UI shows.
// Callers pass the server clock when they have it, so the age is never computed
// against a drifting local clock.
export function describeHealth(payload, nowSeconds) {
    if (!payload || typeof payload !== 'object') {
        return { level: '', stalled: false, text: 'Feed: —', title: 'No feed health yet.' };
    }
    const now = numberOrNull(nowSeconds) ?? numberOrNull(payload.now);
    if (now === null) {
        return { level: '', stalled: false, text: 'Feed: —', title: 'No server clock in the health payload.' };
    }

    const writer = payload.writer || {};
    const errors = writer.write_errors || {};
    const errorTotal = sumCounts(errors);
    if (errorTotal > 0) {
        const worst = Object.keys(errors)
            .filter((key) => numberOrNull(errors[key]))
            .sort((a, b) => errors[b] - errors[a])
            .slice(0, 2)
            .map((key) => `${key}: ${errors[key]}`)
            .join(', ');
        return {
            level: 'err',
            stalled: false,
            text: `Writes failing: ${errorTotal}`,
            title: `${errorTotal} write error(s)${worst ? ` (${worst})` : ''}. Data after the last successful commit is not on disk.`,
        };
    }

    const ingest = payload.ingest || {};
    const accepted = sumCounts(ingest.accepted);
    const stale = sumCounts(ingest.rejected_stale);
    const lastCommitted = writer.last_committed || {};
    const newest = newestCommitted(lastCommitted);

    if (payload.market_open) {
        if (accepted === 0 && stale > 0) return clockSkew(stale);
        if (newest === null) {
            return {
                level: 'warn',
                stalled: false,
                text: 'Feed: no commits yet',
                title: 'The session is open but no sample has been committed.',
            };
        }
        const age = Math.max(0, Math.round(now - newest));
        if (age > FEED_STALL_SECONDS) {
            return {
                level: 'err',
                stalled: true,
                text: `Feed stalled ${ageLabel(age)}`,
                title: `The newest committed sample is ${ageLabel(age)} old during an open session. The spot readout and profile layers are no longer live.`,
            };
        }
        return {
            level: 'ok',
            stalled: false,
            text: 'Feed: live',
            title: `The newest committed sample is ${age}s old.`,
        };
    }

    if (accepted === 0 && stale > 0) return clockSkew(stale);
    return {
        level: '',
        stalled: false,
        text: 'Feed: closed',
        title: 'No session is open; the feed is expected to be quiet.',
    };
}
