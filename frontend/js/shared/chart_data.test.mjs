// node --test frontend/js/shared/
// Session bounds/filtering must use ET instants for the requested date, not
// local midnight of the ET date or today's hours.
import test from 'node:test';
import assert from 'node:assert';
import { marketSessionBounds, filterToMarketHours } from '../chart/data.js';

test('marketSessionBounds resolves historical ET DST and early closes', () => {
    const normal = marketSessionBounds('2026-03-16', { open: '09:30', close: '16:00' });
    assert.strictEqual(normal.open.toISOString(), '2026-03-16T13:30:00.000Z');
    assert.strictEqual(normal.close.toISOString(), '2026-03-16T20:00:00.000Z');
    const early = marketSessionBounds('2026-11-27', { open: '09:30', close: '13:00' });
    assert.strictEqual(early.open.toISOString(), '2026-11-27T14:30:00.000Z');
    assert.strictEqual(early.close.toISOString(), '2026-11-27T18:00:00.000Z');
});

test('filterToMarketHours compares absolute instants across local-day boundaries', async () => {
    const labels = [
        new Date('2026-03-16T13:30:00Z'),
        new Date('2026-03-16T19:59:00Z'),
        new Date('2026-03-16T20:01:01Z'),
        new Date('2026-03-16T13:28:59Z'),
    ];
    const data = { timestamp: [1, 2, 3, 4], spot: [10, 11, 12, 13] };
    const out = await filterToMarketHours(labels, data, { open: '09:30', close: '16:00' }, '2026-03-16');
    assert.deepStrictEqual(out.data.timestamp, [1, 2]);
    assert.deepStrictEqual(out.data.spot, [10, 11]);
    assert.strictEqual(out.labels.length, 2);
});

// The loader admits rows within 60 s of the session edges for clock skew; the
// chart filter must use the same window or those bars vanish from the chart.
test('filterToMarketHours keeps rows inside the backend 60s skew', async () => {
    const labels = [
        new Date('2026-03-16T13:29:30Z'),
        new Date('2026-03-16T20:00:30Z'),
        new Date('2026-03-16T13:28:59Z'),
    ];
    const data = { timestamp: [1, 2, 3], spot: [10, 11, 12] };
    const out = await filterToMarketHours(labels, data, { open: '09:30', close: '16:00' }, '2026-03-16');
    assert.deepStrictEqual(out.data.timestamp, [1, 2]);
    assert.strictEqual(out.labels.length, 2);
});
