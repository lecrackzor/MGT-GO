// node --test frontend/js/shared/
// Exercises the pure level transforms the chart draws with.
const test = require('node:test');
const assert = require('node:assert');
const L = require('./levels.js');

test('movingAverage outputs null at a null gap and does not carry the last value', () => {
    const times = [1000, 1001, 1002, 1003];
    const values = [10, null, 10, 10];
    const out = L.movingAverage(times, values, 3, false);
    assert.strictEqual(out[1], null, 'a null sample must stay a gap');
    assert.strictEqual(out[2], 10);
});

test('movingAverage resets the window across a gap longer than 60s', () => {
    const times = [1000, 1001, 2000, 2001];
    const values = [10, 10, 100, 100];
    const out = L.movingAverage(times, values, 10, false);
    // After the 999s gap the window restarts, so index 2 is 100, not (10+10+100)/3.
    assert.strictEqual(out[2], 100);
    assert.strictEqual(out[3], 100);
});

test('movingAverageSeconds: 1 Hz and 0.5 Hz agree at shared timestamps (constant)', () => {
    const t1 = [], v1 = [];
    for (let i = 0; i < 600; i++) { t1.push(1000 + i); v1.push(42); }
    const t2 = [], v2 = [];
    for (let i = 0; i < 600; i += 2) { t2.push(1000 + i); v2.push(42); }
    const a1 = L.movingAverageSeconds(t1, v1, 300, true);
    const a2 = L.movingAverageSeconds(t2, v2, 300, true);
    for (let i = 300; i < 600; i++) {
        const shared = t2.indexOf(t1[i]);
        if (shared < 0) continue;
        assert.ok(Math.abs(a1[i] - a2[shared]) < 1e-9, `mismatch at ${t1[i]}: ${a1[i]} vs ${a2[shared]}`);
    }
});

test('movingAverageSeconds: a ramp gives the same window mean at shared stamps', () => {
    const mk = (step) => {
        const t = [], v = [];
        for (let i = 0; i < 600; i += step) { t.push(1000 + i); v.push(i); }
        return { t, v };
    };
    const a = mk(1), b = mk(2);
    const a1 = L.movingAverageSeconds(a.t, a.v, 300, true);
    const a2 = L.movingAverageSeconds(b.t, b.v, 300, true);
    for (let i = 300; i < a.t.length; i++) {
        const j = b.t.indexOf(a.t[i]);
        if (j < 0) continue;
        assert.ok(Math.abs(a1[i] - a2[j]) < 1e-6, `ramp mismatch at ${a.t[i]}: ${a1[i]} vs ${a2[j]}`);
    }
});

test('movingAverageSeconds: all-null series is all null', () => {
    const times = [1000, 1001, 1002];
    const out = L.movingAverageSeconds(times, [null, null, null], 300, false);
    assert.deepStrictEqual(out, [null, null, null]);
});

test('levelHistoryPoints skips null gaps and emits {time,value}', () => {
    const times = [1000, 1001, 1002];
    const pts = L.levelHistoryPoints(times, [10, null, 12], true, 300, false);
    assert.deepStrictEqual(pts.map((p) => p.value), [10, 12]);
});

test('movingAverageSeconds: a NaN time must not poison eviction', () => {
    const times = [1000, NaN, 1100, 2000];
    const values = [10, 9999, 20, 30];
    const out = L.movingAverageSeconds(times, values, 300, false);
    assert.strictEqual(out[0], 10);
    assert.strictEqual(out[1], null, 'a sample with no time is not placed on a time axis');
    assert.strictEqual(out[2], 15);
    assert.strictEqual(out[3], 30, 'older samples must still be evicted after a NaN time');
});

test('movingAverageSeconds: dropWarmup restarts after a gap empties the window', () => {
    const times = [1000, 1001, 1002, 1003, 2000, 2001, 2300];
    const values = [10, 10, 10, 10, 50, 60, 70];
    const out = L.movingAverageSeconds(times, values, 300, true);
    // The original window has not warmed up yet; the 997s gap empties it, so
    // the new window must warm up from 2000 instead of emitting 50 immediately.
    assert.strictEqual(out[3], null);
    assert.strictEqual(out[4], null, 'a sample after a gap starts a fresh warm-up');
    assert.strictEqual(out[5], null);
    // At 2300 the fresh window holds 50, 60 and 70 and is 300s old.
    assert.strictEqual(out[6], 60);
});

test('levelHistoryPoints time window averages over seconds not samples', () => {
    // 10 samples at 1 Hz with value 10, then a single 20 well past the 300s
    // window: the last point averages only the 20, not the earlier cluster.
    const times = [];
    const values = [];
    for (let i = 0; i < 10; i++) { times.push(1000 + i); values.push(10); }
    times.push(1400); values.push(20);
    const pts = L.levelHistoryPoints(times, values, false, 300, false);
    const last = pts[pts.length - 1];
    assert.ok(Math.abs(last.value - 20) < 1e-9, `last point averaged ${last.value}, want 20`);
});

test('movingAverage with no time column still averages finite samples', () => {
    const out = L.movingAverage(null, [2, 4, 6], 3, false);
    assert.strictEqual(out[2], 4);
});
