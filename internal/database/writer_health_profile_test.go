package database

import "testing"

// A profile-only sample wrote ladders but no chart row; it must not advance
// lastCommitted or clear the ticker's write errors.
func TestRecordCommittedIgnoresProfileOnlyWrites(t *testing.T) {
	dw := &DataWriter{}
	dw.recordWriteError("SPX")
	dw.recordCommitted("SPX", []*PendingWrite{{Timestamp: 100, Scalars: map[string]interface{}{}}})
	h := dw.WriterHealthSnapshot()
	if _, ok := h.LastCommitted["SPX"]; ok {
		t.Fatalf("lastCommitted advanced on profile-only write: %v", h.LastCommitted)
	}
	if h.WriteErrors["SPX"] != 1 {
		t.Fatalf("writeErrors = %d, want still 1", h.WriteErrors["SPX"])
	}
}
