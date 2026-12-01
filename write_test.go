package mcpkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/entur/go-mcpkit/httpguard"
)

func passThrough(next http.Handler) http.Handler { return next }

func allowWrites(context.Context, string) error { return nil }

// writeEndpoint is a Protected endpoint whose write policy calls authorize.
func writeEndpoint(t testing.TB, b *Builder, profile Profile, authorize func(context.Context, string) error) *Endpoint {
	t.Helper()
	ep, err := b.Endpoint(fmt.Sprint(t.Name(), len(b.endpoints)), EndpointOptions{Implementation: mcp.Implementation{Name: "test", Version: "1"},
		Access: Protected(passThrough, "test"), Instructions: instructions(t), Profile: profile, Writes: &WritePolicy{Authorize: authorize}})
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

// submit is a typed write that adds text to *sink, unless the text asks it
// to fail after adding: "fail" returns an error, "panic" panics and "large"
// returns a result over its budget.
func submit(name string, sink *[]string) WriteTool[in, out] {
	return WriteTool[in, out]{
		Tool: &mcp.Tool{Name: name, Title: "Submit", Description: "adds a proposal"}, Output: policy,
		Failures: Failures{Fallback: failures.Fallback, Ordered: slices.Clone(failures.Ordered), Key: failures.Key},
		Handle: func(_ context.Context, _ *mcp.CallToolRequest, i in) (out, error) {
			*sink = append(*sink, i.Text)
			switch i.Text {
			case "fail":
				return out{}, keyed{"a", errGone}
			case "panic":
				panic("after the commit")
			case "large":
				return out{Many: slices.Repeat([]string{strings.Repeat("x", 60)}, 20)}, nil
			}
			return out{Echo: "accepted"}, nil
		},
	}
}

type pin struct {
	Text string `json:"text"`
}

// wout is a packaged write's payload: no event_id.
type wout struct {
	Echo string   `json:"echo"`
	Many []string `json:"many,omitempty"`
}

// psubmit is submit for a package: its payload has no event_id.
func psubmit(name string, sink *[]string) WriteTool[pin, wout] {
	return WriteTool[pin, wout]{
		Tool: &mcp.Tool{Name: name, Title: "Submit", Description: "adds a proposal"}, Output: policy,
		Failures: Failures{Fallback: failures.Fallback, Ordered: slices.Clone(failures.Ordered), Key: failures.Key},
		Handle: func(_ context.Context, _ *mcp.CallToolRequest, i pin) (wout, error) {
			*sink = append(*sink, i.Text)
			switch i.Text {
			case "fail":
				return wout{}, keyed{"a", errGone}
			case "panic":
				panic("after the commit")
			case "large":
				return wout{Many: slices.Repeat([]string{strings.Repeat("x", 60)}, 20)}, nil
			}
			return wout{Echo: "accepted"}, nil
		},
	}
}

// rawList returns every tool's annotations as the server wrote them, served
// over HTTP.
func rawList(t *testing.T, h http.Handler, path string) map[string]string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Annotations json.RawMessage `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
	}
	got := map[string]string{}
	for _, tool := range resp.Result.Tools {
		got[tool.Name] = string(tool.Annotations)
	}
	return got
}

// TestWriteDeclaration (K1): direct and packaged writes publish truthful,
// explicit effect hints on both profiles over protected HTTP, and reads keep
// theirs.
func TestWriteDeclaration(t *testing.T) {
	b := New(Options{})
	var sink []string
	var routes []Route
	for _, profile := range []Profile{ProfileDefault, ProfileM365} {
		ep := writeEndpoint(t, b, profile, allowWrites)
		direct := submit("submit", &sink)
		idem := submit("submit_once", &sink)
		idem.Idempotent, idem.Tool.Annotations = true, &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}
		packaged, closed := psubmit("p.submit", &sink), psubmit("p.submit_once", &sink)
		closed.Idempotent, closed.Tool.Annotations = true, &mcp.ToolAnnotations{OpenWorldHint: new(false)}
		read := echo(new(int))
		read.Tool.Annotations = &mcp.ToolAnnotations{IdempotentHint: true}
		err := errors.Join(AddWriteTool(ep, direct), AddWriteTool(ep, idem), AddReadTool(ep, read),
			ep.AddPackage(Package{Name: "p", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{Write(packaged), Write(closed)}}, HostPolicy{AllowWrites: true}))
		if err != nil {
			t.Fatal(err)
		}
		routes = append(routes, Route{Path: fmt.Sprint("/", profile), Endpoint: ep})
	}
	h, err := b.Handler(HTTPOptions{Routes: routes, Limiter: httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute),
		Subject: func(context.Context) (string, bool) { return "s", true }, BodyBytes: 1 << 16, WriteDeadline: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"submit":        `{"destructiveHint":false,"idempotentHint":false,"readOnlyHint":false}`,
		"submit_once":   `{"destructiveHint":false,"idempotentHint":true,"openWorldHint":false,"readOnlyHint":false}`,
		"p.submit":      `{"destructiveHint":false,"idempotentHint":false,"readOnlyHint":false}`,
		"p.submit_once": `{"destructiveHint":false,"idempotentHint":true,"openWorldHint":false,"readOnlyHint":false}`,
		"echo":          `{"idempotentHint":true,"readOnlyHint":true}`,
	}
	for _, r := range routes {
		if got := rawList(t, h, r.Path); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: %v\nwant %v", r.Path, got, want)
		}
	}
	if len(sink) != 0 {
		t.Errorf("listing ran a handler: %v", sink)
	}
}

// TestWriteRegistrationRefusals (K1): a write descriptor that claims another
// effect, or is otherwise incomplete, is refused, never corrected.
func TestWriteRegistrationRefusals(t *testing.T) {
	var sink []string
	for _, tc := range []struct {
		name string
		edit func(*WriteTool[in, out])
		want string
	}{
		{"read-only hint", func(w *WriteTool[in, out]) { w.Tool.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true} }, "readOnlyHint"},
		{"destructive hint", func(w *WriteTool[in, out]) { w.Tool.Annotations = &mcp.ToolAnnotations{DestructiveHint: new(true)} }, "destructive"},
		{"idempotent hint", func(w *WriteTool[in, out]) { w.Tool.Annotations = &mcp.ToolAnnotations{IdempotentHint: true} }, "idempotentHint"},
		{"no handler", func(w *WriteTool[in, out]) { w.Handle = nil }, "no handler"},
		{"no tool", func(w *WriteTool[in, out]) { w.Tool = nil }, "no tool name"},
		{"meta", func(w *WriteTool[in, out]) { w.Tool.Meta = mcp.Meta{"k": 1} }, "_meta"},
		{"own input schema", func(w *WriteTool[in, out]) { w.Tool.InputSchema = map[string]any{"type": "object"} }, "inferred"},
		{"own output schema", func(w *WriteTool[in, out]) { w.Tool.OutputSchema = map[string]any{} }, "OutputSchema"},
		{"policy", func(w *WriteTool[in, out]) { w.Output.MaxEnvelopeBytes = 0 }, "budgets"},
		{"no fallback", func(w *WriteTool[in, out]) { w.Failures.Fallback = "" }, "fallback"},
	} {
		w := submit("submit", &sink)
		tc.edit(&w)
		ep := writeEndpoint(t, New(Options{}), ProfileDefault, allowWrites)
		if err := AddWriteTool(ep, w); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
		if strings.HasSuffix(tc.name, " hint") {
			pw := psubmit("p.submit", new([]string))
			pw.Tool.Annotations = w.Tool.Annotations
			err := ep.AddPackage(Package{Name: "p", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{Write(pw)}}, HostPolicy{AllowWrites: true})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("packaged %s: err = %v, want %q", tc.name, err, tc.want)
			}
		}
		if len(ep.tools) != 0 {
			t.Errorf("%s: registered %v", tc.name, ep.tools)
		}
	}

	// Consistent hints are accepted, and a read's refusal stands.
	w := submit("submit", &sink)
	w.Idempotent, w.Tool.Annotations = true, &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(false)}
	ep := writeEndpoint(t, New(Options{}), ProfileDefault, allowWrites)
	if err := AddWriteTool(ep, w); err != nil {
		t.Errorf("consistent hints: %v", err)
	}
	r := echo(new(int))
	r.Tool.Annotations = &mcp.ToolAnnotations{DestructiveHint: new(true)}
	if err := AddReadTool(ep, r); err == nil || !strings.Contains(err.Error(), "read-only tool cannot be destructive") {
		t.Errorf("destructive read: %v", err)
	}
	if err := ep.AddPackage(Package{Name: "z", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{{}}}, HostPolicy{AllowWrites: true}); err == nil || !strings.Contains(err.Error(), "Write") {
		t.Errorf("zero tool: %v", err)
	}
}

// TestWriteGates (K2): a write policy only on a Protected endpoint and with
// Authorize; a write, direct or packaged, only on an endpoint with one.
func TestWriteGates(t *testing.T) {
	b := New(Options{})
	base := EndpointOptions{Implementation: mcp.Implementation{Name: "x", Version: "1"}, Instructions: instructions(t)}
	for _, tc := range []struct {
		name   string
		access Access
		writes *WritePolicy
		want   string
	}{
		{"public", PublicReadOnly("open data"), &WritePolicy{Authorize: allowWrites}, "only on a Protected endpoint"},
		{"local", LocalProcess("own client"), &WritePolicy{Authorize: allowWrites}, "only on a Protected endpoint"},
		{"no authorizer", Protected(passThrough, "staff"), &WritePolicy{}, "needs Authorize"},
	} {
		opts := base
		opts.Access, opts.Writes = tc.access, tc.writes
		if _, err := b.Endpoint(tc.name, opts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}

	var registered []string
	b = New(Options{Observer: Observer{Registered: func(name string) { registered = append(registered, name) }}})
	var sink []string
	for _, access := range []Access{PublicReadOnly("open data"), LocalProcess("own client"), Protected(passThrough, "staff")} {
		opts := base
		opts.Access = access
		ep, err := b.Endpoint(access.kind.String(), opts)
		if err != nil {
			t.Fatal(err)
		}
		pkg := Package{Name: "p", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{Read(newFixture(new([]string)).typed), Write(psubmit("p.submit", &sink))}}
		if err := AddWriteTool(ep, submit("submit", &sink)); err == nil || !strings.Contains(err.Error(), "WritePolicy") {
			t.Errorf("%s: direct write: %v", access.kind, err)
		}
		if err := ep.AddPackage(pkg, HostPolicy{AllowWrites: true}); err == nil || !strings.Contains(err.Error(), "WritePolicy") {
			t.Errorf("%s: packaged write: %v", access.kind, err)
		}
		if len(ep.tools)+len(ep.packages) != 0 {
			t.Errorf("%s: left %v %v", access.kind, ep.tools, ep.packages)
		}
	}
	if registered != nil {
		t.Errorf("Registered = %v", registered)
	}

	// Two endpoints of one builder keep independent policies, each frozen at
	// creation; a protected one is still never served over stdio.
	b = New(Options{})
	deny := &WritePolicy{Authorize: func(context.Context, string) error { return errDenied }}
	allow := &WritePolicy{Authorize: allowWrites}
	eps := map[string]*Endpoint{}
	for name, p := range map[string]*WritePolicy{"deny": deny, "allow": allow} {
		opts := base
		opts.Access, opts.Writes = Protected(passThrough, "staff"), p
		ep, err := b.Endpoint(name, opts)
		if err == nil {
			err = AddWriteTool(ep, submit("submit", &sink))
		}
		if err != nil {
			t.Fatal(err)
		}
		eps[name] = ep
	}
	deny.Authorize, allow.Authorize = allowWrites, func(context.Context, string) error { return errDenied }
	sink = nil
	for name, want := range map[string]string{"deny": "denied", "allow": `{"schema_version":2,"untrusted_data":{"echo":"accepted"}}`} {
		if got := text(call(t, connect(t, eps[name]), "submit", map[string]any{"text": name})); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if fmt.Sprint(sink) != "[allow]" {
		t.Errorf("sink = %v", sink)
	}
	if err := eps["allow"].RunStdio(context.Background()); err == nil || !strings.Contains(err.Error(), "stdio") {
		t.Errorf("protected stdio: %v", err)
	}
}

// TestWritePackageAdmission (K3): a package with a write needs AllowWrites
// and is refused whole without it; Admit sees the effect; nothing the module
// or host still holds changes what is served.
func TestWritePackageAdmission(t *testing.T) {
	var registered []string
	b := New(Options{Observer: Observer{Registered: func(name string) { registered = append(registered, name) }}})
	ep := writeEndpoint(t, b, ProfileDefault, allowWrites)
	var sink []string
	f := newFixture(new([]string))
	w := psubmit("p.submit", &sink)
	w.Idempotent, w.Tool.Annotations = true, &mcp.ToolAnnotations{OpenWorldHint: new(false)}
	build := func() Package {
		return Package{Name: "p", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{Read(f.typed), Write(w)}}
	}
	var admitted []ToolInfo
	admit := func(_ PackageInfo, infos []ToolInfo) error { admitted = slices.Clone(infos); return nil }
	if err := ep.AddPackage(build(), HostPolicy{Admit: admit}); err == nil || !strings.Contains(err.Error(), "AllowWrites") {
		t.Errorf("without AllowWrites: %v", err)
	}
	if admitted != nil || registered != nil || len(ep.tools)+len(ep.packages) != 0 {
		t.Errorf("refused package leaked: admitted %v registered %v tools %v packages %v", admitted, registered, ep.tools, ep.packages)
	}
	if err := ep.AddPackage(build(), HostPolicy{Admit: admit, AllowWrites: true}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(admitted); got != "[{p.echo Echo echoes {512 64} true false true} {p.submit Submit adds a proposal {512 64} false true false}]" {
		t.Errorf("admitted %s", got)
	}
	cs := connect(t, ep)
	w.Tool.Annotations.ReadOnlyHint, w.Tool.Annotations.OpenWorldHint, w.Tool.Name = true, nil, "changed"
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(list.Tools[1].Annotations)
	if list.Tools[1].Name != "p.submit" || string(a) != `{"destructiveHint":false,"idempotentHint":true,"openWorldHint":false,"readOnlyHint":false}` || fmt.Sprint(registered) != "[p.echo p.submit]" {
		t.Errorf("served %s %s, registered %v", list.Tools[1].Name, a, registered)
	}
}

// TestWriteCallOrder (K4): issuance, the endpoint's write policy, the
// package's Authorize, validation, the handler; every refusal, error or
// panic before the handler runs none of it, and a packaged refusal is never
// answered with module text.
func TestWriteCallOrder(t *testing.T) {
	var trace []string
	var issueErr, writeDeny, pkgDeny error
	var writePanic, pkgPanic bool
	b := New(Options{
		Observer: Observer{
			Started:   func(_ context.Context, s Start) { trace = append(trace, fmt.Sprint("started ", s.ReadOnly)) },
			Recovered: func(context.Context, Recovery) { trace = append(trace, "recovered") },
			Completed: func(_ context.Context, c Completion) { trace = append(trace, fmt.Sprint("completed ", c.ReadOnly)) },
		},
		EventID: func(context.Context, Start) (string, error) {
			trace = append(trace, "issue")
			return "t1", issueErr
		},
	})
	ep := writeEndpoint(t, b, ProfileDefault, func(_ context.Context, tool string) error {
		trace = append(trace, "write "+tool)
		if writePanic {
			panic("write policy")
		}
		return writeDeny
	})
	if err := ep.UseCatalogFilter(CatalogFilter{Visible: func(context.Context, string) bool { return false }, CursorError: "c", IncompletePageError: "p"}); err != nil {
		t.Fatal(err)
	}
	var sink []string
	note := func(w WriteTool[pin, wout]) WriteTool[pin, wout] {
		inner := w.Handle
		w.Handle = func(ctx context.Context, req *mcp.CallToolRequest, i pin) (wout, error) {
			trace = append(trace, "module")
			return inner(ctx, req, i)
		}
		return w
	}
	host := HostPolicy{AllowWrites: true, Failures: []Summary{{Class: errDenied, Text: "host denied"}}, Authorize: func(_ context.Context, tool string) error {
		trace = append(trace, "package "+tool)
		if pkgPanic {
			panic("package policy")
		}
		return pkgDeny
	}}
	direct := submit("submit", &sink)
	inner := direct.Handle
	direct.Handle = func(ctx context.Context, req *mcp.CallToolRequest, i in) (out, error) {
		trace = append(trace, "module")
		return inner(ctx, req, i)
	}
	err := errors.Join(AddWriteTool(ep, direct),
		ep.AddPackage(Package{Name: "p", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{Write(note(psubmit("p.submit", &sink)))}}, host))
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, ep)
	const ok, suffix = `{"schema_version":2,"event_id":"t1","untrusted_data":{"echo":"accepted"}}`, "\n[event_id: t1]"
	for _, tc := range []struct {
		name, tool, args     string
		issue, write, pkg    error
		writePanic, pkgPanic bool
		want, trace          string
	}{
		{"packaged", "p.submit", `{"text":"x"}`, nil, nil, nil, false, false, ok, "issue write p.submit package p.submit module"},
		{"direct", "submit", `{"text":"x"}`, nil, nil, nil, false, false, ok, "issue write submit module"},
		{"issuer error", "p.submit", `{"text":"x"}`, errDenied, nil, nil, false, false, "failed", "issue"},
		{"write refusal, host text", "p.submit", `{"text":"x"}`, nil, errDenied, nil, false, false, "host denied" + suffix, "issue write p.submit"},
		{"write refusal, never module text", "p.submit", `{"text":"x"}`, nil, keyed{"a", errGone}, nil, false, false, "failed" + suffix, "issue write p.submit"},
		{"write refusal, direct catalog", "submit", `{"text":"x"}`, nil, keyed{"a", errGone}, nil, false, false, "gone a" + suffix, "issue write submit"},
		{"write panic", "p.submit", `{"text":"x"}`, nil, nil, nil, true, false, "failed" + suffix, "issue write p.submit recovered"},
		{"package refusal", "p.submit", `{"text":"x"}`, nil, nil, keyed{"a", errGone}, false, false, "failed" + suffix, "issue write p.submit package p.submit"},
		{"package panic", "p.submit", `{"text":"x"}`, nil, nil, nil, false, true, "failed" + suffix, "issue write p.submit package p.submit recovered"},
		{"invalid input", "p.submit", `{"text":1}`, nil, nil, nil, false, false, "invalid" + suffix, "issue write p.submit package p.submit"},
		{"invalid direct input", "submit", `{"tags":"x"}`, nil, nil, nil, false, false, "invalid" + suffix, "issue write submit"},
	} {
		trace, sink = nil, nil
		issueErr, writeDeny, pkgDeny, writePanic, pkgPanic = tc.issue, tc.write, tc.pkg, tc.writePanic, tc.pkgPanic
		got := text(call(t, cs, tc.tool, json.RawMessage(tc.args)))
		want := "started false " + tc.trace + " completed false"
		if got != tc.want || strings.Join(trace, " ") != want {
			t.Errorf("%s: %q\n%s\nwant %q\n%s", tc.name, got, strings.Join(trace, " "), tc.want, want)
		}
		if ran := slices.Contains(trace, "module"); ran != (len(sink) == 1) || ran != (tc.want == ok) {
			t.Errorf("%s: handler ran %t, sink %v", tc.name, ran, sink)
		}
	}
}

// TestWriteUnknownOutcome (K5): a write that committed and then failed is
// answered with a literal, observed once and never retried; the kit claims
// nothing about whether it was written.
func TestWriteUnknownOutcome(t *testing.T) {
	var completions []Completion
	var starts []Start
	b := New(Options{Observer: Observer{
		Started:   func(_ context.Context, s Start) { starts = append(starts, s) },
		Completed: func(_ context.Context, c Completion) { completions = append(completions, c) },
	}})
	var sink []string
	for _, profile := range []Profile{ProfileDefault, ProfileM365} {
		ep := writeEndpoint(t, b, profile, allowWrites)
		if err := errors.Join(AddWriteTool(ep, submit("submit", &sink)),
			ep.AddPackage(Package{Name: "p", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{Write(psubmit("p.submit", &sink))}}, HostPolicy{AllowWrites: true})); err != nil {
			t.Fatal(err)
		}
	}
	for _, ep := range b.endpoints {
		cs := connect(t, ep)
		for _, tool := range []string{"submit", "p.submit"} {
			for arg, want := range map[string]string{"fail": "gone a", "panic": "failed", "large": "too large"} {
				sink, starts, completions = nil, nil, nil
				res := call(t, cs, tool, map[string]any{"text": arg})
				if !res.IsError || text(res) != want || res.StructuredContent != nil {
					t.Errorf("%s/%s/%s: %v %q", ep.name, tool, arg, res.IsError, text(res))
				}
				if len(sink) != 1 || len(starts) != 1 || len(completions) != 1 || starts[0].ReadOnly || completions[0].ReadOnly || !completions[0].IsError {
					t.Errorf("%s/%s/%s: sink %v starts %+v completions %+v", ep.name, tool, arg, sink, starts, completions)
				}
			}
		}
	}
}

// TestReadsStayReadOnly: a read's observations and admission say read-only.
func TestReadsStayReadOnly(t *testing.T) {
	var seen []string
	b := New(Options{Observer: Observer{
		Started:   func(_ context.Context, s Start) { seen = append(seen, fmt.Sprint(s.ReadOnly)) },
		Completed: func(_ context.Context, c Completion) { seen = append(seen, fmt.Sprint(c.ReadOnly)) },
	}})
	ep := endpoint(t, b, ProfileDefault, nil)
	if err := AddReadTool(ep, echo(new(int))); err != nil {
		t.Fatal(err)
	}
	call(t, connect(t, ep), "echo", map[string]any{"text": "hi"})
	if fmt.Sprint(seen) != "[true true]" {
		t.Errorf("observed %v", seen)
	}
}
