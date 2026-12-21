package mcpkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit/internal/kittest"
	"github.com/entur/go-mcpkit/internal/pack"
	"github.com/entur/go-mcpkit/output"
)

// ReadTool is a typed read-only tool. Its input schema is inferred from I and
// its output schema from O; Tool carries neither. A tool that changes state
// is a WriteTool, never a ReadTool.
type ReadTool[I, O any] struct {
	// Tool supplies the name, a non-blank title, the description and
	// optional annotations. The kit copies it and marks it read-only.
	Tool     *mcp.Tool
	Output   output.Policy
	Failures Failures
	// Handle runs only for input that validated and decoded into I. Its
	// error selects a Failures text and is never rendered.
	Handle func(context.Context, *mcp.CallToolRequest, I) (O, error)
	// Task, when set, lets a call answer with a task while its observation
	// is pending (ADR 0007). Only AddReadTool accepts it, on an endpoint with
	// Tasks.
	Task *TaskPolicy[O]
}

// AddReadTool registers t on ep. A tool with a task policy becomes eligible
// for tasks only when its registration commits.
func AddReadTool[I, O any](ep *Endpoint, t ReadTool[I, O]) error {
	p, err := prepareRead(ep, t, nil)
	if err != nil {
		return err
	}
	return ep.commit("", p.hook())
}

// WriteEffect is the single operation a WriteTool can perform (ADR 0008).
type WriteEffect string

const (
	// Additive adds a record and leaves existing records unchanged.
	Additive WriteEffect = ""
	// Update replaces or edits one live record at the expected revision,
	// retaining the previous revision.
	Update WriteEffect = "update"
	// SoftDelete moves one live application record at the expected revision
	// to a working trash bin. Infrastructure and permanent deletion are excluded.
	SoftDelete WriteEffect = "softDelete"
)

// WriteTool is a typed write. Its schemas are inferred from I and O.
// Set exactly one of Handle (host-managed, additive only) and Prepare
// (client approval of the exact change, ADR 0005).
type WriteTool[I, O any] struct {
	// Tool supplies the name, a non-blank title, description and optional
	// annotations. The kit sets readOnlyHint false, destructiveHint for
	// Update and SoftDelete, and idempotentHint from Idempotent. It preserves
	// openWorldHint and refuses contradictory hints.
	Tool *mcp.Tool
	// Effect defaults to Additive. Update and SoftDelete require Prepare
	// and an exact AllowedChanges entry at the endpoint and, for a package,
	// in the host policy. The module enforces the declared effect in its store.
	Effect WriteEffect
	// Idempotent is a reviewed promise of the handler and its sink that a
	// repeated call with the same arguments adds nothing more. The kit
	// publishes it and does not implement it.
	Idempotent bool
	Output     output.Policy
	// Failures answer every failure of the call. A failure is not proof that
	// nothing was written, so every text must hold for an unknown outcome.
	Failures Failures
	// Handle runs only for input that validated and decoded into I, after
	// every authorization check passed. Its error selects a Failures text
	// and is never rendered. The kit never retries or rolls back a call.
	Handle func(context.Context, *mcp.CallToolRequest, I) (O, error)
	// Prepare declares that every call needs approval of its exact content:
	// the write registers only on an endpoint whose WritePolicy has Approval.
	// It runs once per admitted round, for input that passed the approval
	// argument rules and decoded into I. It must be deterministic for the
	// approved proposal, detached, free of effects (no sink, quota
	// reservation or durable audit write), and honour ctx. Its error selects
	// a Failures text; the plan's Commit is the only effect.
	Prepare func(context.Context, I) (WritePlan[O], error)
}

// AddWriteTool registers t on ep, which must have a WritePolicy, and an
// Approval exactly when t declares Prepare.
func AddWriteTool[I, O any](ep *Endpoint, t WriteTool[I, O]) error {
	p, err := prepareWrite(ep, t, nil)
	if err != nil {
		return err
	}
	if err := p.hook().finish(); err != nil {
		return err
	}
	return ep.commit("", p)
}

// effect is a tool's declared effect, fixed by its declaration type.
type effect struct {
	write      bool
	change     WriteEffect
	idempotent bool // writes only
	approval   bool // a Prepare write
}

// prepareRead prepares t for ep; pk is nil for a direct tool, and Read
// refuses a packaged tool with a task policy.
func prepareRead[I, O any](ep *Endpoint, t ReadTool[I, O], pk *packaged) (*prepared, error) {
	p, err := prepareTyped(ep, t.Tool, effect{}, t.Output, t.Failures, t.Handle, pk)
	if err != nil || t.Task == nil {
		return p, err
	}
	policy := *t.Task
	if err := ep.checkTaskTool(p.desc.Name, policy.Pending != nil, policy.PollInterval, policy.TTL); err != nil {
		return nil, toolError(p.desc, err)
	}
	p.task = &taskTool{c: p.callee, poll: policy.PollInterval, ttl: policy.TTL,
		pending: func(v any) (string, bool) {
			out, _ := v.(O)
			return policy.Pending(out)
		}}
	return p, nil
}

// prepareWrite prepares t for ep; pk is nil for a direct tool.
func prepareWrite[I, O any](ep *Endpoint, t WriteTool[I, O], pk *packaged) (*prepared, error) {
	eff := effect{write: true, change: t.Effect, idempotent: t.Idempotent, approval: t.Prepare != nil}
	switch {
	case t.Handle != nil && t.Prepare != nil:
		return nil, toolError(t.Tool, errors.New("set exactly one of Handle and Prepare"))
	case t.Effect != Additive && t.Prepare == nil:
		return nil, toolError(t.Tool, errors.New("an update or deletion requires Prepare"))
	case t.Prepare == nil:
		return prepareTyped(ep, t.Tool, eff, t.Output, t.Failures, t.Handle, pk)
	}
	in, out, err := typedSchemas[I, O](ep, t.Tool, pk)
	if err != nil {
		return nil, err
	}
	p, err := ep.prepare(t.Tool, eff, in, out, t.Output, t.Failures, pk, nil)
	if err != nil {
		return nil, err
	}
	g := p.callee.gate
	g.decode = func(raw json.RawMessage) (any, error) {
		var in I
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, output.ErrInvalidArgument
		}
		return in, nil
	}
	g.prepare = func(ctx context.Context, v any) (plan, error) {
		wp, err := t.Prepare(ctx, v.(I))
		if err != nil {
			return plan{}, err
		}
		pl := plan{domain: wp.Domain, canonical: slices.Clone(wp.Canonical), text: wp.Text}
		if commit := wp.Commit; commit != nil {
			pl.commit = func(ctx context.Context) (any, error) { return commit(ctx) }
		}
		return pl, nil
	}
	return p, nil
}

// typedSchemas infers a typed tool's input schema and, except on
// ProfileM365, its output schema.
func typedSchemas[I, O any](ep *Endpoint, tool *mcp.Tool, pk *packaged) (in, out *jsonschema.Schema, err error) {
	if tool != nil && tool.InputSchema != nil {
		return nil, nil, toolError(tool, errors.New("the input schema is inferred; leave InputSchema nil"))
	}
	if in, err = jsonschema.For[I](nil); err != nil {
		return nil, nil, toolError(tool, fmt.Errorf("input schema: %w", err))
	}
	if ep.profile != ProfileM365 {
		out, err = output.SchemaFor[O](ep.schemaText)
	}
	if err == nil && pk != nil {
		var payload *jsonschema.Schema
		if payload, err = jsonschema.For[O](nil); err == nil {
			err = payloadEventID(payload)
		}
	}
	if err != nil {
		return nil, nil, toolError(tool, fmt.Errorf("output schema: %w", err))
	}
	return in, out, nil
}

// prepareTyped prepares a typed tool of either effect. Its handler runs only
// for input that validated and decoded into I.
func prepareTyped[I, O any](ep *Endpoint, tool *mcp.Tool, eff effect, policy output.Policy, failures Failures,
	handle func(context.Context, *mcp.CallToolRequest, I) (O, error), pk *packaged) (*prepared, error) {
	if handle == nil {
		return nil, toolError(tool, errors.New("no handler"))
	}
	in, out, err := typedSchemas[I, O](ep, tool, pk)
	if err != nil {
		return nil, err
	}
	return ep.prepare(tool, eff, in, out, policy, failures, pk,
		func(ctx context.Context, req *mcp.CallToolRequest, raw json.RawMessage, _ any, invalid error, started *bool) (any, bool, error) {
			if invalid != nil {
				return nil, false, invalid
			}
			var in I
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, false, output.ErrInvalidArgument
			}
			*started = true
			out, err := handle(ctx, req, in)
			return out, false, err
		})
}

// ProjectedTool is a read-only tool whose input and payload are described by
// reviewed schemas rather than Go types: a projection of data the
// application fetched or holds.
type ProjectedTool struct {
	// Tool supplies the name, a non-blank title, the description, optional
	// annotations and InputSchema, a *jsonschema.Schema of type object. The
	// kit copies all of it and marks it read-only.
	Tool *mcp.Tool
	// DataSchema describes the payload below untrusted_data; the kit wraps a
	// copy in the envelope schema.
	DataSchema *jsonschema.Schema
	Output     output.Policy
	Failures   Failures
	// Handle runs for every call, also when the input failed validation:
	// invalid is then output.ErrInvalidArgument and args is nil, so the
	// application can decide what a refused call still records before it
	// answers. It returns the payload, whether that payload reports a tool
	// error, and an error that selects a Failures text.
	Handle func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any, invalid error) (data any, isError bool, err error)
}

// AddProjectedReadTool registers t on ep.
func AddProjectedReadTool(ep *Endpoint, t ProjectedTool) error {
	p, err := prepareProjected(ep, t, nil)
	if err != nil {
		return err
	}
	return ep.commit("", p.hook())
}

// prepareProjected prepares t for ep; pk is nil for a direct tool.
func prepareProjected(ep *Endpoint, t ProjectedTool, pk *packaged) (*prepared, error) {
	if t.Handle == nil || t.Tool == nil || t.DataSchema == nil {
		return nil, toolError(t.Tool, errors.New("needs a tool, a payload schema and a handler"))
	}
	in, ok := t.Tool.InputSchema.(*jsonschema.Schema)
	if !ok || in == nil {
		return nil, toolError(t.Tool, errors.New("InputSchema must be a *jsonschema.Schema"))
	}
	in, err := snapshot(in)
	if err != nil {
		return nil, toolError(t.Tool, err)
	}
	var out *jsonschema.Schema
	if ep.profile != ProfileM365 || pk != nil {
		data, err := snapshot(t.DataSchema)
		if err == nil && pk != nil {
			err = payloadEventID(data)
		}
		if err == nil && ep.profile != ProfileM365 {
			out, err = output.SchemaForData(data, ep.schemaText)
		}
		if err != nil {
			return nil, toolError(t.Tool, fmt.Errorf("output schema: %w", err))
		}
	}
	return ep.prepare(t.Tool, effect{}, in, out, t.Output, t.Failures, pk,
		func(ctx context.Context, req *mcp.CallToolRequest, _ json.RawMessage, args any, invalid error, started *bool) (any, bool, error) {
			m, _ := args.(map[string]any)
			*started = true
			return t.Handle(ctx, req, m, invalid)
		})
}

// payloadEventID refuses a payload schema with a top-level event_id
// property: in a package, the envelope's event_id is the host's alone.
func payloadEventID(s *jsonschema.Schema) error {
	if _, ok := s.Properties["event_id"]; ok {
		return errors.New("a packaged payload must not declare a top-level event_id")
	}
	return nil
}

// invoker is a front end's part of a call: args is the validated instance
// (nil when invalid is set). It sets *started when it enters module code.
type invoker func(ctx context.Context, req *mcp.CallToolRequest, raw json.RawMessage, args any, invalid error, started *bool) (any, bool, error)

// prepared is a tool ready to commit: its frozen descriptor, declared
// effect, final handler and, for a packaged tool, its wording review.
type prepared struct {
	desc    *mcp.Tool
	effect  effect
	policy  output.Policy
	handler mcp.ToolHandler
	callee  *callee
	review  review
	task    *taskTool // a direct read with a task policy
}

// hook gives the tool the test hook's result check for its final
// descriptor, once nothing will change that descriptor, and returns p.
func (p *prepared) hook() *prepared {
	p.callee.check = kittest.For(p.desc)
	return p
}

// finish checks what a final descriptor must satisfy before commit: the
// title of an approval-required write is shown in every approval, so it must
// be one displayable line of at most 1 KiB. It is escaped once, here.
func (p *prepared) finish() error {
	if g := p.callee.gate; g != nil {
		if len(p.desc.Title) > maxApprovalTitle || !displayable(p.desc.Title, true) {
			return toolError(p.desc, errors.New("an approval-required write needs a title of one displayable line of at most 1 KiB"))
		}
		g.title = escapeTitle(p.desc.Title)
	}
	return nil
}

// callee is everything one tool's calls need, fixed at registration.
type callee struct {
	name     string
	schema   *jsonschema.Resolved
	policy   output.Policy
	failures Failures // its Fallback is the effective one
	invoke   invoker
	check    func([]byte) // the test hook's validator, set by hook; nil outside tests
	// Writes only: the endpoint's write authorizer, which runs for every
	// call before the package's Authorize, and the approval gate of a
	// Prepare write.
	write     bool
	writeAuth func(context.Context, string) error
	gate      *gate
	// Packaged tools only.
	info      PackageInfo
	authorize func(context.Context, string) error
	host      []Summary
}

// prepare is the one registration core's first half. It snapshots the
// descriptor, resolves the input schema, freezes the failure catalog and
// builds the final handler, without touching the endpoint. commit is the
// second half. A write is refused on an endpoint without a write policy, so
// no registration path serves one on a PublicReadOnly or LocalProcess
// endpoint.
func (ep *Endpoint) prepare(t *mcp.Tool, eff effect, in, out *jsonschema.Schema, policy output.Policy, failures Failures, pk *packaged, invoke invoker) (*prepared, error) {
	switch {
	case eff.write && ep.writes == nil:
		return nil, toolError(t, errors.New("a write needs an endpoint with a WritePolicy, which only a Protected endpoint accepts"))
	case eff.approval && ep.approval == nil:
		return nil, toolError(t, errors.New("a Prepare write needs an endpoint whose WritePolicy has Approval"))
	case eff.write && !eff.approval && ep.approval != nil:
		return nil, toolError(t, errors.New("an endpoint with Approval serves only Prepare writes"))
	}
	d, err := descriptor(t, eff)
	if err != nil {
		return nil, toolError(t, err)
	}
	if ep.changes[d.Name] != eff.change {
		return nil, toolError(d, errors.New("declared effect does not match WritePolicy.AllowedChanges"))
	}
	if in.Type != "object" {
		return nil, toolError(t, errors.New("input schema must be an object"))
	}
	if policy.MaxEnvelopeBytes <= 0 || policy.MaxStringBytes <= 0 {
		return nil, toolError(t, errors.New("output policy budgets must be positive"))
	}
	f, err := failures.frozen()
	if err != nil {
		return nil, toolError(t, err)
	}
	if ep.b.eventID != nil && f.marked() {
		return nil, toolError(t, errMarker)
	}
	if ep.profile == ProfileM365 {
		collapseNullableTypes(in)
	}
	resolved, err := in.Resolve(nil)
	if err != nil {
		return nil, toolError(t, fmt.Errorf("resolve input schema: %w", err))
	}
	d.InputSchema = in
	if out != nil {
		d.OutputSchema = out
	}
	c := &callee{name: d.Name, schema: resolved, policy: policy, failures: f, invoke: invoke}
	if eff.write {
		c.write, c.writeAuth = true, ep.writes
	}
	if pk != nil {
		pk.apply(c)
	}
	if eff.approval {
		texts, err := approvalTexts(f, pk)
		if err != nil {
			return nil, toolError(t, err)
		}
		scope := "\x00direct"
		if pk != nil {
			scope = pk.info.Name
		}
		c.gate = &gate{policy: ep.approval, endpoint: ep.name, profile: ep.profile.name(), scope: scope, tool: d.Name, change: eff.change,
			implBytes: ep.implBytes, texts: texts}
	}
	return &prepared{desc: d, effect: eff, policy: policy, handler: ep.handler(c), callee: c}, nil
}

// commit registers prepared tools on ep, all or none: pkg names their
// package, or is empty for one direct tool. It is the only path that adds a
// tool to the SDK server or a record to the endpoint's catalog, which it
// publishes for the whole batch before any Registered observer runs.
func (ep *Endpoint) commit(pkg string, tools ...*prepared) error {
	b := ep.b
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.sealed:
		return errSealed
	case pkg != "" && slices.Contains(ep.packages, pkg):
		return fmt.Errorf("mcpkit: package %q: already registered on this endpoint", pkg)
	case pkg != "" && ep.filtered && len(ep.tools)+len(tools) >= mcp.DefaultPageSize:
		return fmt.Errorf("mcpkit: package %q: the filtered catalog would not fit one page", pkg)
	}
	for _, t := range tools {
		if slices.Contains(ep.tools, t.desc.Name) {
			return toolError(t.desc, errors.New("already registered on this endpoint"))
		}
	}
	if pkg != "" {
		ep.packages = append(ep.packages, pkg)
	}
	records := make([]*record, 0, len(tools))
	for _, t := range tools {
		ep.tools = append(ep.tools, t.desc.Name)
		// The raw API, never the SDK's typed mcp.AddTool: its validation errors
		// would reach the client as text outside the failure catalog.
		ep.server.AddTool(t.desc, t.handler)
		records = append(records, &record{desc: t.desc, review: t.review, effect: t.effect})
		if t.task != nil {
			ep.eligible[t.desc.Name] = t.task
		}
	}
	ep.publish(records)
	if b.observer.Registered != nil {
		for _, t := range tools {
			b.observer.Registered(t.desc.Name)
		}
	}
	return nil
}

// handler builds a tool's ordinary call path: the SDK's adapter to run.
func (ep *Endpoint) handler(c *callee) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		raw := json.RawMessage("{}")
		if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
			raw = req.Params.Arguments
		}
		return ep.run(ctx, c, req, raw, ep.begin(c, req), nil), nil
	}
}

// begin describes req as it reaches the boundary.
func (ep *Endpoint) begin(c *callee, req *mcp.CallToolRequest) Start {
	begin := Start{Tool: c.name, Endpoint: ep.name, Package: c.info, ReadOnly: !c.write, HasInput: req != nil && req.Params != nil}
	if begin.HasInput {
		begin.InputBytes = len(req.Params.Arguments)
		begin.Continuation = req.Params.RequestState != "" || req.Params.InputResponses != nil
	}
	return begin
}

// run is the one call boundary, for an ordinary call and a task run alike:
// Started, the recovered respond, PackFailed, Recovered, the test hook and,
// once the answer is chosen, Completed. tr is nil on the ordinary path;
// otherwise respond decides the task policy before packing and tr.answer
// chooses the wire answer, which it keeps. run returns the run's own result.
func (ep *Endpoint) run(ctx context.Context, c *callee, req *mcp.CallToolRequest, raw json.RawMessage, begin Start, tr *taskRun) (result *mcp.CallToolResult) {
	obs, issue := ep.b.observer, ep.b.eventID
	start := time.Now()
	if obs.Started != nil {
		obs.Started(ctx, begin)
	}
	var o outcome
	var step TaskStep
	if obs.Completed != nil {
		defer func() {
			done := Completion{Tool: c.name, Endpoint: ep.name, Package: c.info, ReadOnly: !c.write, EventID: o.token,
				Duration: time.Since(start), HasOutput: result != nil, Approval: o.step, HandlerStarted: o.started,
				ApprovalOf: o.approvalOf, Task: step}
			if result != nil {
				done.IsError = result.IsError
				// A challenge has no content: it is a control result.
				if len(result.Content) > 0 {
					if text, ok := result.Content[0].(*mcp.TextContent); ok {
						done.OutputBytes = len(text.Text)
					}
				}
			}
			obs.Completed(ctx, done)
		}()
	}
	o = c.respond(ctx, req, raw, begin, issue, tr)
	result = o.res
	if o.pack != nil && obs.PackFailed != nil {
		obs.PackFailed(ctx, *o.pack)
	}
	if o.rec != nil && obs.Recovered != nil {
		obs.Recovered(ctx, *o.rec)
	}
	if c.check != nil && result.StructuredContent != nil {
		c.check(result.StructuredContent.(json.RawMessage))
	}
	if tr != nil {
		step = tr.answer(ctx, ep, o)
	}
	return result
}

// outcome is one call's result, its accepted token, what the observers
// hear of it and how far it got through approval.
type outcome struct {
	res        *mcp.CallToolResult
	token      string
	pack       *PackFailure
	rec        *Recovery
	step       ApprovalStep
	started    bool   // module code that may have effects was entered
	approvalOf string // the redeemed challenge's token, once authenticated
	err        error  // the handler's error, once it returned one
}

// respond issues the call's token, authorizes, validates, invokes and packs
// one call. A write is authorized twice, by the endpoint's write policy and
// then by the package's Authorize when set, before its input is validated;
// an approval-required write then passes the approval gate. A panic in any
// of those becomes the effective fallback failure: the SDK runs tool
// handlers on its own goroutine, where no HTTP recovery reaches, so an
// unrecovered panic would end the process. The recovery keeps the approval
// step and whether module code was entered. Observers and the test hook run
// outside, in run, so their panics are not recovered. An accepted
// token is returned and suffixed to every literal failure after it, a
// recovered panic included. With tr, a successful handler's output is passed
// to the task policy before it is packed.
func (c *callee) respond(ctx context.Context, req *mcp.CallToolRequest, raw json.RawMessage, begin Start, issue func(context.Context, Start) (string, error), tr *taskRun) (o outcome) {
	defer func() {
		if v := recover(); v != nil {
			o.res, o.pack = failure(c.failures.Fallback, o.token), nil
			o.rec = &Recovery{Tool: c.name, Value: v, Stack: debug.Stack()}
		}
	}()
	if issue != nil {
		id, err := issue(ctx, begin)
		switch {
		case err != nil:
			return outcome{res: failure(c.failures.Fallback, "")}
		case id != "" && !validToken(id):
			return outcome{res: failure(c.failures.Fallback, ""), pack: &PackFailure{Tool: c.name, Err: errToken}}
		}
		o.token = id
	}
	token := o.token
	if c.writeAuth != nil {
		if err := c.writeAuth(ctx, c.name); err != nil {
			text := c.refusal(err)
			if c.info.Name == "" {
				text = c.text(err) // a direct write is the host's own tool
			}
			return outcome{res: failure(text, token), token: token}
		}
	}
	if c.authorize != nil {
		if err := c.authorize(ctx, c.name); err != nil {
			return outcome{res: failure(c.refusal(err), token), token: token}
		}
	}
	if c.gate != nil {
		c.gate.run(ctx, c, req, raw, &o)
		return o
	}
	var args any
	var invalid error
	if json.Unmarshal(raw, &args) != nil || c.schema.Validate(args) != nil {
		args, invalid = nil, output.ErrInvalidArgument
	}
	data, isError, err := c.invoke(ctx, req, raw, args, invalid, &o.started)
	if err != nil {
		o.res, o.err = failure(c.effectText(err), token), err
		return o
	}
	if tr != nil {
		tr.decide(data)
	}
	o.res, o.pack = c.packed(data, isError, token)
	return o
}

// packed packs a payload into the call's result. A failure answers the
// fallback, or the catalog's "too large" text, and is reported. Packing runs
// after the handler or commit, so a write's packing error that also matches
// an approval class answers the fallback, never a pre-effect literal.
func (c *callee) packed(data any, isError bool, token string) (*mcp.CallToolResult, *PackFailure) {
	mode := pack.Promote
	switch {
	case c.info.Name != "":
		mode = pack.Reject
	case token != "":
		mode = pack.Replace
	}
	_, wire, err := pack.Pack(data, c.policy.MaxEnvelopeBytes, c.policy.MaxStringBytes, mode, token)
	if err != nil {
		text := c.failures.Fallback
		if errors.Is(err, output.ErrResultTooLarge) {
			text = c.effectText(err)
		}
		return failure(text, token), &PackFailure{Tool: c.name, Err: err}
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(wire)}},
		StructuredContent: json.RawMessage(wire),
		IsError:           isError,
	}, nil
}

// effectText selects the literal for an error of module code. For a write,
// the approval classes are reserved to the approval gate, whose literals say
// that this attempt submitted nothing: module code that returns one answers
// the fallback, which holds for an unknown outcome.
func (c *callee) effectText(err error) string {
	classes := approvalClasses()
	if c.write && slices.ContainsFunc(classes[:], func(class error) bool { return errors.Is(err, class) }) {
		return c.failures.Fallback
	}
	return c.text(err)
}

// text selects the literal for err: a packaged tool's host summaries first,
// then the tool's own catalog.
func (c *callee) text(err error) string {
	if text, ok := lookup(c.host, err); ok {
		return text
	}
	return c.failures.Text(err)
}

// refusal selects the literal for an Authorize error: host summaries only,
// then the effective fallback.
func (c *callee) refusal(err error) string {
	if text, ok := lookup(c.host, err); ok {
		return text
	}
	return c.failures.Fallback
}

var errToken = errors.New("the issued event_id is not 1 to 128 of [A-Za-z0-9._~-]")

// validToken reports whether id matches [A-Za-z0-9._~-]{1,128}.
func validToken(id string) bool {
	if len(id) == 0 || len(id) > pack.MaxEventID {
		return false
	}
	for _, r := range []byte(id) {
		if !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.IndexByte("._~-", r) >= 0) {
			return false
		}
	}
	return true
}

// failure is a literal failure, with the accepted token's suffix.
func failure(text, token string) *mcp.CallToolResult {
	if token != "" {
		text += "\n[event_id: " + token + "]"
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// descriptor snapshots t without its schemas, so later changes to t cannot
// reach the published descriptor, and sets the effect hints its declaration
// implies. A descriptor that contradicts the declaration is refused.
func descriptor(t *mcp.Tool, eff effect) (*mcp.Tool, error) {
	switch {
	case t == nil || t.Name == "":
		return nil, errors.New("no tool name")
	case strings.TrimSpace(t.Title) == "":
		return nil, errors.New("no title")
	case t.OutputSchema != nil:
		return nil, errors.New("the output schema is the kit's; leave OutputSchema nil")
	case t.Meta != nil:
		return nil, errors.New("_meta is not supported")
	}
	destructive := eff.change != Additive
	if a := t.Annotations; a != nil {
		switch {
		case !eff.write && a.DestructiveHint != nil && *a.DestructiveHint:
			return nil, errors.New("a read-only tool cannot be destructive")
		case eff.write && a.ReadOnlyHint:
			return nil, errors.New("a write cannot claim readOnlyHint")
		case eff.write && a.DestructiveHint != nil && *a.DestructiveHint != destructive:
			return nil, errors.New("destructiveHint contradicts the declared write effect")
		case eff.write && a.IdempotentHint && !eff.idempotent:
			return nil, errors.New("idempotentHint is set but Idempotent is false")
		}
	}
	c := *t
	c.InputSchema = nil
	d, err := snapshot(&c)
	if err != nil {
		return nil, err
	}
	if d.Annotations == nil {
		d.Annotations = &mcp.ToolAnnotations{}
	}
	if eff.write {
		d.Annotations.ReadOnlyHint = false
		d.Annotations.DestructiveHint = new(destructive)
		d.Annotations.IdempotentHint = eff.idempotent
	} else {
		d.Annotations.ReadOnlyHint = true
	}
	return d, nil
}

// collapseNullableTypes rewrites every {"type": ["null", X]} that inference
// produces for pointers and slices into {"type": X}. Omitting a key already
// expresses absence, and Microsoft 365 Copilot truncates a tool definition
// whose schema uses an array of types.
func collapseNullableTypes(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if len(s.Types) > 0 {
		kept := make([]string, 0, len(s.Types))
		for _, typ := range s.Types {
			if typ != "null" {
				kept = append(kept, typ)
			}
		}
		switch {
		case len(kept) == 1:
			s.Type, s.Types = kept[0], nil
		case len(kept) > 1:
			s.Types = kept
		}
	}
	for _, sub := range s.Properties {
		collapseNullableTypes(sub)
	}
	for _, sub := range s.PatternProperties {
		collapseNullableTypes(sub)
	}
	for _, sub := range s.PrefixItems {
		collapseNullableTypes(sub)
	}
	for _, sub := range s.Defs {
		collapseNullableTypes(sub)
	}
	collapseNullableTypes(s.Items)
	collapseNullableTypes(s.AdditionalProperties)
}

func toolError(t *mcp.Tool, err error) error {
	name := ""
	if t != nil {
		name = t.Name
	}
	return fmt.Errorf("mcpkit: tool %q: %w", name, err)
}
