// Market-state pill decision, shared by the chart header and its tests.
// It compares the caller's clock with absolute session instants so a local
// date that differs from the ET session date cannot show "Closed" while the
// server reports the session open.

export function marketPillStatus({ nowMs, openMs, closeMs, openFromServer } = {}) {
    const now = Number(nowMs);
    const open = Number(openMs);
    const close = Number(closeMs);
    const hasOpen = Number.isFinite(open);
    const hasClose = Number.isFinite(close);
    if (openFromServer === false) {
        return { state: 'closed', countdownMs: null };
    }
    if (openFromServer === true) {
        if (hasClose && close > now) {
            return { state: 'open', countdownMs: close - now };
        }
        return { state: 'open', countdownMs: null };
    }
    if (hasOpen && now < open) {
        return { state: 'closed', countdownMs: open - now };
    }
    if (hasOpen && hasClose && now >= open && now < close) {
        return { state: 'open', countdownMs: close - now };
    }
    return { state: 'closed', countdownMs: null };
}
