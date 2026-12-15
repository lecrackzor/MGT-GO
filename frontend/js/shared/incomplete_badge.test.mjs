// node --test frontend/js/shared/
// B2: the header badge must show exactly when at least one retained day is
// incomplete, and be hidden when every retained day is complete. The seeded list
// is the same three-entry list the Go route test asserts (capped, unsettled,
// skipped) plus a complete control that must never appear.
import test from 'node:test';
import assert from 'node:assert';

import { describeIncomplete, applyIncompleteBadge, updateIncompleteBadge } from './incomplete_badge.js';

const SEEDED = {
    incomplete: [
        { date: '2026-11-17', ticker: 'SPX', status: 'capped' },
        { date: '2026-11-17', ticker: 'AAPL', status: 'unsettled', reason: '503', attempts: 2 },
        { date: '2026-11-16', ticker: 'NDX', status: 'skipped', reason: 'archive moved past' },
    ],
};

function fakeElement() {
    return { style: {}, className: '', textContent: '', title: '' };
}

function fakeFetch(payload) {
    return async (url) => {
        assert.strictEqual(url, '/api/ledger-incomplete');
        return { ok: true, json: async () => payload };
    };
}

test('a seeded capped, unsettled and skipped day show as one red badge', () => {
    const view = describeIncomplete(SEEDED);
    assert.strictEqual(view.hidden, false);
    assert.strictEqual(view.text, '3 incomplete');
    // unsettled is present, so the badge is red even though capped/skipped are amber.
    assert.strictEqual(view.level, 'err');
});

test('the badge shows exactly when at least one incomplete day exists', async () => {
    const el = fakeElement();
    await updateIncompleteBadge(el, fakeFetch(SEEDED));
    assert.strictEqual(el.style.display, '');
    assert.strictEqual(el.textContent, '3 incomplete');
    assert.strictEqual(el.className, 'header-chip err');
    assert.match(el.title, /AAPL: unsettled \(503\)/);
});

test('an empty list hides the badge', async () => {
    const el = fakeElement();
    await updateIncompleteBadge(el, fakeFetch({ incomplete: [] }));
    assert.strictEqual(el.style.display, 'none');
    assert.strictEqual(el.textContent, '');
});

test('only capped/skipped days are amber, not red', () => {
    const amber = describeIncomplete({
        incomplete: [
            { date: '2026-11-17', ticker: 'SPX', status: 'capped' },
            { date: '2026-11-16', ticker: 'NDX', status: 'skipped', reason: 'archive moved past' },
        ],
    });
    assert.strictEqual(amber.level, 'warn');
    assert.strictEqual(amber.text, '2 incomplete');
});

test('a failed fetch leaves the badge untouched rather than claiming complete', async () => {
    const el = fakeElement();
    el.style.display = '';
    el.textContent = '1 incomplete';
    const failed = async () => ({ ok: false, json: async () => ({}) });
    const view = await updateIncompleteBadge(el, failed);
    assert.strictEqual(view, null);
    assert.strictEqual(el.textContent, '1 incomplete');
});

test('a malformed 200 response leaves the badge untouched', async () => {
    const el = fakeElement();
    el.style.display = '';
    el.textContent = '1 incomplete';
    const view = await updateIncompleteBadge(el, fakeFetch({ wrong: [] }));
    assert.strictEqual(view, null);
    assert.strictEqual(el.textContent, '1 incomplete');
});

test('a null entry is not rendered as a complete ledger', async () => {
    const el = fakeElement();
    el.style.display = '';
    el.textContent = '1 incomplete';
    const view = await updateIncompleteBadge(el, fakeFetch({ incomplete: [null] }));
    assert.strictEqual(view, null);
    assert.strictEqual(el.textContent, '1 incomplete');
});

test('empty-object, array and field-missing entries are rejected', async () => {
    const bad = [
        {},
        [],
        { date: '2026-11-17' },
        { date: '2026-11-17', ticker: 'SPX' },
        { ticker: 'SPX', status: 'capped' },
        { date: '', ticker: 'SPX', status: 'capped' },
        { date: '2026-11-17', ticker: 'SPX', status: null },
    ];
    for (const entry of bad) {
        const view = describeIncomplete({ incomplete: [entry] });
        assert.strictEqual(view.invalid, true, `entry ${JSON.stringify(entry)} must be invalid`);
        assert.strictEqual(view.hidden, true);
    }

    const mixed = describeIncomplete({
        incomplete: [{ date: '2026-11-17', ticker: 'SPX', status: 'capped' }, {}],
    });
    assert.strictEqual(mixed.invalid, true, 'one bad entry invalidates the whole payload');

    const el = fakeElement();
    el.style.display = '';
    el.textContent = '1 incomplete';
    el.className = 'header-chip err';
    const view = await updateIncompleteBadge(el, fakeFetch({ incomplete: [{}] }));
    assert.strictEqual(view, null);
    assert.strictEqual(el.style.display, '');
    assert.strictEqual(el.textContent, '1 incomplete');
    assert.strictEqual(el.className, 'header-chip err');
});

test('describeIncomplete accepts a bare array as well as the route envelope', () => {
    const view = describeIncomplete(SEEDED.incomplete);
    assert.strictEqual(view.text, '3 incomplete');
    assert.strictEqual(applyIncompleteBadge(fakeElement(), SEEDED).level, 'err');
});
