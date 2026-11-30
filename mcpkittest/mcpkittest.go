// Package mcpkittest holds test helpers for applications built on mcpkit.
// Import it only from _test.go files.
package mcpkittest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit/internal/kittest"
)

// ValidateResults makes every tool registered from now on check each
// successful result, exactly as the registration core packed it, against the
// output schema its descriptor publishes, read back the way a client holds
// it. report receives each mismatch; a nil report clears the check. It
// returns a function that restores the previous setting. Call it from
// TestMain, before anything registers a tool. A tool that publishes no output
// schema (ProfileM365) is not checked.
func ValidateResults(report func(tool string, err error)) (restore func()) {
	if report == nil {
		return kittest.SetResultCheck(nil)
	}
	return kittest.SetResultCheck(func(tool *mcp.Tool) func([]byte) {
		check, err := ResultCheck(tool.OutputSchema)
		if err != nil {
			report(tool.Name, fmt.Errorf("published outputSchema does not resolve: %w", err))
			return nil
		}
		return func(packed []byte) {
			if err := check(packed); err != nil {
				report(tool.Name, err)
			}
		}
	})
}

// ResultCheck resolves a published output schema as a client holds it (the
// JSON the server serialized, not the Go value) and returns a validator for
// one serialized structured result. Numbers stay exact: a schema number that
// a float64 cannot hold is an error, since the validator keeps schema numbers
// as float64; a result integer is validated as int64 or uint64, and any other
// result number only when it round-trips through a float64 unchanged.
func ResultCheck(published any) (func(structured []byte) error, error) {
	raw, err := json.Marshal(published)
	if err != nil {
		return nil, err
	}
	if _, err := decodeExact(raw, true); err != nil {
		return nil, fmt.Errorf("unsupported numeric constraint: %w", err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, err
	}
	return func(structured []byte) error {
		instance, err := decodeExact(structured, false)
		if err != nil {
			return fmt.Errorf("structured result: %w", err)
		}
		return resolved.Validate(instance)
	}, nil
}

// decodeExact decodes one JSON value with every number exact: an integer as
// int64 or uint64 unless floatOnly, any other number as the float64 whose
// shortest decimal is that number. A number neither holds is an error.
func decodeExact(data []byte, floatOnly bool) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the JSON value")
	}
	return exact(v, floatOnly)
}

func exact(v any, floatOnly bool) (any, error) {
	var err error
	switch v := v.(type) {
	case json.Number:
		if !floatOnly {
			if i, err := v.Int64(); err == nil {
				return i, nil
			}
			if u, err := strconv.ParseUint(v.String(), 10, 64); err == nil {
				return u, nil
			}
		}
		// It survives when the float's shortest decimal denotes the same
		// number: 0.82 does, 9007199254740993 and 1e400 do not.
		f, err := v.Float64()
		r, ok := new(big.Rat).SetString(v.String())
		back, _ := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 64))
		if err != nil || !ok || back.Cmp(r) != 0 {
			return nil, fmt.Errorf("number %s does not survive a float64 round trip", v)
		}
		return f, nil
	case []any:
		for i := range v {
			if v[i], err = exact(v[i], floatOnly); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k := range v {
			if v[k], err = exact(v[k], floatOnly); err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}
