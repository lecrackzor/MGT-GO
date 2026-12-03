package api

import "fmt"

// RequestError represents an HTTP request error
type RequestError struct {
	Endpoint      string
	StatusCode    int
	Message       string
	OriginalError error
}

func (e *RequestError) Error() string {
	if e.OriginalError != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.OriginalError)
	}
	return e.Message
}

// SubscriptionError represents a subscription tier error
type SubscriptionError struct {
	Endpoint string
	Message  string
}

func (e *SubscriptionError) Error() string {
	return e.Message
}

// RateLimitError represents a rate limit error
type RateLimitError struct {
	Endpoint   string
	Message    string
	RetryAfter string
}

func (e *RateLimitError) Error() string {
	return e.Message
}

// ArchiveNotPublishedError means the end-of-day archive the server is serving
// is for an older session than the one requested, so it has not been published
// yet. It is returned before the body is read, so the caller can wait and retry
// without downloading an archive it will discard.
type ArchiveNotPublishedError struct {
	Requested string
	Served    string
}

func (e *ArchiveNotPublishedError) Error() string {
	return fmt.Sprintf("archive for %s is not published yet; server serves %s", e.Requested, e.Served)
}
