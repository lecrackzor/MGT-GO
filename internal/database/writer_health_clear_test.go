package database

import "testing"

// A later successful commit must clear the ticker's write errors so the health
// chip recovers instead of showing "Writes failing" forever.
func TestWriterHealthClearsWriteErrorsOnCommit(t *testing.T) {
	dw := &DataWriter{}
	dw.recordWriteError("SPX")
	if got := dw.WriterHealthSnapshot().WriteErrors["SPX"]; got != 1 {
		t.Fatalf("writeErrors = %d, want 1", got)
	}
	dw.recordCommitted("SPX", []*PendingWrite{{Timestamp: 100, Scalars: map[string]interface{}{"spot": 6000.0}}})
	h := dw.WriterHealthSnapshot()
	if len(h.WriteErrors) != 0 {
		t.Fatalf("writeErrors after commit = %v, want cleared", h.WriteErrors)
	}
	if h.LastCommitted["SPX"] != 100 {
		t.Fatalf("lastCommitted = %v, want 100", h.LastCommitted["SPX"])
	}
}
