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
// its output schema from O; Tool carries neither.
type ReadTool[I, O any] struct {
	// Tool supplies the name, a non-blank title, the description and
	// optional annotations. The kit copies it and marks it read-only.
	Tool     *mcp.Tool
	Output   output.Policy
	Failures Failures
	// Handle runs only for input that validated and decoded into I. Its
	// error selects a Failures text and is never rendered.
	Handle func(context.Context, *mcp.CallToolRequest, I) (O, error)
}

// AddReadTool registers t on ep.
func AddReadTool[I, O any](ep *Endpoint, t ReadTool[I, O]) error {
	p, err := prepareRead(ep, t, nil)
	if err != nil {
		return err
	}
	return ep.commit("", p)
}

// prepareRead prepares t for ep; pk is nil for a direct tool.
func prepareRead[I, O any](ep *Endpoint, t ReadTool[I, O], pk *packaged) (*prepared, error) {
	if t.Handle == nil {
		return nil, toolError(t.Tool, errors.New("no handler"))
	}
	if t.Tool != nil && t.Tool.InputSchema != nil {
		return nil, toolError(t.Tool, errors.New("the input schema is inferred; leave InputSchema nil"))
	}
	in, err := jsonschema.For[I](nil)
	if err != nil {
		return nil, toolError(t.Tool, fmt.Errorf("input schema: %w", err))
	}
	var out *jsonschema.Schema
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
		return nil, toolError(t.Tool, fmt.Errorf("output schema: %w", err))
	}
	return ep.prepare(t.Tool, in, out, t.Output, t.Failures, pk,
		func(ctx context.Context, req *mcp.CallToolRequest, raw json.RawMessage, _ any, invalid error) (any, bool, error) {
			if invalid != nil {
				return nil, false, invalid
			}
			var in I
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, false, output.ErrInvalidArgument
			}
			out, err := t.Handle(ctx, req, in)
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
	return ep.commit("", p)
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
	return ep.prepare(t.Tool, in, out, t.Output, t.Failures, pk,
		func(ctx context.Context, req *mcp.CallToolRequest, _ json.RawMessage, args any, invalid error) (any, bool, error) {
			m, _ := args.(map[string]any)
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
// (nil when invalid is set).
type invoker func(ctx context.Context, req *mcp.CallToolRequest, raw json.RawMessage, args any, invalid error) (any, bool, error)

// prepared is a tool ready to commit: its frozen descriptor and final
// handler.
type prepared struct {
	desc    *mcp.Tool
	policy  output.Policy
	handler mcp.ToolHandler
}

// callee is everything one tool's calls need, fixed at registration.
type callee struct {
	name     string
	schema   *jsonschema.Resolved
	policy   output.Policy
	failures Failures // its Fallback is the effective one
	invoke   invoker
	check    func([]byte) // the test hook's validator; nil outside tests
	// Packaged tools only.
	info      PackageInfo
	authorize func(context.Context, string) error
	host      []Summary
}

// prepare is the one registration core's first half. It snapshots the
// descriptor, resolves the input schema, freezes the failure catalog and
// builds the final handler, without touching the endpoint. commit is the
// second half.
func (ep *Endpoint) prepare(t *mcp.Tool, in, out *jsonschema.Schema, policy output.Policy, failures Failures, pk *packaged, invoke invoker) (*prepared, error) {
	d, err := readOnlyDescriptor(t)
	if err != nil {
		return nil, toolError(t, err)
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
	c := &callee{name: d.Name, schema: resolved, policy: policy, failures: f, invoke: invoke, check: kittest.For(d)}
	if pk != nil {
		pk.apply(c)
	}
	return &prepared{desc: d, policy: policy, handler: ep.handler(c)}, nil
}

// commit registers prepared tools on ep, all or none: pkg names their
// package, or is empty for one direct tool.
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
	for _, t := range tools {
		ep.tools = append(ep.tools, t.desc.Name)
		// The raw API, never the SDK's typed mcp.AddTool: its validation errors
		// would reach the client as text outside the failure catalog.
		ep.server.AddTool(t.desc, t.handler)
	}
	if b.observer.Registered != nil {
		for _, t := range tools {
			b.observer.Registered(t.desc.Name)
		}
	}
	return nil
}

// handler builds a tool's call path.
func (ep *Endpoint) handler(c *callee) mcp.ToolHandler {
	obs, issue := ep.b.observer, ep.b.eventID
	return func(ctx context.Context, req *mcp.CallToolRequest) (result *mcp.CallToolResult, _ error) {
		start := time.Now()
		raw := json.RawMessage("{}")
		begin := Start{Tool: c.name, Endpoint: ep.name, Package: c.info, HasInput: req != nil && req.Params != nil}
		if begin.HasInput {
			begin.InputBytes = len(req.Params.Arguments)
			if len(req.Params.Arguments) > 0 {
				raw = req.Params.Arguments
			}
		}
		if obs.Started != nil {
			obs.Started(ctx, begin)
		}
		var token string
		if obs.Completed != nil {
			defer func() {
				done := Completion{Tool: c.name, Endpoint: ep.name, Package: c.info, EventID: token, Duration: time.Since(start), HasOutput: result != nil}
				if result != nil {
					done.IsError = result.IsError
					done.OutputBytes = len(result.Content[0].(*mcp.TextContent).Text)
				}
				obs.Completed(ctx, done)
			}()
		}
		o := c.respond(ctx, req, raw, begin, issue)
		result, token = o.res, o.token
		if o.pack != nil && obs.PackFailed != nil {
			obs.PackFailed(ctx, *o.pack)
		}
		if o.rec != nil && obs.Recovered != nil {
			obs.Recovered(ctx, *o.rec)
		}
		if c.check != nil && result.StructuredContent != nil {
			c.check(result.StructuredContent.(json.RawMessage))
		}
		return result, nil
	}
}

// outcome is one call's result, its accepted token and what the observers
// hear of it.
type outcome struct {
	res   *mcp.CallToolResult
	token string
	pack  *PackFailure
	rec   *Recovery
}

// respond issues the call's token, authorizes, validates, invokes and packs
// one call. A panic in any of those becomes the effective fallback failure:
// the SDK runs tool handlers on its own goroutine, where no HTTP recovery
// reaches, so an unrecovered panic would end the process. Observers and the
// test hook run outside, in the handler, so their panics are not recovered.
// An accepted token is returned and suffixed to every literal failure after
// it, a recovered panic included.
func (c *callee) respond(ctx context.Context, req *mcp.CallToolRequest, raw json.RawMessage, begin Start, issue func(context.Context, Start) (string, error)) (o outcome) {
	defer func() {
		if v := recover(); v != nil {
			o = outcome{res: failure(c.failures.Fallback, o.token), token: o.token, rec: &Recovery{Tool: c.name, Value: v, Stack: debug.Stack()}}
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
	if c.authorize != nil {
		if err := c.authorize(ctx, c.name); err != nil {
			return outcome{res: failure(c.refusal(err), token), token: token}
		}
	}
	var args any
	var invalid error
	if json.Unmarshal(raw, &args) != nil || c.schema.Validate(args) != nil {
		args, invalid = nil, output.ErrInvalidArgument
	}
	data, isError, err := c.invoke(ctx, req, raw, args, invalid)
	if err != nil {
		return outcome{res: failure(c.text(err), token), token: token}
	}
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
			text = c.text(err)
		}
		return outcome{res: failure(text, token), token: token, pack: &PackFailure{Tool: c.name, Err: err}}
	}
	return outcome{res: &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(wire)}},
		StructuredContent: json.RawMessage(wire),
		IsError:           isError,
	}, token: token}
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

// readOnlyDescriptor snapshots t without its schemas, so later changes to t
// cannot reach the published descriptor, and marks it read-only.
func readOnlyDescriptor(t *mcp.Tool) (*mcp.Tool, error) {
	switch {
	case t == nil || t.Name == "":
		return nil, errors.New("no tool name")
	case strings.TrimSpace(t.Title) == "":
		return nil, errors.New("no title")
	case t.OutputSchema != nil:
		return nil, errors.New("the output schema is the kit's; leave OutputSchema nil")
	case t.Meta != nil:
		return nil, errors.New("_meta is not supported")
	case t.Annotations != nil && t.Annotations.DestructiveHint != nil && *t.Annotations.DestructiveHint:
		return nil, errors.New("a read-only tool cannot be destructive")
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
	d.Annotations.ReadOnlyHint = true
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
