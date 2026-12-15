// node --test frontend/js/shared/
// Expected-move bands must stop at the session close for the sample's date:
// 13:00 ET on early-close days, not a hardcoded 16:00.
import test from 'node:test';
import assert from 'node:assert';

import { secondsUntilClose } from '../chart/profile.js';

test('normal session close leaves the expected time', () => {
    // 2026-11-18 15:00 ET (EST, UTC-5) -> one hour to 16:00.
    const at = Date.parse('2026-11-18T20:00:00Z') / 1000;
    assert.strictEqual(secondsUntilClose(at), 3600);
});

test('early-close override stops at 13:00 and clamps after the close', () => {
    // 2026-11-27 is a 13:00 ET early close (EST, UTC-5).
    const before = Date.parse('2026-11-27T17:30:00Z') / 1000; // 12:30 ET
    assert.strictEqual(secondsUntilClose(before, '13:00'), 1800);
    const after = Date.parse('2026-11-27T18:30:00Z') / 1000; // 13:30 ET
    assert.strictEqual(secondsUntilClose(after, '13:00'), 0);
});
