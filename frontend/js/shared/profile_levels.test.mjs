// node --test frontend/js/shared/
// A timestamp whose stored profile package is missing an endpoint used to drop
// that level's line. The chart already holds the same column for that bar, so
// the line now falls back to it AT THE SAME TIMESTAMP. These pin that fallback
// and the rules around it: no nearest neighbour, no interpolation, no carry
// forward, and a genuine gap still draws nothing.
import test from 'node:test';
import assert from 'node:assert';

import { levelValueFor, levelValueAt, chartTimeIndex, marksFor, PROFILE_LEVELS, levelLabelPercent } from '../chart/profile.js';

const AT = 1000;

// The chart columns the profile levels read, all index-aligned with timestamp.
const CHART_FIELDS = [
    'spot', 'zero_gamma', 'major_pos_vol', 'major_neg_vol', 'major_long_gamma',
    'major_short_gamma', 'major_positive', 'major_negative', 'major_pos_oi', 'major_neg_oi',
];

function chartCache(at, values) {
    const cache = { timestamp: [at] };
    for (const field of CHART_FIELDS) {
        cache[field] = [values[field] != null ? values[field] : null];
    }
    return cache;
}

// A cache whose only populated column is `field`, aligned with `timestamp`.
function chartCacheWith(timestamp, field) {
    const cache = { timestamp };
    cache[field] = timestamp.map((_, i) => (field === 'major_pos_vol' ? 10 + i : 100 + i));
    return cache;
}

function allValues(base) {
    const out = {};
    CHART_FIELDS.forEach((field, i) => { out[field] = base + i + 1; });
    return out;
}

function marksByField(marks) {
    const byId = {};
    for (const mark of marks) byId[mark.id] = mark.price;
    return byId;
}

// A snapshot with no stored endpoint payloads at all: the profile package is
// absent for this instant, which is exactly what scrolling back produces.
function emptyProfile(at) {
    return { timestamp: at, profiles: {} };
}

test('missing profile package falls back to the chart value at the same timestamp', () => {
    const values = allValues(100);
    const data = emptyProfile(AT);
    const cache = chartCache(AT, values);

    const marks = marksFor(data, 'SPX', '2026-12-05', cache);
    const price = marksByField(marks);

    // Every enabled level still draws, and it draws the chart's number.
    for (const level of PROFILE_LEVELS) {
        assert.strictEqual(price[level.id], values[level.field], `${level.id} should use the chart value`);
    }
    assert.strictEqual(marks.length, PROFILE_LEVELS.length);
});

test('a level neither the profile nor the chart has still draws no line', () => {
    const data = emptyProfile(AT);
    // The chart column exists but is empty for this bar; the profile has nothing.
    const cache = chartCache(AT, {});

    const marks = marksFor(data, 'SPX', '2026-12-05', cache);
    assert.deepStrictEqual(marks, []);

    // The Ninja-feed leaders are simply absent when nothing carries them.
    assert.strictEqual(levelValueFor(data, 'major_call_gamma', cache), null);
    assert.strictEqual(levelValueFor(data, 'major_put_gamma', cache), null);
});

test('the fallback uses only the exact timestamp, never a neighbour', () => {
    const data = emptyProfile(AT);
    const values = allValues(100);
    // Neighbours one second either side carry values; this bar's columns are all
    // null. Neither nearest-neighbour nor carry-forward would leave it blank.
    const cache = {
        timestamp: [AT - 1, AT, AT + 1],
        major_pos_vol: [values.major_pos_vol, null, values.major_pos_vol],
        major_neg_vol: [values.major_neg_vol, null, values.major_neg_vol],
        spot: [values.spot, null, values.spot],
    };

    assert.strictEqual(levelValueFor(data, 'major_pos_vol', cache), null);
    assert.strictEqual(levelValueFor(data, 'major_neg_vol', cache), null);
    assert.strictEqual(levelValueFor(data, 'spot', cache), null);
});

test('a timestamp absent from the chart series returns null rather than guessing', () => {
    const data = emptyProfile(AT);
    // The chart has this field, but not at AT, and not at all in its clock.
    const cache = {
        timestamp: [AT - 60, AT + 60],
        major_pos_vol: [500, 600],
    };
    assert.strictEqual(levelValueFor(data, 'major_pos_vol', cache), null);
});

test('a zero is still treated as absent on both sides', () => {
    // Chart value 0 is the vendor placeholder, not a price (finitePrice policy).
    const data = emptyProfile(AT);
    const cache = chartCache(AT, { major_pos_vol: 0, spot: 0 });
    assert.strictEqual(levelValueFor(data, 'major_pos_vol', cache), null);
    assert.strictEqual(levelValueFor(data, 'spot', cache), null);

    // A stored profile 0 is also absent (priceField policy), so the chart value
    // is used instead.
    const withZeroProfile = {
        timestamp: AT,
        profiles: { classic_zero: { major_pos_vol: 0, spot: 0 } },
    };
    const nonzero = chartCache(AT, { major_pos_vol: 4321, spot: 4320 });
    assert.strictEqual(levelValueFor(withZeroProfile, 'major_pos_vol', nonzero), 4321);
    assert.strictEqual(levelValueFor(withZeroProfile, 'spot', nonzero), 4320);
});

test('the stored profile value wins over the chart when both are present', () => {
    const data = {
        timestamp: AT,
        profiles: { classic_zero: { major_pos_vol: 7100 } },
    };
    const cache = chartCache(AT, { major_pos_vol: 7200 });
    assert.strictEqual(levelValueFor(data, 'major_pos_vol', cache), 7100);
});

test('the resolved index is reused and matches the exact-timestamp scan', () => {
    // Unsorted with a duplicate: the old rule was "first index whose Number()
    // equals the target", and the binary search must agree with that even when
    // the clock is not ascending.
    const timestamp = [AT + 5, AT, AT, AT - 5];
    const cache = { timestamp, major_pos_vol: [20, 10, 11, 5] };
    // The one-shot resolver and marksFor both land on the first exact match.
    assert.strictEqual(chartTimeIndex(timestamp, AT), 1);
    assert.strictEqual(levelValueFor({ timestamp: AT, profiles: {} }, 'major_pos_vol', cache), 10);

    // Resolving once and reading every field at that index gives the same
    // answer as the per-field one-shot, so the index is genuinely reusable.
    const index = chartTimeIndex(timestamp, AT);
    const data = emptyProfile(AT);
    for (const field of CHART_FIELDS) {
        assert.strictEqual(
            levelValueAt(data, field, chartCacheWith(timestamp, field), index),
            levelValueFor(data, field, chartCacheWith(timestamp, field)),
            `${field} must agree whether the index is resolved once or per call`,
        );
    }
});

test('an exact match is found on an ordered full-session clock', () => {
    const times = [];
    const column = [];
    for (let i = 0; i < 4000; i++) {
        times.push(AT - 2000 + i);
        column.push(5000 + i);
    }
    const target = AT;
    const cache = { timestamp: times, major_pos_vol: column };
    const index = chartTimeIndex(times, target);
    assert.strictEqual(times[index], target);
    assert.strictEqual(levelValueFor({ timestamp: target, profiles: {} }, 'major_pos_vol', cache), column[index]);
    // Absent from an ordered clock stays absent, no neighbour borrowed.
    assert.strictEqual(chartTimeIndex(times, AT + 9999), -1);
});

test('levelLabelPercent stays unchanged for the marks path', () => {
    assert.strictEqual(levelLabelPercent({ levelLabelX: 42 }), 42);
});
