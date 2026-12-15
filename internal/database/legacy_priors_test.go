package database

import (
	"bytes"
	"testing"
)

// A legacy payload already carries its lookback arrays at the native width
// (4 for classic, 7 for greek). profileWithPriors must leave it untouched
// instead of replacing its own priors with recomputed history dots.
func TestProfileWithPriorsKeepsLegacyLookbackRows(t *testing.T) {
	dl := &DataLoader{}
	body := []byte(`{"strikes":[[100,1,2,[3,4,5]],[200,6,7,[8,9,10]]],"mini_contracts":[[100,0.1,0.2,1.0,[0.3,0.4,0.5],0,null]]}`)
	got := dl.profileWithPriors("", nil, "classic_zero", 1000, body)
	if !bytes.Equal(got, body) {
		t.Fatalf("legacy payload was rewritten:\n got: %s\nwant: %s", got, body)
	}
}
