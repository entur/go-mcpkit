// Package output defines the result envelope shared by every MCP tool. Tool
// handlers keep their own typed outputs; the registration boundary moves
// those payloads below untrusted_data and promotes the signed event_id used
// for feedback.
//
// The JSON object boundary is the delimiter. Values are always produced by
// encoding/json before they become json.RawMessage, so externally authored
// quotes, braces, and fake sibling fields cannot escape untrusted_data. This
// is defence in depth rather than semantic prompt-injection prevention: an
// MCP host must still treat the subtree as data and enforce confirmation,
// least privilege, and egress policy outside the model.
package output

import (
	"encoding/json"

	"github.com/entur/go-mcpkit/internal/pack"
)

// SchemaVersion is the tool-result contract version.
const SchemaVersion = 2

const (
	KiB = 1024

	// MaxJSONKeyBytes bounds dynamic map keys such as trace/profile/metric
	// labels. Struct property names pass through unchanged and are far shorter.
	MaxJSONKeyBytes = pack.MaxJSONKeyBytes
)

// Policy is the final, centrally enforced backstop for one tool's successful
// result. MaxEnvelopeBytes includes the complete schema-v2 object, including
// event_id and JSON property overhead. Tool-level projectors should use
// tighter field and collection limits where they can preserve domain-specific
// truncation metadata; this policy guarantees that a missed string or
// multiplicative array still cannot create an unbounded MCP result.
type Policy struct {
	MaxEnvelopeBytes int
	MaxStringBytes   int
}

// Envelope is the public wire shape returned by every successful MCP tool.
// UntrustedData is encoded only from a server-produced Go value; callers must
// never construct it from unchecked raw JSON.
type Envelope struct {
	SchemaVersion int             `json:"schema_version"`
	EventID       string          `json:"event_id,omitempty"`
	UntrustedData json.RawMessage `json:"untrusted_data"`
}

// Wrap converts a typed tool output into the v2 public envelope. A top-level
// string event_id is removed from the payload and promoted to the envelope
// root. Non-object outputs are valid and remain unchanged below
// untrusted_data.
func Wrap(value any, policy Policy) (Envelope, error) {
	e, _, err := pack.Pack(value, policy.MaxEnvelopeBytes, policy.MaxStringBytes, pack.Promote, "")
	return Envelope(e), err
}
