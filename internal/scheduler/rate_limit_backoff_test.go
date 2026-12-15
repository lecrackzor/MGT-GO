package scheduler

import "testing"

// R16-7: a concurrent short 429 must not move an active long backoff earlier.
func TestRateLimitBackoffNeverShortens(t *testing.T) {
	rlt := NewRateLimitTracker()
	rlt.HandleRateLimitError(120)
	long := rlt.retryAfter
	rlt.HandleRateLimitError(5)
	if rlt.retryAfter < long {
		t.Fatalf("short 429 shortened the backoff: %v < %v", rlt.retryAfter, long)
	}
	rlt.HandleRateLimitError(0)
	if rlt.retryAfter < long {
		t.Fatalf("default 429 shortened the backoff: %v < %v", rlt.retryAfter, long)
	}
}
