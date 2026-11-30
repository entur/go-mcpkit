// Package pack is the one implementation that marshals a tool's result,
// normalizes it and measures its schema-v2 envelope. output.Wrap and the
// registration core in package mcpkit both use it, so every packing mode
// shares the same marshal, normalize and measure steps.
package pack

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/entur/go-mcpkit/retrieved"
)

// MaxEventID bounds an event_id, in bytes.
const MaxEventID = 128

// schemaVersion is output.SchemaVersion.
const schemaVersion = 2

// ErrTooLarge is output.ErrResultTooLarge, declared here so this package
// needs nothing from output.
var ErrTooLarge = errors.New("tool result exceeds output budget")

// ErrReserved is a package payload with a top-level event_id member.
var ErrReserved = errors.New("tool output has a top-level event_id, which a package payload must not carry")

// Envelope has the fields and wire form of output.Envelope.
type Envelope struct {
	SchemaVersion int             `json:"schema_version"`
	EventID       string          `json:"event_id,omitempty"`
	UntrustedData json.RawMessage `json:"untrusted_data"`
}

// Mode is what a top-level event_id member of the payload becomes.
type Mode uint8

const (
	// Promote moves a string event_id to the envelope root (direct tools
	// without an issued token).
	Promote Mode = iota
	// Replace drops it, whatever its JSON type, for the issued token
	// (direct tools with one).
	Replace
	// Reject refuses it with ErrReserved (packaged tools).
	Reject
)

// Pack marshals value once, applies mode to a top-level event_id of those
// bytes, normalizes the payload, stamps token (Replace and Reject) and
// measures the final envelope against maxEnvelope. It returns the envelope
// and its encoding.
func Pack(value any, maxEnvelope, maxString int, mode Mode, token string) (Envelope, []byte, error) {
	if maxEnvelope <= 0 || maxString <= 0 {
		return Envelope{}, nil, fmt.Errorf("invalid output policy: envelope=%d string=%d", maxEnvelope, maxString)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return Envelope{}, nil, fmt.Errorf("marshal tool output: %w", err)
	}
	eventID, data, err := split(raw, mode)
	if err != nil {
		return Envelope{}, nil, err
	}
	if mode == Promote && eventID != "" && retrieved.Opaque(eventID, MaxEventID) != eventID {
		return Envelope{}, nil, errors.New("tool output event_id is not a bounded opaque token")
	}
	if mode != Promote {
		eventID = token
	}
	if data, err = normalizeData(data, maxString); err != nil {
		return Envelope{}, nil, err
	}
	e := Envelope{SchemaVersion: schemaVersion, EventID: eventID, UntrustedData: data}
	wire, err := json.Marshal(e)
	if err != nil {
		return Envelope{}, nil, fmt.Errorf("measure tool-result envelope: %w", err)
	}
	if len(wire) > maxEnvelope {
		return Envelope{}, nil, fmt.Errorf("%w: schema-v2 envelope is %d bytes (max %d)", ErrTooLarge, len(wire), maxEnvelope)
	}
	return e, wire, nil
}

// split takes a top-level event_id out of an object payload as mode says.
// Any other payload is returned unchanged.
func split(raw []byte, mode Mode) (string, json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", raw, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", nil, fmt.Errorf("decode object tool output: %w", err)
	}
	eventRaw, ok := fields["event_id"]
	if !ok {
		return "", raw, nil
	}
	var eventID string
	switch mode {
	case Reject:
		return "", nil, ErrReserved
	case Promote:
		if err := json.Unmarshal(eventRaw, &eventID); err != nil {
			return "", nil, fmt.Errorf("decode tool output event_id: %w", err)
		}
	}
	delete(fields, "event_id")
	data, err := json.Marshal(fields)
	if err != nil {
		return "", nil, fmt.Errorf("marshal untrusted_data: %w", err)
	}
	return eventID, data, nil
}

// normalizeData recursively normalizes every JSON string value and every
// dynamic object key. Tool projectors retain their tighter semantic caps;
// this is the exhaustive backstop for fields missed by that review. UseNumber
// prevents the round trip from losing precision on large integer values.
func normalizeData(raw []byte, maxStringBytes int) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("decode untrusted_data: %w", err)
	}
	if err := requireJSONEOF(dec); err != nil {
		return nil, err
	}
	normalized, err := normalizeValue(value, maxStringBytes)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("marshal normalized untrusted_data: %w", err)
	}
	return json.RawMessage(out), nil
}

func requireJSONEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("decode untrusted_data: multiple JSON values")
		}
		return fmt.Errorf("decode untrusted_data trailing data: %w", err)
	}
	return nil
}

// MaxJSONKeyBytes is output.MaxJSONKeyBytes.
const MaxJSONKeyBytes = 512

func normalizeValue(value any, maxStringBytes int) (any, error) {
	switch v := value.(type) {
	case string:
		return retrieved.Block(v, maxStringBytes), nil
	case []any:
		for i := range v {
			normalized, err := normalizeValue(v[i], maxStringBytes)
			if err != nil {
				return nil, err
			}
			v[i] = normalized
		}
		return v, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			normalizedKey := retrieved.Inline(key, MaxJSONKeyBytes)
			if _, exists := out[normalizedKey]; exists {
				return nil, errors.New("normalize untrusted_data: object keys collide after normalization")
			}
			normalizedChild, err := normalizeValue(child, maxStringBytes)
			if err != nil {
				return nil, err
			}
			out[normalizedKey] = normalizedChild
		}
		return out, nil
	default:
		return value, nil
	}
}
