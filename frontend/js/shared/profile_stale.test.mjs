// node --test frontend/js/shared/
// The profile status line used to print the same age once per endpoint. It now
// states the age once and keeps the endpoint list in the tooltip. These pin the
// grouped format against the 14-endpoint input the owner reported.
import test from 'node:test';
import assert from 'node:assert';

import { staleSummary } from '../chart/profile.js';

const ENDPOINTS = [
    'charm_one', 'charm_zero', 'classic_full', 'classic_one', 'classic_zero',
    'delta_one', 'delta_zero', 'gamma_one', 'gamma_zero', 'state_full',
    'state_one', 'state_zero', 'vanna_one', 'vanna_zero',
];

const AT = 10000;

function seenAll(ageSeconds) {
    const seen = {};
    for (const ep of ENDPOINTS) seen[ep] = AT - ageSeconds;
    return seen;
}

test('fourteen endpoints at one age collapse to one grouped line', () => {
    const summary = staleSummary(seenAll(2 * 3600 + 25 * 60), AT);
    assert.strictEqual(summary.line, 'Stale 2h25m · 14 endpoints (collection paused).');
    // The individual names are not in the line; they are in the tooltip.
    for (const ep of ENDPOINTS) assert.ok(!summary.line.includes(ep));
    assert.strictEqual(
        summary.detail,
        ENDPOINTS.map((ep) => ep + ' 2h25m').join(', '),
    );
});

test('a single stale endpoint names its age without a count', () => {
    const summary = staleSummary({ classic_one: AT - 8700 }, AT);
    assert.strictEqual(summary.line, 'Stale 2h25m (collection paused).');
});

test('different ages are named as exceptions, not listed per endpoint', () => {
    const seen = {};
    ENDPOINTS.forEach((ep, i) => { seen[ep] = AT - (i < 12 ? 8700 : 720); });
    const summary = staleSummary(seen, AT);
    assert.strictEqual(summary.line, '12 stale 2h25m, 2 stale 12m (collection paused).');
});

test('the line never prints more than a few age groups', () => {
    const seen = {
        a: AT - 60, b: AT - 120, c: AT - 180, d: AT - 240, e: AT - 300,
    };
    const summary = staleSummary(seen, AT);
    assert.strictEqual(summary.line, '1 stale 1m, 1 stale 2m, 1 stale 3m, +2 more (collection paused).');
});

test('fresh layers and a missing snapshot produce no note', () => {
    assert.strictEqual(staleSummary({ classic_one: AT - 5 }, AT), null);
    assert.strictEqual(staleSummary(seenAll(8700), null), null);
    assert.strictEqual(staleSummary(null, AT), null);
});

test('stale threshold follows the configured ladder cadence', () => {
    assert.notStrictEqual(staleSummary({ classic_one: AT - 20 }, AT), null);
    assert.strictEqual(staleSummary({ classic_one: AT - 20 }, AT, 30), null);
    assert.strictEqual(staleSummary({ classic_one: AT - 40 }, AT, 30), null);
    assert.notStrictEqual(staleSummary({ classic_one: AT - 70 }, AT, 30), null);
});
