// node --test frontend/js/shared/
// Older localStorage caches may still carry API keys. Redaction must cover both
// the GEXBot key and the NinjaTrader key, and rewrite the stored entry.
import test from 'node:test';
import assert from 'node:assert';

import { settingsWithoutKey, redactCachedSettings } from './settings_cache.js';

test('legacy cache with only NinjaAPIKey is redacted and marked for rewrite', () => {
    const { entry, changed } = redactCachedSettings({
        settings: { NinjaAPIKey: 'ninja-secret', EnableDebug: true },
        lastUpdated: '2026-12-01T00:00:00Z',
    });
    assert.strictEqual(changed, true);
    assert.strictEqual(entry.settings.NinjaAPIKey, undefined);
    assert.strictEqual(entry.settings.APITKey, undefined);
    assert.strictEqual(entry.settings.HasNinjaAPIKey, true);
    assert.strictEqual(entry.settings.EnableDebug, true);
    assert.ok(!JSON.stringify(entry).includes('ninja-secret'));
});

test('legacy cache with APITKey is redacted and marked for rewrite', () => {
    const { entry, changed } = redactCachedSettings({
        settings: { APITKey: 'gex-secret' },
    });
    assert.strictEqual(changed, true);
    assert.strictEqual(entry.settings.APITKey, undefined);
    assert.strictEqual(entry.settings.HasAPIKey, true);
    assert.ok(!JSON.stringify(entry).includes('gex-secret'));
});

test('an already-redacted cache is left unchanged', () => {
    const original = { settings: { HasAPIKey: true, HasNinjaAPIKey: true, EnableDebug: false } };
    const { entry, changed } = redactCachedSettings(original);
    assert.strictEqual(changed, false);
    assert.deepStrictEqual(entry.settings, original.settings);
    assert.deepStrictEqual(settingsWithoutKey(original.settings), original.settings);
});

test('malformed cache entries are returned unchanged', () => {
    assert.deepStrictEqual(redactCachedSettings(null), { entry: null, changed: false });
    assert.deepStrictEqual(redactCachedSettings({ settings: null }), { entry: { settings: null }, changed: false });
});
