// node --test frontend/js/shared/
// M2: the counters D1/MGT-003 already keep must reach the screen. These pin the
// classification both windows use, so a stalled feed or a failing write shows a
// red chip instead of only a log line.
import test from 'node:test';
import assert from 'node:assert';

import { describeHealth, FEED_STALL_SECONDS } from './health.js';

function payload(overrides = {}) {
    return {
        now: 1000,
        market_open: true,
        writer: { last_committed: { SPX: 995 }, write_errors: {} },
        ingest: { accepted: { SPX: 10 }, rejected_stale: {}, rejected_out_of_session: {} },
        ...overrides,
    };
}

test('write errors are surfaced without reading the log', () => {
    const d = describeHealth(payload({
        writer: { last_committed: { SPX: 995 }, write_errors: { SPX: 37 } },
    }));
    assert.strictEqual(d.level, 'err');
    assert.match(d.text, /Writes failing: 37/);
    assert.match(d.title, /not on disk/);
});

test('a feed that stops committing during a session is shown as stalled', () => {
    const d = describeHealth(payload({
        now: 1000,
        writer: { last_committed: { SPX: 1000 - FEED_STALL_SECONDS - 5 }, write_errors: {} },
    }));
    assert.strictEqual(d.level, 'err');
    assert.strictEqual(d.stalled, true);
    assert.match(d.text, /Feed stalled/);
});

test('every sample rejected points at clock skew, not a quiet market', () => {
    const d = describeHealth(payload({
        writer: { last_committed: {}, write_errors: {} },
        ingest: { accepted: {}, rejected_stale: { SPX: 120 } },
    }));
    assert.strictEqual(d.level, 'err');
    assert.match(d.text, /clock/i);
    assert.match(d.title, /120/);
});

test('a live feed is green', () => {
    const d = describeHealth(payload());
    assert.strictEqual(d.level, 'ok');
    assert.strictEqual(d.stalled, false);
    assert.match(d.text, /live/i);
});

test('an empty live-ticker list is neutral, not stalled from stale writer keys', () => {
    const d = describeHealth(payload({
        tickers: [],
        writer: { last_committed: { OLD: 1 }, write_errors: {} },
        ingest: { accepted: {}, rejected_stale: {}, rejected_out_of_session: {} },
    }));
    assert.strictEqual(d.level, '');
    assert.strictEqual(d.stalled, false);
    assert.match(d.text, /no live tickers/i);
});

test('a closed session is quiet, not an error', () => {
    const d = describeHealth(payload({ market_open: false }));
    assert.strictEqual(d.level, '');
    assert.match(d.text, /closed/i);
});

test('one stalled ticker is not masked by another fresh ticker', () => {
    const d = describeHealth(payload({
        now: 1000,
        tickers: ['SPX', 'QQQ'],
        writer: { last_committed: { SPX: 998, QQQ: 1000 - FEED_STALL_SECONDS - 30 }, write_errors: {} },
    }));
    assert.strictEqual(d.level, 'err');
    assert.strictEqual(d.stalled, true);
    assert.match(d.text, /Feed stalled/);
    assert.match(d.title, /QQQ/);
    assert.ok(!d.title.includes('SPX'), 'fresh tickers should not be named as stalled');
});

test('an expected live ticker with no commit is not hidden by a fresh ticker', () => {
    const d = describeHealth(payload({
        now: 1000,
        tickers: ['SPX', 'QQQ'],
        writer: { last_committed: { SPX: 998 }, write_errors: {} },
    }));
    assert.strictEqual(d.level, 'warn');
    assert.match(d.text, /QQQ/);
    assert.match(d.title, /QQQ/);
});

test('a null now argument falls back to the server clock', () => {
    const d = describeHealth(payload({ now: 1000, writer: { last_committed: { SPX: 998 }, write_errors: {} } }), null);
    assert.strictEqual(d.level, 'ok');
});

test('disabled tickers outside the expected list do not trigger a stall', () => {
    const d = describeHealth(payload({
        now: 1000,
        tickers: ['SPX'],
        writer: { last_committed: { SPX: 998, OLD: 10 }, write_errors: {} },
    }));
    assert.strictEqual(d.level, 'ok');
    assert.strictEqual(d.stalled, false);
    assert.match(d.text, /live/i);
});

test('the server clock is used, never the local one', () => {
    // A payload whose now is far from any real local clock still ages correctly.
    const d = describeHealth(payload({ now: 5000, writer: { last_committed: { SPX: 5000 - FEED_STALL_SECONDS - 1 }, write_errors: {} } }));
    assert.strictEqual(d.stalled, true);
    const fresh = describeHealth(payload({ now: 5000, writer: { last_committed: { SPX: 5000 }, write_errors: {} } }), 5000);
    assert.strictEqual(fresh.level, 'ok');
});
