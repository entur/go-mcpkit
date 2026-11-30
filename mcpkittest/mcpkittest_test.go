package mcpkittest

import (
	"encoding/json"
	"testing"
)

// TestResultCheckNumbers: numbers are float64 on both sides, as in a
// JavaScript client, so decimals validate and integers beyond 2^53 are not
// distinguished, by design.
func TestResultCheckNumbers(t *testing.T) {
	for _, tc := range []struct{ schema, result string }{
		{`{"type":"object","properties":{"score":{"type":"number"}}}`, `{"score":0.82}`},
		{`{"type":"number","multipleOf":0.01}`, `0.25`},
		{`{"enum":[9007199254740993]}`, `9007199254740992`},
	} {
		check, err := ResultCheck(json.RawMessage(tc.schema))
		if err == nil {
			err = check([]byte(tc.result))
		}
		if err != nil {
			t.Errorf("%s / %s: %v", tc.schema, tc.result, err)
		}
	}
}
