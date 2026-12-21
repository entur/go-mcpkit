// Package mcpkit assembles MCP servers whose tool results all cross one
// trust boundary. Every tool is registered through a single core that
// validates its input, renders only failure text frozen at registration and
// wraps results in the schema-v2 envelope of package output.
//
// Tools are read-only by default. A WriteTool requires a Protected endpoint
// with a WritePolicy and, for a package, HostPolicy.AllowWrites. Updates and
// recoverable deletions also require explicit permission by name and effect
// and a Prepare write (ADR 0008). Prepare requires the client to confirm
// the exact change (ADR 0005). A client can confirm without a person.
//
// A module ships a Package and suggests its tools' wording; the host admits
// it with AddPackage and owns the wording it publishes, through
// HostPolicy.Wording entries pinned to the suggestion it reviewed.
// Endpoint.Catalog returns every committed tool of an endpoint for review;
// package mcpkittest/catalogtest renders it as a golden file. The
// skills/add-mcp-package/SKILL.md file of this module tells an agent how to
// add a package to a host (ADR 0004).
//
// A Builder holds endpoints. Each endpoint has an access posture, its own
// implementation metadata and instructions, and a locked SDK configuration:
// tools only, with listChanged false; no logging capability; private cache
// scope on every cacheable result; a stateless JSON transport. Handler serves
// endpoints over HTTP in a fixed guard chain (package httpguard), RunStdio
// over standard I/O. The first of them seals the builder: content is
// installed once, against the tools actually registered, and later
// registrations fail.
package mcpkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit/output"
)

var errSealed = errors.New("mcpkit: the builder is serving; registration is closed")

// Options configure a Builder.
type Options struct {
	// Observer receives tool and request events for every endpoint. Its
	// zero value observes nothing.
	Observer Observer
	// EventID, when set, issues each call's correlation token, for direct
	// and packaged tools alike. It runs inside the call's recovered boundary,
	// after Started and before authorization, input validation or module
	// code. ("", nil) issues no token for this call; a direct tool then packs
	// exactly as without an issuer. An error, a panic or a token outside
	// [A-Za-z0-9._~-]{1,128} fails the call with its fallback text. An
	// accepted token is the result envelope's event_id and ends every literal
	// failure of the call as "\n[event_id: TOKEN]". With an issuer, no
	// failure literal may contain "[event_id:".
	EventID func(context.Context, Start) (string, error)
}

// Builder holds the endpoints of one process.
type Builder struct {
	observer  Observer
	eventID   func(context.Context, Start) (string, error)
	once      sync.Once
	mu        sync.Mutex
	endpoints []*Endpoint
	sealed    bool
	sealErr   error
}

// New returns an empty Builder.
func New(opts Options) *Builder { return &Builder{observer: opts.Observer, eventID: opts.EventID} }

// Profile is a descriptor compatibility profile. It changes how tool
// descriptors are published, never results, authorization or content.
type Profile uint8

const (
	// ProfileDefault publishes inferred schemas unchanged, with an output
	// schema.
	ProfileDefault Profile = iota
	// ProfileM365 collapses every nullable type array of an input schema to
	// its single non-null type and publishes no output schema, because
	// Microsoft 365 Copilot truncates or drops tool definitions with either.
	ProfileM365
)

// EndpointOptions describe one endpoint.
type EndpointOptions struct {
	Implementation mcp.Implementation
	Access         Access
	Instructions   Instructions
	Profile        Profile
	// SchemaText words the envelope's root property descriptions.
	SchemaText output.SchemaText
	// Content adds prompts, resources and completions; nil serves tools
	// only. Not supported with ProfileM365.
	Content Content
	// Writes, when set, lets write tools register on the endpoint. It is
	// accepted only on a Protected endpoint and needs Authorize. Nil, the
	// default, refuses every write, direct or packaged.
	Writes *WritePolicy
	// Tasks, when set, lets direct read tools with a task policy answer
	// calls with tasks on the endpoint's HTTP routes (ADR 0007). It is
	// accepted only on a Protected or PublicReadOnly endpoint.
	Tasks *Tasks
}

// name is the profile's name in approval bindings and catalog renderings.
func (p Profile) name() string {
	if p == ProfileM365 {
		return "m365"
	}
	return "default"
}

// WritePolicy is an endpoint's consent to serve write tools. The endpoint
// keeps a copy.
type WritePolicy struct {
	// Authorize runs for every write call on the endpoint, after event
	// issuance and before a package's Authorize, input validation or module
	// code. It is required. An error refuses the call: a packaged write
	// answers with the first host summary it matches, or the effective
	// fallback, never module text; a direct write with its own catalog.
	// Authentication says who calls; Authorize decides whether that caller
	// may write. Model arguments and descriptor hints are never approval.
	// With Approval it runs in every round of a call.
	Authorize func(ctx context.Context, tool string) error
	// Approval, when set, requires every write on the endpoint to declare
	// WriteTool.Prepare, and has the client confirm each call's exact
	// content before its effect (ADR 0005). Nil keeps ADR 0003's
	// host-managed mode, where a Prepare write is refused.
	Approval *Approval
	// AllowedChanges pins each permitted Update or SoftDelete to its exact
	// tool name. Omit reads and additive writes. Nil permits neither change.
	AllowedChanges map[string]WriteEffect
}

func freezeChanges(changes map[string]WriteEffect) (map[string]WriteEffect, error) {
	for name, effect := range changes {
		if name == "" || (effect != Update && effect != SoftDelete) {
			return nil, fmt.Errorf("AllowedChanges needs a tool name and Update or SoftDelete, got %q: %q", name, effect)
		}
	}
	return maps.Clone(changes), nil
}

// Endpoint is one MCP server: an SDK server the kit constructs and never
// exposes, the names of the tools and packages registered on it, and their
// committed catalog.
type Endpoint struct {
	b          *Builder
	name       string
	access     Access
	profile    Profile
	schemaText output.SchemaText
	content    Content
	contentOpt ContentOptions
	server     *mcp.Server
	tools      []string
	packages   []string
	filtered   bool
	writes     func(context.Context, string) error // nil forbids writes
	changes    map[string]WriteEffect
	approval   *approvalPolicy // nil: no Prepare write
	tasks      *taskPolicy     // nil: no task tool
	// eligible holds the committed task tools by name. It changes only
	// under the builder's lock before sealing, and is read without it after.
	eligible  map[string]*taskTool
	implBytes int // the encoded implementation
	// catalog guards records, the committed tools in registration order. It
	// is not the builder's lock, so Catalog can run inside Admit and
	// Registered.
	catalog sync.Mutex
	records []*record
}

// Endpoint adds an endpoint. name identifies it in Posture.
func (b *Builder) Endpoint(name string, opts EndpointOptions) (*Endpoint, error) {
	fail := func(why string) (*Endpoint, error) { return nil, fmt.Errorf("mcpkit: endpoint %q: %s", name, why) }
	if err := opts.Access.validate(); err != nil {
		return fail(err.Error())
	}
	switch {
	case strings.TrimSpace(name) == "":
		return fail("no name")
	case opts.Implementation.Name == "":
		return fail("no implementation name")
	case opts.Instructions.text == "":
		return fail("no instructions; use UntrustedDataRule")
	case opts.Profile > ProfileM365:
		return fail("unknown profile")
	case opts.Content != nil && opts.Profile == ProfileM365:
		return fail("content is not supported with ProfileM365")
	case opts.Writes != nil && opts.Writes.Authorize == nil:
		return fail("a write policy needs Authorize")
	case opts.Writes != nil && opts.Access.kind != accessProtected:
		return fail("writes are served only on a Protected endpoint")
	}
	tasks, err := freezeTasks(opts.Tasks, opts.Access.kind)
	if err != nil {
		return fail(err.Error())
	}
	var writes func(context.Context, string) error
	var changes map[string]WriteEffect
	var approval *approvalPolicy
	if opts.Writes != nil {
		writes = opts.Writes.Authorize
		if changes, err = freezeChanges(opts.Writes.AllowedChanges); err != nil {
			return fail(err.Error())
		}
		if a := opts.Writes.Approval; a != nil {
			if approval, err = freezeApproval(a); err != nil {
				return fail(err.Error())
			}
		}
	}
	so := &mcp.ServerOptions{
		Instructions: opts.Instructions.text,
		// Explicit and non-nil: a nil Tools makes the SDK advertise
		// listChanged as soon as a tool is registered, and nil Capabilities
		// brings logging back.
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: false}},
		SetCacheable: privateCacheScope,
	}
	var co ContentOptions
	if opts.Content != nil {
		if co, err = contentOptions(opts.Content.ServerOptions(privateCacheScope)); err != nil {
			return fail(err.Error())
		}
		so.Capabilities.Prompts, so.Capabilities.Resources, so.Capabilities.Completions = co.Prompts, co.Resources, co.Completions
		so.CompletionHandler = co.Complete
	}
	impl, err := snapshot(opts.Implementation)
	if err != nil {
		return fail(err.Error())
	}
	implJSON, err := json.Marshal(&impl)
	if err != nil {
		return fail(err.Error())
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.sealed:
		return nil, errSealed
	case slices.ContainsFunc(b.endpoints, func(e *Endpoint) bool { return e.name == name }):
		return fail("duplicate name")
	}
	ep := &Endpoint{b: b, name: name, access: opts.Access, profile: opts.Profile, schemaText: opts.SchemaText,
		content: opts.Content, contentOpt: co, server: mcp.NewServer(&impl, so), writes: writes, approval: approval,
		changes: changes, tasks: tasks, eligible: map[string]*taskTool{}, implBytes: len(implJSON)}
	b.endpoints = append(b.endpoints, ep)
	return ep, nil
}

// privateCacheScope marks every cacheable result private: a catalog may vary
// by principal, and nothing gives an intermediary or another user's client a
// reason to reuse it. The SDK calls it with its server lock held.
func privateCacheScope(_ context.Context, _ mcp.Request, c *mcp.Cacheable) { c.CacheScope = "private" }

// EndpointPosture is one endpoint's access posture, for startup logging.
type EndpointPosture struct{ Name, Kind, Reason string }

// Posture returns a copy of every endpoint's access posture, in creation
// order.
func (b *Builder) Posture() []EndpointPosture {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]EndpointPosture, 0, len(b.endpoints))
	for _, ep := range b.endpoints {
		out = append(out, EndpointPosture{Name: ep.name, Kind: ep.access.kind.String(), Reason: ep.access.reason})
	}
	return out
}

// seal closes registration once and installs every endpoint's content and,
// where a task tool committed, the task methods and middleware.
func (b *Builder) seal() error {
	b.once.Do(func() {
		b.mu.Lock()
		b.sealed = true
		endpoints := slices.Clone(b.endpoints)
		b.mu.Unlock()
		for _, ep := range endpoints {
			if err := ep.install(); err != nil {
				b.sealErr = fmt.Errorf("mcpkit: endpoint %q: %w", ep.name, err)
				return
			}
			// After content, before request observation (ADR 0007).
			if err := ep.installTasks(); err != nil {
				b.sealErr = fmt.Errorf("mcpkit: endpoint %q: %w", ep.name, err)
				return
			}
			// Added last, so outermost (ADR 0009).
			if b.observer.Request != nil {
				ep.server.AddReceivingMiddleware(ep.observeRequests)
			}
		}
	})
	return b.sealErr
}

// RunStdio seals the builder and serves the endpoint on standard input and
// output until ctx ends or the client disconnects. A Protected endpoint is
// refused: stdio has no HTTP authentication to apply.
func (ep *Endpoint) RunStdio(ctx context.Context) error {
	if ep.access.kind == accessProtected {
		return fmt.Errorf("mcpkit: endpoint %q is Protected and cannot be served over stdio", ep.name)
	}
	if err := ep.b.seal(); err != nil {
		return err
	}
	return ep.server.Run(ctx, &mcp.StdioTransport{})
}
