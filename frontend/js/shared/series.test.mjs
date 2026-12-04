// node --test frontend/js/shared/
// MGT-034: the chart no longer draws a Net line. The Net *column* in the main
// window still uses computeNetGamma, so that function must stay. This pins both
// halves so a future edit cannot silently drop the column or resurrect the line.
import test from 'node:test';
import assert from 'node:assert';

import { CHART_SERIES_METADATA, computeNetGamma } from './series.js';

test('net is not a chart series', () => {
    const keys = CHART_SERIES_METADATA.map((s) => s.key);
    assert.ok(!keys.includes('net'), "'net' must not be in the chart series list");
    // The rest of the plots are untouched.
    for (const key of ['spot', 'zero_gamma', 'major_pos_vol', 'major_neg_vol', 'major_pos_oi', 'major_neg_oi']) {
        assert.ok(keys.includes(key), `${key} should still be a chart series`);
    }
});

test('computeNetGamma still produces the main-window Net value', () => {
    // spot + (pos - |neg|) / 100
    assert.strictEqual(computeNetGamma(7400, 500, -200), 7403);
    assert.strictEqual(computeNetGamma(7400, -300, 300), 7394);
});

test('computeNetGamma rejects non-numeric or non-finite input', () => {
    assert.strictEqual(computeNetGamma(null, 1, 1), null);
    assert.strictEqual(computeNetGamma(7400, NaN, 1), null);
    assert.strictEqual(computeNetGamma(7400, 1, Infinity), null);
});
