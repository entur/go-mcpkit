package mcpkit

import (
	"context"
	"time"
)

// Observer receives tool events. Every field is optional. Callbacks are
// trusted application code and must not panic: they run synchronously on the
// call's goroutine, and a panicking Started skips the call's Completed. They
// cannot change a call's outcome and see sizes and status, never arguments or
// results, except PackFailure.Err and Recovery, which can quote a result's
// own encoding error or a panic value and are sensitive server-side data.
type Observer struct {
	// Registered fires once per registration, on each endpoint a tool is
	// registered on.
	Registered func(tool string)
	// Started fires when a call reaches the tool boundary, before its token
	// is issued and its input validated.
	Started func(context.Context, Start)
	// Completed fires exactly once per call that Started, after the final
	// result is packed, a recovered panic included.
	Completed func(context.Context, Completion)
	// PackFailed fires when a result could not be packed into the envelope,
	// or the issuer returned an invalid token.
	PackFailed func(context.Context, PackFailure)
	// Recovered fires when the issuer, a write policy's or package's
	// Authorize, an approval callback (Principal, TrustClient, Prepare,
	// Commit), a handler or result packing panicked; the call then answers
	// the effective fallback text.
	Recovered func(context.Context, Recovery)
}

// Start describes a call as it reaches the boundary.
type Start struct {
	Tool string
	// Endpoint names the endpoint; Package is zero for a direct tool.
	Endpoint string
	Package  PackageInfo
	// ReadOnly is false for a write tool. It describes the declaration, not
	// what the handler does.
	ReadOnly bool
	// InputBytes is the length of the raw arguments JSON; HasInput is false
	// when the request carried no parameters.
	InputBytes int
	HasInput   bool
	// Continuation reports that the request carries requestState or
	// inputResponses: unverified request shape, never approval.
	Continuation bool
}

// Completion describes a finished call.
type Completion struct {
	Tool string
	// Endpoint names the endpoint; Package is zero for a direct tool.
	Endpoint string
	Package  PackageInfo
	// ReadOnly is false for a write tool. It describes the declaration; it
	// does not prove whether a write committed.
	ReadOnly bool
	// EventID is the token Options.EventID issued and the call accepted,
	// never one a payload carried.
	EventID  string
	Duration time.Duration
	// OutputBytes is the length of the result's single text content: the
	// envelope or the failure text; 0 for a challenge, which carries no
	// content. HasOutput reports whether a result was
	// produced; since panics are recovered it is false only when the handler's
	// goroutine exited through runtime.Goexit.
	OutputBytes int
	HasOutput   bool
	// IsError is the response's status. For a write it is not proof that
	// nothing was written.
	IsError bool
	// Approval is how far the call got through the approval gate of a
	// Prepare write. A challenge completes with HasOutput true, IsError
	// false, OutputBytes 0 and ApprovalRequested.
	Approval ApprovalStep
	// HandlerStarted reports that Handle, a projected handler or a plan's
	// Commit was entered; it never proves that anything was persisted.
	HandlerStarted bool
	// ApprovalOf is the event_id of the call that issued the challenge this
	// call redeemed, reported only once the challenge's outer tag verified;
	// empty when that call had no token.
	ApprovalOf string
}

// PackFailure describes a result that could not be packed, or an invalid
// issued token. Err is the cause. Marshal is never set: the envelope is
// encoded once, while it is measured, and a failure there is in Err.
type PackFailure struct {
	Tool    string
	Err     error
	Marshal bool
}

// Recovery describes a panic recovered at the tool boundary. Value is what
// was passed to panic and Stack the panicking goroutine's stack; both can
// hold argument or result data, so keep them server-side.
type Recovery struct {
	Tool  string
	Value any
	Stack []byte
}
