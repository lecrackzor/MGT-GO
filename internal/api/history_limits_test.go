package api

import (
	"io"
	"strings"
	"testing"
)

func TestExpandReaderBoundsDecompressedBytes(t *testing.T) {
	var total int64
	r := &expandReader{r: strings.NewReader("0123456789"), total: &total, maxEntry: 5, maxTotal: 5}
	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("expandReader accepted more than maxEntry bytes")
	}
	var total2 int64
	r2 := &expandReader{r: strings.NewReader("01234"), total: &total2, maxEntry: 5, maxTotal: 5}
	if _, err := io.ReadAll(r2); err != nil {
		t.Fatalf("expandReader rejected exact budget: %v", err)
	}
	if total2 != 5 {
		t.Fatalf("total = %d, want 5", total2)
	}
}
