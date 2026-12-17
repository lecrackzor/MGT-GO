package api

import (
	"encoding/json"
	"testing"
)

func TestPayloadHasLadderWhitespaceAndArrayShapes(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]interface{}
		want    bool
	}{
		{"string empty array", map[string]interface{}{"strikes": "[]"}, false},
		{"string padded empty array", map[string]interface{}{"strikes": "[ ]"}, false},
		{"string padded empty object", map[string]interface{}{"strikes": "{ }"}, false},
		{"string padded null", map[string]interface{}{"strikes": " null "}, false},
		{"string with data", map[string]interface{}{"strikes": `[1, 2]`}, true},
		{"raw padded empty object", map[string]interface{}{"strikes": json.RawMessage(`{ }`)}, false},
		{"raw padded empty array", map[string]interface{}{"strikes": json.RawMessage(`[ ]`)}, false},
		{"profiles array of endpoint objects", map[string]interface{}{
			"profiles": []interface{}{map[string]interface{}{"strikes": []interface{}{1.0}}},
		}, true},
		{"profiles array of empty endpoint objects", map[string]interface{}{
			"profiles": []interface{}{map[string]interface{}{"strikes": []interface{}{}}},
		}, false},
		{"raw profiles array with data", map[string]interface{}{
			"profiles": json.RawMessage(`[{"classic_zero":{"strikes":[1]}}]`),
		}, true},
		{"raw profiles array empty", map[string]interface{}{
			"profiles": json.RawMessage(`[{"classic_zero":{"strikes":[ ]}}]`),
		}, false},
		{"raw profiles map padded empty", map[string]interface{}{
			"profiles": json.RawMessage(`{"classic_zero":{"strikes":[ ]}}`),
		}, false},
	}
	for _, tc := range cases {
		if got := payloadHasLadder(tc.payload); got != tc.want {
			t.Errorf("%s: payloadHasLadder = %v, want %v", tc.name, got, tc.want)
		}
	}
}
