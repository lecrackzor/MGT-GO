// node --test frontend/js/shared/
// Tier gating must match internal/api/endpoints.go: Orderflow-only accounts do
// not collect state/gamma/delta endpoints, while vanna/charm are shared.
import test from 'node:test';
import assert from 'node:assert';

import { applySubscriptionTiers, layerAllowed } from '../chart/profile.js';

test('Orderflow-only allows vanna and charm but not state/gamma/delta/classic', () => {
    applySubscriptionTiers(['orderflow']);
    assert.strictEqual(layerAllowed('vanna'), true);
    assert.strictEqual(layerAllowed('charm'), true);
    assert.strictEqual(layerAllowed('state'), false);
    assert.strictEqual(layerAllowed('gamma'), false);
    assert.strictEqual(layerAllowed('delta'), false);
    assert.strictEqual(layerAllowed('classic'), false);
});

test('State allows every state-served layer including gamma and delta', () => {
    applySubscriptionTiers(['state']);
    for (const id of ['state', 'gamma', 'delta', 'vanna', 'charm']) {
        assert.strictEqual(layerAllowed(id), true, `${id} should be allowed for State`);
    }
    assert.strictEqual(layerAllowed('orderflow'), false);
    assert.strictEqual(layerAllowed('classic'), false);
});
