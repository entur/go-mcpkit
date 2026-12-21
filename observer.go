package mcpkit

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Observer receives tool and request events. Every field is optional.
// Callbacks are trusted application code and must not panic: they run
// synchronously on the call's goroutine (an undispatched HTTP call's on the
// request's), and a panicking Started skips the call's Completed. They cannot
// change a call's outcome and see sizes and status, never arguments or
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
	// result is packed and the answer chosen, a recovered panic included.
	Completed func(context.Context, Completion)
	// PackFailed fires when a result could not be packed into the envelope,
	// or the issuer returned an invalid token.
	PackFailed func(context.Context, PackFailure)
	// Recovered fires when the issuer, a write policy's or package's
	// Authorize, an approval callback (Principal, TrustClient, Prepare,
	// Commit), a handler or result packing panicked; the call then answers
	// the effective fallback text, except a run that answers tasks/get, which
	// answers a JSON-RPC internal error instead (ADR 0007). It also fires for
	// a panic in task processing, which answers that error too; Tool is then
	// empty when no tool is known yet. tasks/cancel and tasks/update fire
	// Request and, on such a panic, Recovered, never Started, Completed or
	// PackFailed.
	Recovered func(context.Context, Recovery)
	// Request fires once for each incoming JSON-RPC call (a request with an
	// ID), tools/call included, whose dispatch returns, on HTTP or stdio, and
	// once for a single HTTP call the SDK summarised, if the transport returns
	// normally without dispatching it. It runs on the dispatch or the HTTP
	// goroutine.
	Request func(context.Context, RequestSummary)
}

// RequestSummary describes one incoming call. It reports what dispatch
// returned, never what was delivered, and never carries the request ID,
// params, a tool name, an error message or a result.
type RequestSummary struct {
	// Endpoint names the endpoint.
	Endpoint string
	// Method is one of the call methods the kit serves, or "unknown".
	Method string
	// Outcome is "result", "undispatched", one of the JSON-RPC error codes
	// "-32700", "-32600", "-32601", "-32602", "-32603", "-32020" or
	// "-32021", or "other_error".
	Outcome string
	// Duration runs from the SDK's summary of a single HTTP call, or from
	// dispatch entry otherwise, to dispatch return or, for an undispatched
	// call, the transport's return.
	Duration time.Duration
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
	// Poll reports that the run answers tasks/get (ADR 0007); InputBytes is
	// then the size of the sealed arguments.
	Poll bool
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
	// Task is how the answer used the run (ADR 0007). The sizes and flags
	// above describe the run, also when the answer discards it.
	Task TaskStep
}

// TaskStep is how a call's answer used its run.
type TaskStep uint8

const (
	TaskNone      TaskStep = iota // an ordinary answer, the fallback included
	TaskCreated                   // answered with a task
	TaskWorking                   // a poll answered working
	TaskCompleted                 // a poll answered with its result, a tool error included
	TaskUnused                    // the answer used no part of the run
)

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

// pendingCall is the call an HTTP request's summary announced (ADR 0009).
type pendingCall struct {
	method string
	start  time.Time
}

// requestRecord holds the call of one HTTP request until dispatch or the
// transport's return claims it; whichever takes it first reports it.
type requestRecord struct{ call atomic.Pointer[pendingCall] }

type requestRecordKey struct{}

// observeRequests is the receiving middleware, outermost on the endpoint,
// that reports every dispatched call. A request without a valid ID, a
// notification say, passes through unreported and unclaimed.
func (ep *Endpoint) observeRequests(next mcp.MethodHandler) mcp.MethodHandler {
	report := ep.b.observer.Request
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if !req.GetID().IsValid() {
			return next(ctx, method, req)
		}
		start := time.Now()
		if rec, ok := ctx.Value(requestRecordKey{}).(*requestRecord); ok {
			if p := rec.call.Swap(nil); p != nil {
				start = p.start
			}
		}
		res, err := next(ctx, method, req)
		elapsed := time.Since(start)
		report(ctx, RequestSummary{Endpoint: ep.name, Method: requestMethod(method), Outcome: requestOutcome(res, err), Duration: elapsed})
		return res, err
	}
}

// recordCall is the transport's request summary: it records a single call
// for dispatch to claim and never reports.
func recordCall(ctx context.Context, s mcp.StreamableHTTPRequestSummary) {
	if !s.RequestID.IsValid() {
		return
	}
	if rec, ok := ctx.Value(requestRecordKey{}).(*requestRecord); ok {
		rec.call.Store(&pendingCall{method: requestMethod(s.Method), start: time.Now()})
	}
}

// observeUndispatched sits directly around the transport and, once it
// returned normally, reports a summarised call that never reached dispatch.
func observeUndispatched(endpoint string, report func(context.Context, RequestSummary), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := new(requestRecord)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestRecordKey{}, rec)))
		if p := rec.call.Swap(nil); p != nil {
			report(r.Context(), RequestSummary{Endpoint: endpoint, Method: p.method, Outcome: "undispatched", Duration: time.Since(p.start)})
		}
	})
}

// requestMethod bounds a method to the calls the kit serves.
func requestMethod(method string) string {
	switch method {
	case "initialize", "ping", "server/discover", "tools/list", "tools/call", "prompts/list", "prompts/get",
		"resources/list", "resources/templates/list", "resources/read", "resources/subscribe",
		"resources/unsubscribe", "completion/complete", "logging/setLevel", "subscriptions/listen",
		methodTaskGet, methodTaskCancel, methodTaskUpdate:
		return method
	}
	return "unknown"
}

// requestOutcome bounds what dispatch returned. The error comes first: the
// SDK returns a typed nil result beside an unknown tool's error.
func requestOutcome(res mcp.Result, err error) string {
	if err == nil {
		if res == nil {
			return "-32603"
		}
		return "result"
	}
	var wire *jsonrpc.Error
	if !errors.As(err, &wire) || wire == nil {
		return "-32603"
	}
	switch wire.Code {
	case jsonrpc.CodeParseError, jsonrpc.CodeInvalidRequest, jsonrpc.CodeMethodNotFound, jsonrpc.CodeInvalidParams, jsonrpc.CodeInternalError,
		mcp.CodeHeaderMismatch, mcp.CodeMissingRequiredClientCapabilities:
		return strconv.FormatInt(wire.Code, 10)
	}
	return "other_error"
}
