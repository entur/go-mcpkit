package mcpkittest

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// TestResultCheckNumbers: a number is refused only when a float64 cannot
// carry it; otherwise ResultCheck agrees with jsonschema-go on a plain float
// decode.
func TestResultCheckNumbers(t *testing.T) {
	for _, tc := range []struct{ schema, result, want string }{
		{`{"type":"object","properties":{"score":{"type":"number"}}}`, `{"score":0.82}`, "<nil>"},
		{`{"type":"number","multipleOf":0.01}`, `0.25`, "<nil>"},
		{`{"type":"number","multipleOf":0.1}`, `0.3`, "plain"},
		{`{"type":"integer"}`, `9007199254740993`, "<nil>"},
		{`{"type":"number"}`, `9007199254740993.0`, "structured result: number 9007199254740993.0 does not survive a float64 round trip"},
		{`{"type":"number"}`, `1e400`, "structured result: number 1e400 does not survive a float64 round trip"},
		{`{"enum":[9007199254740993]}`, `1`, "unsupported numeric constraint: number 9007199254740993 does not survive a float64 round trip"},
	} {
		check, err := ResultCheck(json.RawMessage(tc.schema))
		if err == nil {
			err = check([]byte(tc.result))
		}
		want := tc.want
		if want == "plain" {
			var schema jsonschema.Schema
			var instance any
			_ = json.Unmarshal([]byte(tc.schema), &schema)
			_ = json.Unmarshal([]byte(tc.result), &instance)
			resolved, _ := schema.Resolve(nil)
			want = fmt.Sprint(resolved.Validate(instance))
		}
		if got := fmt.Sprint(err); got != want {
			t.Errorf("%s / %s: %s, want %s", tc.schema, tc.result, got, want)
		}
	}
}
