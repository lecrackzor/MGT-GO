package database

import (
	"bytes"
	"encoding/json"
	"testing"
)

// strikeTokenReference is the original decoder-based implementation. The fast
// number path in strikeToken must agree with it for every input.
func strikeTokenReference(row json.RawMessage) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(row))
	token, err := dec.Token()
	if err != nil || token != json.Delim('[') {
		return "", false
	}
	var first json.RawMessage
	if err := dec.Decode(&first); err != nil {
		return "", false
	}
	return string(compact(first)), true
}

func TestStrikeTokenMatchesDecoder(t *testing.T) {
	cases := []string{
		`[26580,0,0,[0,0,0,0,0]]`,
		`[ 26580 ,0,0,[1,2,3,4,5]]`,
		`[26580]`,
		`[-5,0]`,
		`[-0,0]`,
		`[0,0]`,
		`[1.5,0]`,
		`[1.5e3,0]`,
		`[1E+2,0]`,
		`[1e-2,0]`,
		`["strike",0]`,
		`[true,0]`,
		`[false,0]`,
		`[null,0]`,
		`[{"a":1},0]`,
		`[[1,2],0]`,
		`[  "a b"  ,1]`,
		`[1]extra`,
		`[1 2]`,
		`[1,x]`,
		`[`,
		`[]`,
		``,
		`   `,
		`notjson`,
		`{`,
		`[01,2]`,
		`[- ,2]`,
		`[1.,2]`,
		`[.5,2]`,
		`[1e,2]`,
		`[1e+,2]`,
		`[26580` + "\n" + `, 0]`,
		// Unicode whitespace is not JSON whitespace. encoding/json rejects it
		// before the '[', so the fast path must fall through and reject it too.
		"\f[26580,0]",
		"\u00a0[26580,0]",
	}
	for _, input := range cases {
		gotToken, gotOK := strikeToken(json.RawMessage(input))
		wantToken, wantOK := strikeTokenReference(json.RawMessage(input))
		if gotToken != wantToken || gotOK != wantOK {
			t.Errorf("strikeToken(%q) = (%q, %v), want (%q, %v)", input, gotToken, gotOK, wantToken, wantOK)
		}
	}
}
