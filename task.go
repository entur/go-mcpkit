package mcpkit

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TaskPolicy lets a read tool answer a call with a task while its
// observation is pending (ADR 0007). The tool observes one job, identified
// by the tool, its validated argument bytes and the selector. It checks the
// caller's access to the job on every run, and on a poll returns
// ErrNoTaskObservation when it cannot observe the job.
type TaskPolicy[O any] struct {
	// Pending reports whether out, one successful result of Handle, is not
	// final and, if so, the selector that identifies the observed job beyond
	// the arguments: at most 32 bytes, empty when the arguments suffice. It
	// must be fast, deterministic for out and free of effects.
	Pending func(out O) (selector string, pending bool)
	// PollInterval is suggested to the client: whole seconds from 1 s to 5 min.
	PollInterval time.Duration
	// TTL is a task's lifetime from creation: whole seconds from 1 min to 24 h,
	// and at least four poll intervals.
	TTL time.Duration
}

// Tasks is an endpoint's consent to answer calls with tasks. The endpoint
// keeps a copy and derives its keys at creation.
type Tasks struct {
	// Audience names the deployment and environment: non-blank, at most 256
	// bytes. Never taken from a request.
	Audience string
	// Keys holds 1 to 4 keys. Keys[0] seals; every key opens.
	Keys []TaskKey
	// Principal returns the verified identity of the caller: 1 to 1024 bytes
	// that encode its verified issuer, principal kind, subject and tenant
	// unambiguously. Required on a Protected endpoint, nil on a
	// PublicReadOnly one.
	Principal func(context.Context) (string, error)
}

// TaskKey is one key of a task key ring.
type TaskKey struct {
	ID     string // [A-Za-z0-9_-]{1,32}, unique in the ring
	Secret []byte // 32 to 64 bytes dedicated to the tasks of one audience; see ADR 0007, "Handle"
}

// ErrNoTaskObservation is what a handler returns on a poll when it could
// not observe the job.
var ErrNoTaskObservation = errors.New("mcpkit: no task observation")

type pollKey struct{}

// PollSelector returns the sealed selector and true while a run answers
// tasks/get, its observers included. Otherwise it returns "", false.
func PollSelector(ctx context.Context) (string, bool) {
	selector, ok := ctx.Value(pollKey{}).(string)
	return selector, ok
}

// The task format's fixed values and bounds (ADR 0007).
const (
	taskRevision     = "2026-07-28"
	taskExtension    = "io.modelcontextprotocol/tasks"
	taskTag          = "go-mcpkit/tasks/v1"
	taskIDPrefix     = "t1."
	methodTaskGet    = "tasks/get"
	methodTaskCancel = "tasks/cancel"
	methodTaskUpdate = "tasks/update"

	minTaskBody      = 8 << 10
	maxTaskKeys      = 4
	maxTaskToolName  = 128
	maxTaskArguments = 2 << 10
	maxSelectorBytes = 32
	maxTaskID        = 3 << 10
	taskSkew         = 30 * time.Second
	minPollInterval  = time.Second
	maxPollInterval  = 5 * time.Minute
	minTaskTTL       = time.Minute
	maxTaskTTL       = 24 * time.Hour
	pollsPerTTL      = 4
	taskFields       = 5
	timeBytes        = 8
	lengthBytes      = 4 // enc's field length
)

var (
	errTaskInternal   = &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "Internal error"}
	errTaskNotFound   = &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Task not found"}
	errTaskNoInput    = &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Task has no outstanding input"}
	errHeaderMismatch = &jsonrpc.Error{Code: mcp.CodeHeaderMismatch, Message: "Header mismatch"}
	errTaskUndeclared = &jsonrpc.Error{Code: mcp.CodeMissingRequiredClientCapabilities, Message: "Missing required client capability",
		Data: json.RawMessage(`{"requiredCapabilities":{"extensions":{"` + taskExtension + `":{}}}}`)}
	errTaskNotServed = &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "Method not found"}
)

// taskPolicy is an endpoint's frozen Tasks.
type taskPolicy struct {
	audience  string
	keys      []taskKey // keys[0] seals
	principal func(context.Context) (string, error)
}

// taskKey holds one ring key's cipher; the secret is not kept.
type taskKey struct {
	id   string
	aead cipher.AEAD
}

// freezeTasks validates t for an endpoint of the given posture and returns
// the endpoint's copy; nil stays nil.
func freezeTasks(t *Tasks, kind accessKind) (*taskPolicy, error) {
	switch {
	case t == nil:
		return nil, nil
	case kind != accessProtected && kind != accessPublic:
		return nil, errors.New("tasks are served only on a Protected or PublicReadOnly endpoint")
	case (t.Principal != nil) != (kind == accessProtected):
		return nil, errors.New("tasks need Principal on a Protected endpoint and none on a PublicReadOnly one")
	case !boundedText(t.Audience, maxAudienceBytes):
		return nil, errors.New("task audience must be non-blank valid UTF-8 of at most 256 bytes")
	case len(t.Keys) == 0 || len(t.Keys) > maxTaskKeys:
		return nil, errors.New("tasks need 1 to 4 keys")
	}
	p := &taskPolicy{audience: t.Audience, principal: t.Principal}
	for i, k := range t.Keys {
		switch {
		case !taskKeyID(k.ID):
			return nil, fmt.Errorf("task key %d: ID must match [A-Za-z0-9_-]{1,32}", i)
		case len(k.Secret) < minSecretBytes || len(k.Secret) > maxSecretBytes:
			return nil, fmt.Errorf("task key %q: the secret must have 32 to 64 bytes", k.ID)
		}
		for _, o := range t.Keys[:i] {
			if o.ID == k.ID || bytes.Equal(o.Secret, k.Secret) {
				return nil, fmt.Errorf("task key %q repeats an ID or a secret", k.ID)
			}
		}
		block, err := aes.NewCipher(mac(k.Secret, []byte(taskTag)))
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, err
		}
		p.keys = append(p.keys, taskKey{id: k.ID, aead: aead})
	}
	return p, nil
}

func taskKeyID(s string) bool {
	return len(s) > 0 && len(s) <= maxKeyIDBytes &&
		!strings.ContainsFunc(s, func(r rune) bool { return !nameRune(r) && r != '_' && r != '-' })
}

// checkTaskTool applies the registration rules of a task tool on ep.
func (ep *Endpoint) checkTaskTool(name string, pending bool, poll, ttl time.Duration) error {
	switch {
	case ep.tasks == nil:
		return errors.New("a task policy needs an endpoint with Tasks")
	case len(name) > maxTaskToolName:
		return errors.New("a task tool's name has at most 128 bytes")
	case !pending:
		return errors.New("a task policy needs Pending")
	case poll < minPollInterval || poll > maxPollInterval || poll%time.Second != 0:
		return errors.New("a task poll interval must be whole seconds from 1 s to 5 min")
	case ttl < minTaskTTL || ttl > maxTaskTTL || ttl%time.Second != 0 || ttl < pollsPerTTL*poll:
		return errors.New("a task TTL must be whole seconds from 1 min to 24 h, and at least four poll intervals")
	}
	return nil
}

// taskTool is a committed direct read with its frozen task policy.
type taskTool struct {
	c         *callee
	pending   func(any) (string, bool)
	poll, ttl time.Duration
}

func (t *taskTool) ttlMs() uint64 { return uint64(max(t.ttl.Milliseconds(), 0)) }

// taskHandle is an opened taskId.
type taskHandle struct {
	id              string
	issued, expires uint64 // Unix milliseconds
	raw             json.RawMessage
	selector        string
	tool            *taskTool
}

// installTasks registers the task methods and the task middleware on an
// endpoint with a committed task tool, at seal; any other endpoint is left
// unchanged. A task method go-sdk defines fails.
func (ep *Endpoint) installTasks() error {
	if len(ep.eligible) == 0 {
		return nil
	}
	// Reached only off a configured HTTP route: the middleware answers every
	// task method on one.
	notServed := func(context.Context, *mcp.ServerSession, *taskParams) (*taskAck, error) { return nil, errTaskNotServed }
	for _, m := range []string{methodTaskGet, methodTaskCancel, methodTaskUpdate} {
		if err := mcp.AddReceivingCustomMethod(ep.server, m, notServed); err != nil {
			return err
		}
	}
	ep.server.AddReceivingMiddleware(ep.taskMiddleware)
	return nil
}

// taskParams are a task method's params; taskId stays raw, so no value fails
// decoding.
type taskParams struct {
	mcp.ParamsBase
	TaskID json.RawMessage `json:"taskId"`
}

// taskAck is the empty acknowledgement of tasks/cancel.
type taskAck struct {
	mcp.ResultBase
	ResultType string `json:"resultType"`
}

// taskResult is a task answer: a created task or a polled one.
type taskResult struct {
	mcp.ResultBase
	ResultType     string        `json:"resultType"`
	TaskID         string        `json:"taskId"`
	Status         string        `json:"status"`
	CreatedAt      string        `json:"createdAt"`
	LastUpdatedAt  string        `json:"lastUpdatedAt"`
	TTLMs          int64         `json:"ttlMs"`
	PollIntervalMs int64         `json:"pollIntervalMs"`
	Result         *inlineResult `json:"result,omitempty"`
}

// inlineResult is a completed poll's packed CallToolResult, with no
// resultType or _meta of its own.
type inlineResult struct {
	Content           []mcp.Content `json:"content"`
	StructuredContent any           `json:"structuredContent,omitempty"`
	IsError           bool          `json:"isError,omitempty"`
}

// taskMiddleware is the endpoint's task processing, inside request
// observation and outside content. It acts only on a configured HTTP route.
func (ep *Endpoint) taskMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		route, ok := routeFrom(ctx)
		if !ok {
			return next(ctx, method, req)
		}
		switch method {
		case "server/discover":
			return withTaskExtension(next(ctx, method, req))
		case "subscriptions/listen":
			if _, err := ep.guarded(ctx, new(string), func() (mcp.Result, error) { return nil, listenRefusal(ctx, req) }); err != nil {
				return nil, err
			}
		case "tools/call":
			return ep.callTask(ctx, route, method, req, next)
		case methodTaskGet, methodTaskCancel, methodTaskUpdate:
			return ep.answerTask(ctx, route, method, req)
		}
		return next(ctx, method, req)
	}
}

// withTaskExtension adds the extension to a copy of the discovered
// capabilities.
func withTaskExtension(res mcp.Result, err error) (mcp.Result, error) {
	d, ok := res.(*mcp.DiscoverResult)
	if err != nil || !ok || d.Capabilities == nil {
		return res, err
	}
	out, caps := *d, *d.Capabilities
	caps.Extensions = maps.Clone(caps.Extensions)
	caps.AddExtension(taskExtension, nil)
	out.Capabilities = &caps
	return &out, nil
}

// guarded runs task work f under task recovery: a panic answers the fixed
// internal error, and reaches Recovered once, outside the recovery, with the
// tool name *tool holds by then, empty when none is known.
func (ep *Endpoint) guarded(ctx context.Context, tool *string, f func() (mcp.Result, error)) (mcp.Result, error) {
	var rec *Recovery
	res, err := func() (res mcp.Result, err error) {
		defer func() {
			if v := recover(); v != nil {
				rec = &Recovery{Tool: *tool, Value: v, Stack: debug.Stack()}
				res, err = nil, errTaskInternal
			}
		}()
		return f()
	}()
	ep.recovered(ctx, rec)
	return res, err
}

func (ep *Endpoint) recovered(ctx context.Context, rec *Recovery) {
	if rec != nil && ep.b.observer.Recovered != nil {
		ep.b.observer.Recovered(ctx, *rec)
	}
}

// declares reports whether the request's own params._meta declares protocol
// 2026-07-28 and the extension. Session state never decides.
func declares(req mcp.Request) bool {
	if !mcp.HasParams(req) {
		return false
	}
	meta := req.GetParams().GetMeta()
	if v, _ := meta[mcp.MetaKeyProtocolVersion].(string); v != taskRevision {
		return false
	}
	caps, _ := meta[mcp.MetaKeyClientCapabilities].(map[string]any)
	extensions, _ := caps["extensions"].(map[string]any)
	_, ok := extensions[taskExtension].(map[string]any)
	return ok
}

// identity returns the caller's identity for the binding: Principal's on a
// Protected endpoint, empty on a PublicReadOnly one. False means no valid
// identity.
func (p *taskPolicy) identity(ctx context.Context) (string, bool) {
	if p.principal == nil {
		return "", true
	}
	principal, err := p.principal(ctx)
	return principal, err == nil && principal != "" && len(principal) <= maxPrincipalBytes
}

// binding is the associated data of a handle.
func (ep *Endpoint) binding(route, principal string) []byte {
	return enc([]byte(taskTag), []byte(ep.tasks.audience), []byte(ep.name), []byte(route), []byte(ep.profile.name()),
		[]byte(principal))
}

// callTask answers a tools/call. A call to an eligible tool that declares the
// extension, carries at most 2 KiB of arguments and has a valid identity is a
// creation candidate, run here; every other call takes the ordinary path.
func (ep *Endpoint) callTask(ctx context.Context, route, method string, req mcp.Request, next mcp.MethodHandler) (mcp.Result, error) {
	call, _ := req.(*mcp.CallToolRequest)
	t := ep.eligible[call.Params.Name]
	if t == nil {
		return next(ctx, method, req)
	}
	var tr *taskRun
	_, err := ep.guarded(ctx, &t.c.name, func() (mcp.Result, error) {
		args := call.Params.Arguments
		if !declares(req) || len(args) > maxTaskArguments {
			return nil, nil
		}
		principal, ok := ep.tasks.identity(ctx)
		if !ok {
			return nil, nil
		}
		raw := json.RawMessage("{}")
		if len(args) > 0 {
			raw = slices.Clone(args)
		}
		tr = &taskRun{tool: t, raw: raw, binding: ep.binding(route, principal)}
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	if tr == nil {
		return next(ctx, method, req)
	}
	ep.run(ctx, t.c, call, tr.raw, tr)
	return tr.res, tr.err
}

// answerTask answers a task method in ADR 0007's order. Only tasks/get runs
// a tool, through the same call boundary as a call.
func (ep *Endpoint) answerTask(ctx context.Context, route, method string, req mcp.Request) (mcp.Result, error) {
	var h taskHandle
	var tool string
	poll, _ := req.(*mcp.ServerRequest[*taskParams])
	res, err := ep.guarded(ctx, &tool, func() (mcp.Result, error) {
		if !declares(req) {
			return nil, errTaskUndeclared
		}
		// Declared, so params are present; on a route, so are the headers.
		raw, id := poll.Params.TaskID, ""
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &id) != nil {
			return nil, errTaskNotFound
		}
		if names := poll.Extra.Header.Values("Mcp-Name"); len(names) != 1 || !nameIs(names[0], id) {
			x, _ := ctx.Value(taskExchangeKey{}).(*taskExchange)
			x.mismatch.Store(true)
			return nil, errHeaderMismatch
		}
		principal, ok := ep.tasks.identity(ctx)
		if !ok {
			return nil, errTaskNotFound
		}
		if h, ok = ep.open(id, ep.binding(route, principal), time.Now()); !ok {
			return nil, errTaskNotFound
		}
		tool = h.tool.c.name
		switch method {
		case methodTaskUpdate:
			return nil, errTaskNoInput
		case methodTaskCancel:
			return &taskAck{ResultType: "complete"}, nil
		}
		return nil, nil
	})
	if res != nil || err != nil {
		return res, err
	}
	call := &mcp.CallToolRequest{Session: poll.Session, Extra: poll.Extra, ID: poll.ID,
		Params: &mcp.CallToolParamsRaw{Meta: poll.Params.Meta, Name: h.tool.c.name, Arguments: h.raw}}
	tr := &taskRun{tool: h.tool, handle: &h}
	ep.run(context.WithValue(ctx, pollKey{}, h.selector), h.tool.c, call, h.raw, tr)
	return tr.res, tr.err
}

// taskRun is the task side of one run: the decision respond takes before
// packing, and the answer chosen from the run.
type taskRun struct {
	tool    *taskTool
	raw     json.RawMessage // creation only: the detached argument bytes
	binding []byte          // creation only
	handle  *taskHandle     // a poll only
	// Set by decide: Pending's answer, or its recovered panic. pending stays
	// false unless Pending returned.
	selector string
	pending  bool
	panicked *Recovery
	// The wire answer.
	res mcp.Result
	err error
}

// decide calls Pending once on a successful handler's output, under its own
// recovery, so packing still follows a panic.
func (tr *taskRun) decide(out any) {
	defer func() {
		if v := recover(); v != nil {
			tr.panicked = &Recovery{Tool: tr.tool.c.name, Value: v, Stack: debug.Stack()}
		}
	}()
	tr.selector, tr.pending = tr.tool.pending(out)
}

// answer chooses the wire answer from the run under task recovery, reports
// any task panic, and returns how the answer used the run.
func (tr *taskRun) answer(ctx context.Context, ep *Endpoint, o outcome) TaskStep {
	var step TaskStep
	_, err := ep.guarded(ctx, &tr.tool.c.name, func() (mcp.Result, error) {
		step = tr.choose(ep, o)
		return nil, nil
	})
	ep.recovered(ctx, tr.panicked)
	if err != nil || tr.panicked != nil {
		tr.res, tr.err = nil, errTaskInternal
		return TaskUnused
	}
	return step
}

// choose maps the run to the answer of a creation candidate or a poll; answer
// discards it when Pending panicked.
func (tr *taskRun) choose(ep *Endpoint, o outcome) TaskStep {
	t, now := tr.tool, unixMilli(time.Now())
	if tr.handle == nil {
		if o.rec != nil || !tr.pending || len(tr.selector) > maxSelectorBytes {
			tr.res = o.res
			return TaskNone
		}
		expires := now + t.ttlMs()
		tr.res = &taskResult{ResultType: "task", TaskID: ep.seal(t.c.name, now, expires, tr.raw, tr.selector, tr.binding),
			Status: "working", CreatedAt: stamp(now), LastUpdatedAt: stamp(now), TTLMs: t.ttl.Milliseconds(),
			PollIntervalMs: t.poll.Milliseconds()}
		return TaskCreated
	}
	h := tr.handle
	polled := &taskResult{ResultType: "complete", TaskID: h.id, CreatedAt: stamp(h.issued), LastUpdatedAt: stamp(max(now, h.issued)),
		TTLMs: int64(min(h.expires-h.issued, math.MaxInt64)), PollIntervalMs: t.poll.Milliseconds()}
	switch {
	case o.rec != nil, !o.started, errors.Is(o.err, ErrNoTaskObservation):
	case !tr.pending && o.pack == nil:
		polled.Status = "completed"
		polled.Result = &inlineResult{Content: o.res.Content, StructuredContent: o.res.StructuredContent, IsError: o.res.IsError}
		tr.res = polled
		return TaskCompleted
	case tr.pending && tr.selector == h.selector:
		polled.Status = "working"
		tr.res = polled
		return TaskWorking
	}
	tr.err = errTaskInternal
	return TaskUnused
}

// seal mints a taskId under the endpoint's first key.
func (ep *Endpoint) seal(tool string, issued, expires uint64, raw json.RawMessage, selector string, binding []byte) string {
	k := ep.tasks.keys[0]
	plain := enc([]byte(tool), u64(issued), u64(expires), raw, []byte(selector))
	sealed := k.aead.Seal(nil, nil, plain, binding) //nolint:gosec // G407: NewGCMWithRandomNonce draws the nonce; Seal takes none.
	return taskIDPrefix + k.id + "." + base64.RawURLEncoding.EncodeToString(sealed)
}

// open parses id strictly, selects its key and authenticates it under
// binding before it reads any field, then requires an eligible tool and a
// live lifetime within that tool's TTL. Every refusal is the same false.
func (ep *Endpoint) open(id string, binding []byte, at time.Time) (taskHandle, bool) {
	if len(id) > maxTaskID {
		return taskHandle{}, false
	}
	rest, ok := strings.CutPrefix(id, taskIDPrefix)
	kid, body, cut := strings.Cut(rest, ".")
	i := slices.IndexFunc(ep.tasks.keys, func(k taskKey) bool { return k.id == kid })
	if !ok || !cut || i < 0 {
		return taskHandle{}, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(body)
	// The decoder skips line breaks; only the canonical encoding opens.
	if err != nil || base64.RawURLEncoding.EncodeToString(sealed) != body {
		return taskHandle{}, false
	}
	plain, err := ep.tasks.keys[i].aead.Open(nil, nil, sealed, binding)
	if err != nil {
		return taskHandle{}, false
	}
	f, ok := splitFields(plain)
	if !ok || len(f[0]) == 0 || len(f[0]) > maxTaskToolName || len(f[1]) != timeBytes || len(f[2]) != timeBytes ||
		len(f[3]) == 0 || len(f[3]) > maxTaskArguments || len(f[4]) > maxSelectorBytes {
		return taskHandle{}, false
	}
	h := taskHandle{id: id, issued: binary.BigEndian.Uint64(f[1]), expires: binary.BigEndian.Uint64(f[2]), raw: f[3],
		selector: string(f[4]), tool: ep.eligible[string(f[0])]}
	now := unixMilli(at)
	switch {
	case h.tool == nil, h.expires < h.issued, h.expires-h.issued > h.tool.ttlMs(),
		h.issued > now && h.issued-now > uint64(taskSkew/time.Millisecond), now >= h.expires:
		return taskHandle{}, false
	}
	return h, true
}

// splitFields splits enc's encoding of exactly five fields.
func splitFields(b []byte) ([taskFields][]byte, bool) {
	var f [taskFields][]byte
	for i := range f {
		if len(b) < lengthBytes {
			return f, false
		}
		n := binary.BigEndian.Uint32(b)
		if b = b[lengthBytes:]; uint64(n) > uint64(len(b)) {
			return f, false
		}
		f[i], b = b[:n], b[n:]
	}
	return f, len(b) == 0
}

// unixMilli returns t as Unix milliseconds, never negative.
func unixMilli(t time.Time) uint64 { return uint64(max(t.UnixMilli(), 0)) }

// stamp renders Unix milliseconds as RFC 3339 in UTC with milliseconds.
func stamp(ms uint64) string {
	return time.UnixMilli(int64(min(ms, math.MaxInt64))).UTC().Format("2006-01-02T15:04:05.000Z")
}

// nameIs reports whether an Mcp-Name value is want, after decoding a value
// wrapped as =?base64?…?= with standard base64, as go-sdk does for the
// headers it checks. A wrapped value that does not decode is no name.
func nameIs(v, want string) bool {
	if inner, ok := strings.CutPrefix(v, "=?base64?"); ok {
		if inner, ok = strings.CutSuffix(inner, "?="); ok {
			b, err := base64.StdEncoding.DecodeString(inner)
			return err == nil && string(b) == want
		}
	}
	return v == want
}

type taskExchangeKey struct{}

// taskExchange is the request-local state of one HTTP request to a task
// endpoint. As the request body it returns the original reader's bytes and
// errors unchanged, keeps its Close, and copies what the transport reads.
type taskExchange struct {
	io.ReadCloser
	data []byte
	// listens is parsed once from data, since a batch's calls dispatch
	// concurrently: whether each subscriptions/listen call, by ID, names
	// task IDs.
	parse   sync.Once
	listens map[jsonrpc.ID]bool
	// mismatch is set when task processing answered -32020.
	mismatch atomic.Bool
}

func (x *taskExchange) Read(p []byte) (int, error) {
	n, err := x.ReadCloser.Read(p)
	x.data = append(x.data, p[:n]...)
	return n, err
}

// namesTaskIDs reports whether the body's subscriptions/listen call with id
// names task IDs in its own params.notifications.taskIds.
func (x *taskExchange) namesTaskIDs(id jsonrpc.ID) bool {
	x.parse.Do(func() {
		// A batch decodes into a fresh slice: decoding into one that holds
		// x.data would overwrite the copy.
		var msgs []json.RawMessage
		if body := bytes.TrimLeft(x.data, " \t\r\n"); len(body) > 0 && body[0] == '[' {
			if json.Unmarshal(body, &msgs) != nil {
				return
			}
		} else {
			msgs = []json.RawMessage{x.data}
		}
		x.listens = map[jsonrpc.ID]bool{}
		for _, m := range msgs {
			msg, err := jsonrpc.DecodeMessage(m)
			r, ok := msg.(*jsonrpc.Request)
			if err != nil || !ok || r.Method != "subscriptions/listen" {
				continue
			}
			// The SDK dispatches the first call with an ID and refuses a
			// repeat, so the first listen with an ID decides.
			if _, seen := x.listens[r.ID]; seen {
				continue
			}
			var params, notifications map[string]json.RawMessage
			var ids []json.RawMessage
			x.listens[r.ID] = json.Unmarshal(r.Params, &params) == nil && json.Unmarshal(params["notifications"], &notifications) == nil &&
				json.Unmarshal(notifications["taskIds"], &ids) == nil && len(ids) > 0
		}
	})
	return x.listens[id]
}

// taskWriter answers HTTP 400 in place of 200 when the request's task
// processing answered -32020, which go-sdk sends with no status of its own.
// Only a single 2026-07-28 call can carry that code: a declaring request's
// Mcp-Protocol-Version header must equal its protocol version, and go-sdk
// refuses batches from 2025-06-18 on. Everything else passes through.
type taskWriter struct {
	http.ResponseWriter
	x      *taskExchange
	status bool // a final status was written
}

func (w *taskWriter) WriteHeader(code int) {
	if code >= http.StatusOK && !w.status {
		w.status = true
		if code == http.StatusOK && w.x.mismatch.Load() {
			code = http.StatusBadRequest
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *taskWriter) Write(p []byte) (int, error) {
	if !w.status {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *taskWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// withExchange gives a task endpoint's request its exchange, as body and
// context value, and the writer that sets the status of -32020. It sits
// inside the configured body cap and enforces go-sdk's transport limit with
// the writer it receives, so neither limit holds the task writer. Other
// endpoints pass through. Eligibility is fixed once registration closes,
// before Handler returns.
func withExchange(ep *Endpoint, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(ep.eligible) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		// go-sdk bounds the body again at MaxRequestBodyBytes, with the writer
		// it receives; http.MaxBytesReader has the server close the connection
		// only through the writer it holds, which taskWriter cannot forward.
		// So the same limit is set here first with the writer the route
		// receives, and go-sdk's reader passes its error through. The limit follows the
		// transport option, which Handler leaves at zero: go-sdk's default.
		x := &taskExchange{ReadCloser: http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes)}
		r = r.WithContext(context.WithValue(r.Context(), taskExchangeKey{}, x))
		r.Body = x
		next.ServeHTTP(&taskWriter{ResponseWriter: w, x: x}, r)
	})
}

// listenRefusal answers a dispatched subscriptions/listen that names task
// IDs in its own params.notifications.taskIds without declaring the
// extension; nil leaves the request to the SDK.
func listenRefusal(ctx context.Context, req mcp.Request) error {
	if x, _ := ctx.Value(taskExchangeKey{}).(*taskExchange); x != nil && !declares(req) && x.namesTaskIDs(req.GetID()) {
		return errTaskUndeclared
	}
	return nil
}
