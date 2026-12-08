// Header badge for incomplete ticker-days (B2).
//
// The backfill chip shows the current/last pass, so a capped day from an earlier
// pass is invisible once today's pass runs. /api/ledger-incomplete lists the
// retained days whose ledger record is not complete; this module turns that list
// into one badge: hidden when every retained day is complete, red when any day
// is unsettled, amber when only capped/skipped days remain.

const STATUS_LABELS = {
    unsettled: 'unsettled',
    capped: 'capped',
    skipped: 'skipped',
};

function entriesOf(payload) {
    if (Array.isArray(payload)) return payload;
    if (payload && Array.isArray(payload.incomplete)) return payload.incomplete;
    return [];
}

// describeIncomplete classifies one /api/ledger-incomplete payload into the
// badge the header shows. Pure, so the rendering rule is testable without a DOM.
export function describeIncomplete(payload) {
    const entries = entriesOf(payload);
    if (entries.length === 0) {
        return { hidden: true, level: '', text: '', title: 'All retained days are complete.', entries: [] };
    }
    const unsettled = entries.filter((e) => e && e.status === 'unsettled');
    const level = unsettled.length > 0 ? 'err' : 'warn';
    const title = entries
        .map((e) => `${e.date} ${e.ticker}: ${STATUS_LABELS[e.status] || e.status}${e.reason ? ` (${e.reason})` : ''}`)
        .join('\n');
    return {
        hidden: false,
        level,
        text: `${entries.length} incomplete`,
        title: title || 'Some retained days are incomplete.',
        entries,
    };
}

// applyIncompleteBadge paints one badge element from a payload. It is separate
// from the fetch so both the window and a test can drive it directly.
export function applyIncompleteBadge(el, payload) {
    const view = describeIncomplete(payload);
    if (!el) return view;
    if (view.hidden) {
        el.style.display = 'none';
        el.textContent = '';
        el.className = 'header-chip';
        el.title = '';
        return view;
    }
    el.style.display = '';
    el.className = 'header-chip' + (view.level ? ' ' + view.level : '');
    el.textContent = view.text;
    el.title = `${view.title}\n\nClick to open the log.`;
    return view;
}

// updateIncompleteBadge fetches the route, then paints the badge. A failed fetch
// leaves the badge as it was rather than claiming the ledger is complete.
export async function updateIncompleteBadge(el, fetchImpl = fetch) {
    try {
        const res = await fetchImpl('/api/ledger-incomplete', { cache: 'no-store' });
        if (!res.ok) return null;
        return applyIncompleteBadge(el, await res.json());
    } catch (e) {
        return null;
    }
}
