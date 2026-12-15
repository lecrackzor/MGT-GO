import test from 'node:test';
import assert from 'node:assert';
import { marketPillStatus } from './market_pill.js';

test('market pill opens inside the absolute ET session even when the local date differs', () => {
    const open = Date.parse('2026-03-16T13:30:00Z');
    const close = Date.parse('2026-03-16T20:00:00Z');
    const status = marketPillStatus({
        nowMs: Date.parse('2026-03-16T14:30:00Z'),
        openMs: open,
        closeMs: close,
        openFromServer: true,
    });
    assert.strictEqual(status.state, 'open');
    assert.strictEqual(status.countdownMs, close - Date.parse('2026-03-16T14:30:00Z'));
});

test('market pill trusts server closed flag over the local clock', () => {
    const open = Date.parse('2026-03-16T13:30:00Z');
    const close = Date.parse('2026-03-16T20:00:00Z');
    const status = marketPillStatus({
        nowMs: Date.parse('2026-03-16T14:30:00Z'),
        openMs: open,
        closeMs: close,
        openFromServer: false,
    });
    assert.strictEqual(status.state, 'closed');
    assert.strictEqual(status.countdownMs, null);
});

test('market pill counts down to open before the session and closes after it', () => {
    const open = Date.parse('2026-03-16T13:30:00Z');
    const close = Date.parse('2026-03-16T20:00:00Z');
    const before = marketPillStatus({
        nowMs: Date.parse('2026-03-16T13:00:00Z'),
        openMs: open,
        closeMs: close,
        openFromServer: null,
    });
    assert.strictEqual(before.state, 'closed');
    assert.strictEqual(before.countdownMs, open - Date.parse('2026-03-16T13:00:00Z'));
    const after = marketPillStatus({
        nowMs: Date.parse('2026-03-16T20:30:00Z'),
        openMs: open,
        closeMs: close,
        openFromServer: null,
    });
    assert.strictEqual(after.state, 'closed');
    assert.strictEqual(after.countdownMs, null);
});
