package coordinator

import "testing"

// R16-4: shutdown cancels the batch lifecycle context instead of waiting out
// API retries.
func TestStopCancelsLifecycleContext(t *testing.T) {
	c := NewDataCollectionCoordinator(nil, nil, nil, nil, nil, nil, func(string, string) {})
	if c.lifeCtx == nil {
		t.Fatal("constructor did not initialize the lifecycle context")
	}
	c.Stop()
	if c.lifeCtx.Err() == nil {
		t.Fatal("Stop did not cancel the lifecycle context")
	}
}
