// node --test frontend/js/shared/
// The main window used to repeat each value's age under every data point. The
// age now rides in the cell tooltip, so a row's text holds only the numbers and
// the single Last Update column still shows the time.
import test from 'node:test';
import assert from 'node:assert';
import { readFileSync } from 'node:fs';

import { cellView } from './table_cell.js';

const formatNumber = (value) =>
    value.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 });

function assertNoTime(text) {
    assert.doesNotMatch(text, /\d{1,2}:\d{2}|\d+[hms]\b|\(/i, `row cell leaked a time: ${text}`);
}

test('a stale value cell keeps only the number; its age moves to the tooltip', () => {
    // The stale input the owner reported: every cell said "(2h25m)".
    const values = [7304.45, 7324.35, 7289.60, 7219.60, 7220.13];
    for (const value of values) {
        const view = cellView(value, 2 * 3600 + 25 * 60, formatNumber);
        assert.strictEqual(view.text, formatNumber(value));
        assertNoTime(view.text);
        assert.strictEqual(view.stale, true);
        assert.match(view.title, /2h25m/);
    }
});

test('a fresh value has no tooltip and is not greyed', () => {
    const view = cellView(7304.45, 5, formatNumber);
    assert.strictEqual(view.text, '7,304.45');
    assert.strictEqual(view.title, '');
    assert.strictEqual(view.stale, false);
});

test('a missing value is an em dash with no time', () => {
    const view = cellView(null, 8700, formatNumber);
    assert.strictEqual(view.text, '—');
    assert.strictEqual(view.title, '');
});

test('the header row still shows the Last Update column', () => {
    const html = readFileSync(new URL('../../index.html', import.meta.url), 'utf8');
    assert.match(html, /<th>Last Update<\/th>/);
});
