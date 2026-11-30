package mcpkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit/internal/pack"
	"github.com/entur/go-mcpkit/mcpkittest/trust"
)

// unhashable is an error type of comparable type whose values may not be.
type unhashable struct{ detail any }

func (unhashable) Error() string { return "unhashable" }

type pout struct {
	Echo string `json:"echo"`
}

// fixture is a package of one typed and one projected tool. The typed one
// echoes, panics on "panic" and fails on "fail"; the projected one answers
// with a payload, an event_id collision, a payload error or an unencodable
// value, as q says.
type fixture struct {
	typed ReadTool[in, pout]
	proj  ProjectedTool
	short string
	tools []Tool // replaces the two when non-nil
	pkg   Package
	host  HostPolicy
}

func newFixture(trace *[]string) *fixture {
	module := Failures{Fallback: failures.Fallback, Ordered: slices.Clone(failures.Ordered), Key: failures.Key}
	return &fixture{
		typed: ReadTool[in, pout]{Tool: &mcp.Tool{Name: "p.echo", Title: "Echo", Description: "echoes"}, Output: policy, Failures: module,
			Handle: func(_ context.Context, _ *mcp.CallToolRequest, i in) (pout, error) {
				*trace = append(*trace, "module")
				switch i.Text {
				case "panic":
					panic("module panic")
				case "fail":
					return pout{}, keyed{"a", errGone}
				}
				return pout{Echo: i.Text}, nil
			}},
		proj: ProjectedTool{Tool: &mcp.Tool{Name: "p.proj", Title: "Projected", Description: "projects",
			InputSchema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"q": {Type: "string"}}}},
			DataSchema: &jsonschema.Schema{Type: "object"}, Output: policy, Failures: module,
			Handle: func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any, invalid error) (any, bool, error) {
				*trace = append(*trace, "module")
				switch {
				case invalid != nil:
					return nil, false, invalid
				case args["q"] == "collide":
					return map[string]any{"event_id": 7}, false, nil
				case args["q"] == "marshal":
					return panicMarshaler{}, false, nil
				}
				return map[string]any{"r": args["q"], "n": map[string]any{"event_id": "domain"}}, args["q"] == "tool-error", nil
			}},
		short: "short",
		pkg:   Package{Name: "pkg", Owner: Owner{Team: "Team", Contact: "team@example.com"}},
		host:  HostPolicy{Failures: []Summary{{Class: errDenied, Text: "host denied"}}},
	}
}

func (f *fixture) build() Package {
	p := f.pkg
	p.Tools = f.tools
	if p.Tools == nil {
		p.Tools = []Tool{Read(f.typed), Projected(f.proj).WithShortDescription(f.short)}
	}
	return p
}

// TestAddPackageRefusals: every refused package leaves the endpoint's tools,
// packages, SDK tool list and Registered events as they were.
func TestAddPackageRefusals(t *testing.T) {
	var registered []string
	b := New(Options{Observer: Observer{Registered: func(name string) { registered = append(registered, name) }},
		EventID: func(context.Context, Start) (string, error) { return "", nil }})
	eps := map[Profile]*Endpoint{ProfileDefault: endpoint(t, b, ProfileDefault, nil), ProfileM365: endpoint(t, b, ProfileM365, nil)}
	for _, ep := range eps {
		held := newFixture(new([]string))
		held.typed.Tool.Name = "held.echo"
		held.pkg.Name, held.tools = "held", []Tool{Read(held.typed)}
		if err := errors.Join(AddReadTool(ep, echo(new(int))), ep.AddPackage(held.build(), HostPolicy{})); err != nil {
			t.Fatal(err)
		}
	}
	baseline := fmt.Sprint(registered)
	header := &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"q": {Type: "string", Extra: map[string]any{"x-mcp-header": "Q"}}}}
	for _, tc := range []struct {
		name string
		m365 bool
		edit func(*fixture)
		want string
	}{
		{"package name", false, func(f *fixture) { f.pkg.Name = "Pkg" }, "name must match"},
		{"owner space", false, func(f *fixture) { f.pkg.Owner.Team = " Team" }, "owner"},
		{"owner format", false, func(f *fixture) { f.pkg.Owner.Contact = "a\u200bb" }, "owner"},
		{"no tools", false, func(f *fixture) { f.tools = []Tool{} }, "no tools"},
		{"zero tool", false, func(f *fixture) { f.tools = []Tool{Read(f.typed), {}} }, "zero"},
		{"twice in package", false, func(f *fixture) { f.tools = []Tool{Read(f.typed), Read(f.typed)} }, "declared twice"},
		{"package on endpoint", false, func(f *fixture) { f.pkg.Name = "held" }, "already registered"},
		{"tool on endpoint", false, func(f *fixture) { f.proj.Tool.Name = "echo" }, "already registered"},
		{"tool name", false, func(f *fixture) { f.proj.Tool.Name = "p proj" }, "[A-Za-z0-9_.-]"},
		{"second title", false, func(f *fixture) { f.proj.Tool.Title = "" }, "no title"},
		{"second schema", false, func(f *fixture) { f.proj.Tool.InputSchema = &jsonschema.Schema{Type: "string"} }, "must be an object"},
		{"second policy", false, func(f *fixture) { f.proj.Output.MaxStringBytes = 0 }, "budgets"},
		{"second catalog", false, func(f *fixture) { f.proj.Failures.Fallback = "" }, "fallback"},
		{"keyed host", false, func(f *fixture) { f.host.Failures[0].Key = "k" }, "keyed"},
		{"unhashable host class", false, func(f *fixture) { f.host.Failures[0].Class = unhashable{[]string{"x"}} }, "comparable class"},
		{"repeated host", false, func(f *fixture) { f.host.Failures = append(f.host.Failures, f.host.Failures[0]) }, "repeats"},
		{"blank host fallback", false, func(f *fixture) { f.host.Fallback = " " }, "host fallback"},
		{"module marker", false, func(f *fixture) { f.proj.Failures.Ordered[1].Text = "gone [event_id: x]" }, "reserved"},
		{"host marker", false, func(f *fixture) { f.host.Fallback = "failed [event_id: x]" }, "reserved"},
		{"optional typed event_id", true, func(f *fixture) { f.tools = []Tool{Read(echo(new(int)))} }, "event_id"},
		{"projected event_id", true, func(f *fixture) { f.proj.DataSchema.Properties = map[string]*jsonschema.Schema{"event_id": {}} }, "event_id"},
		{"nested header", false, func(f *fixture) { f.proj.Tool.InputSchema = header }, "x-mcp-header"},
		{"long short description", false, func(f *fixture) { f.short = strings.Repeat("é", 1025) }, "short description"},
		{"long M365 description", true, func(f *fixture) { f.typed.Tool.Description = strings.Repeat("x", 1025) }, "1,024"},
		{"not admitted", false, func(f *fixture) { f.host.Admit = func(PackageInfo, []ToolInfo) error { return errDenied } }, "not admitted"},
	} {
		f := newFixture(new([]string))
		tc.edit(f)
		ep := eps[map[bool]Profile{false: ProfileDefault, true: ProfileM365}[tc.m365]]
		if err := ep.AddPackage(f.build(), f.host); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}

	// A filtered catalog takes a package only below one full page.
	filtered := endpoint(t, b, ProfileDefault, nil)
	if err := filtered.UseCatalogFilter(CatalogFilter{Visible: func(context.Context, string) bool { return true }, CursorError: "c", IncompletePageError: "p"}); err != nil {
		t.Fatal(err)
	}
	filtered.tools = make([]string, mcp.DefaultPageSize-2)
	if err := filtered.AddPackage(newFixture(new([]string)).build(), HostPolicy{}); err == nil || !strings.Contains(err.Error(), "one page") {
		t.Errorf("a full filtered page took a package: %v", err)
	}

	// Sealing while Admit runs refuses the commit.
	admitted, resume, done := make(chan struct{}), make(chan struct{}), make(chan error)
	go func() {
		done <- eps[ProfileDefault].AddPackage(newFixture(new([]string)).build(), HostPolicy{Admit: func(PackageInfo, []ToolInfo) error {
			close(admitted)
			<-resume
			return nil
		}})
	}()
	<-admitted
	filtered.tools = nil
	cs := map[Profile]*mcp.ClientSession{ProfileDefault: connect(t, eps[ProfileDefault]), ProfileM365: connect(t, eps[ProfileM365])}
	close(resume)
	if err := <-done; !errors.Is(err, errSealed) {
		t.Errorf("commit after seal: %v", err)
	}
	for profile, ep := range eps {
		list, err := cs[profile].ListTools(context.Background(), nil)
		if err != nil || len(list.Tools) != 2 || fmt.Sprint(ep.tools, ep.packages) != "[echo held.echo] [held]" {
			t.Errorf("%d: refused packages leaked: %v %v %v", profile, list, ep.tools, ep.packages)
		}
	}
	if fmt.Sprint(registered) != baseline {
		t.Errorf("Registered = %v, want %s", registered, baseline)
	}
}

// TestAddPackageIsFrozen: a package registers in order on both profiles with
// the profile's wording, and nothing the module or host still holds changes
// what is served.
func TestAddPackageIsFrozen(t *testing.T) {
	var registered []string
	var admitted [][]ToolInfo
	b := New(Options{Observer: Observer{Registered: func(name string) { registered = append(registered, name) }}})
	f := newFixture(new([]string))
	f.host.Admit = func(_ PackageInfo, infos []ToolInfo) error {
		admitted = append(admitted, slices.Clone(infos))
		infos[0].Name = "changed"
		return nil
	}
	cs := map[Profile]*mcp.ClientSession{}
	eps := map[Profile]*Endpoint{ProfileDefault: endpoint(t, b, ProfileDefault, nil), ProfileM365: endpoint(t, b, ProfileM365, nil)}
	for _, profile := range []Profile{ProfileDefault, ProfileM365} {
		if err := eps[profile].AddPackage(f.build(), f.host); err != nil {
			t.Fatal(err)
		}
	}
	for profile, ep := range eps {
		cs[profile] = connect(t, ep)
	}
	f.typed.Tool.Description, f.proj.Tool.Title, f.proj.Failures.Fallback = "changed", "changed", "changed"
	f.proj.Tool.InputSchema.(*jsonschema.Schema).Properties["q"].Type = "integer"
	f.host.Failures[0].Text = "changed [event_id: x]"
	f.host.Authorize = func(context.Context, string) error { return errDenied }

	if fmt.Sprint(registered) != "[p.echo p.proj p.echo p.proj]" ||
		fmt.Sprint(admitted) != "[[{p.echo Echo echoes {512 64} true false true} {p.proj Projected projects {512 64} true false true}] [{p.echo Echo echoes {512 64} true false true} {p.proj Projected short {512 64} true false true}]]" {
		t.Errorf("registered %v, admitted %v", registered, admitted)
	}
	for profile, s := range cs {
		list, err := s.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := fmt.Sprintf("%s %s %s %t", list.Tools[0].Description, list.Tools[1].Description, list.Tools[1].Title, list.Tools[1].OutputSchema == nil)
		if want := map[Profile]string{ProfileDefault: "echoes projects Projected false", ProfileM365: "echoes short Projected true"}[profile]; got != want {
			t.Errorf("%d: served %q, want %q", profile, got, want)
		}
		if got := text(call(t, s, "p.proj", map[string]any{"q": "x"})); got != `{"schema_version":2,"untrusted_data":{"n":{"event_id":"domain"},"r":"x"}}` {
			t.Errorf("%d: %s", profile, got)
		}
	}
}

// TestPackagedFailureText: host summaries first, the module's catalog (and
// its Key) only on a host miss, the host's fallback when set; an Authorize
// error never reaches module text.
func TestPackagedFailureText(t *testing.T) {
	host := []Summary{{Class: errGone, Text: "host gone"}, {Class: errDenied, Text: "host denied"}}
	for _, tc := range []struct {
		name      string
		host      []Summary
		fallback  string
		err       error
		authorize bool
		key       bool // the module's Key may run
		want      string
	}{
		{"host before the module's Key", host, "", keyed{"a", errGone}, false, false, "host gone"},
		{"host order on a joined error", host, "", errors.Join(errDenied, errGone), false, false, "host gone"},
		{"module keyed after host miss", host[1:], "", keyed{"a", errGone}, false, true, "gone a"},
		{"module unknown key", host[1:], "", keyed{"zz", errGone}, false, true, "gone"},
		{"module fallback inherited", host, "", errors.New("x"), false, true, "failed"},
		{"host fallback", host, "host failed", errors.New("x"), false, true, "host failed"},
		{"authorize host hit", host, "", errDenied, true, false, "host denied"},
		{"authorize miss the module matches", host[1:], "", keyed{"a", errGone}, true, false, "failed"},
		{"authorize miss with host fallback", nil, "host failed", errGone, true, false, "host failed"},
	} {
		c := &callee{failures: Failures{Fallback: failures.Fallback, Ordered: failures.Ordered, Key: failures.Key}}
		if !tc.key {
			c.failures.Key = func(error) string { panic("module Key ran") }
		}
		(&packaged{host: tc.host, fallback: tc.fallback}).apply(c)
		got := map[bool]func(error) string{false: c.text, true: c.refusal}[tc.authorize](tc.err)
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestPackModes: one marshal, normalize and measure for every mode, the
// budget measured on the final envelope with its token.
func TestPackModes(t *testing.T) {
	const root = `{"schema_version":2,`
	for _, tc := range []struct {
		name  string
		value any
		mode  pack.Mode
		token string
		want  string
	}{
		{"direct promotes", map[string]any{"event_id": "evt", "a": "b"}, pack.Promote, "", root + `"event_id":"evt","untrusted_data":{"a":"b"}}`},
		{"direct refuses a non-string", map[string]any{"event_id": 42}, pack.Promote, "", "decode tool output event_id"},
		{"direct token replaces any type", map[string]any{"event_id": 42, "a": "b"}, pack.Replace, "tok", root + `"event_id":"tok","untrusted_data":{"a":"b"}}`},
		{"package token, nested kept", map[string]any{"n": map[string]any{"event_id": "domain"}}, pack.Reject, "tok", root + `"event_id":"tok","untrusted_data":{"n":{"event_id":"domain"}}}`},
		{"package without token", "text", pack.Reject, "", root + `"untrusted_data":"text"}`},
		{"package collision", map[string]any{"event_id": nil}, pack.Reject, "tok", pack.ErrReserved.Error()},
	} {
		_, wire, err := pack.Pack(tc.value, 512, 64, tc.mode, tc.token)
		got := string(wire)
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}

	hostile := map[string]any{"t": trust.Poison("t"), trust.JSONBreakout: trust.Unsafe}
	for _, mode := range []pack.Mode{pack.Promote, pack.Replace, pack.Reject} {
		token := map[bool]string{true: "tok"}[mode != pack.Promote]
		e, wire, err := pack.Pack(hostile, 1<<20, 64, mode, token)
		if err != nil {
			t.Fatal(err)
		}
		var data any
		trust.AssertNoRootSiblings(t, wire, token)
		if err := json.Unmarshal(e.UntrustedData, &data); err != nil {
			t.Fatal(err)
		}
		trust.AssertPayloadNeutralized(t, "hostile", data)
		if _, _, err := pack.Pack(hostile, len(wire), 64, mode, token); err != nil {
			t.Errorf("mode %d at the exact budget: %v", mode, err)
		}
		if _, _, err := pack.Pack(hostile, len(wire)-1, 64, mode, token); !errors.Is(err, pack.ErrTooLarge) {
			t.Errorf("mode %d one byte over: %v", mode, err)
		}
	}

	for id, want := range map[string]bool{"": false, "a": true, "A-z._~9": true, strings.Repeat("x", 128): true, strings.Repeat("x", 129): false, "a b": false, "é": false, "a/b": false} {
		if validToken(id) != want {
			t.Errorf("validToken(%q) = %t", id, !want)
		}
	}
}

// TestPackagedCalls drives the call boundary through every outcome: the
// order of observer events, issuer, Authorize and module code, the accepted
// token through every later failure, and provenance.
func TestPackagedCalls(t *testing.T) {
	var trace []string
	var issue func(Start) (string, error)
	var deny error
	b := New(Options{
		Observer: Observer{
			Started:    func(_ context.Context, s Start) { trace = append(trace, "started "+s.Endpoint+"/"+s.Package.Name) },
			PackFailed: func(context.Context, PackFailure) { trace = append(trace, "packfailed") },
			Recovered:  func(context.Context, Recovery) { trace = append(trace, "recovered") },
			Completed: func(_ context.Context, c Completion) {
				trace = append(trace, fmt.Sprintf("completed %s/%s %q %d", c.Endpoint, c.Package.Owner.Team, c.EventID, c.OutputBytes))
			},
		},
		EventID: func(_ context.Context, s Start) (string, error) {
			trace = append(trace, "issue")
			return issue(s)
		},
	})
	f := newFixture(&trace)
	f.host.Authorize = func(context.Context, string) error {
		trace = append(trace, "authorize")
		return deny
	}
	ep, m365 := endpoint(t, b, ProfileDefault, nil), endpoint(t, b, ProfileM365, nil)
	direct := echo(new(int))
	inner := direct.Handle
	direct.Handle = func(ctx context.Context, req *mcp.CallToolRequest, i in) (out, error) {
		trace = append(trace, "module")
		return inner(ctx, req, i)
	}
	if err := errors.Join(ep.AddPackage(f.build(), f.host), m365.AddPackage(f.build(), f.host), AddReadTool(ep, direct)); err != nil {
		t.Fatal(err)
	}
	cs, cs365 := connect(t, ep), connect(t, m365)

	const env, pkg = `{"schema_version":2,"event_id":"t1","untrusted_data":`, "started TestPackagedCalls0/pkg issue "
	t1 := func(Start) (string, error) { return "t1", nil }
	optOut := func(s Start) (string, error) { return map[bool]string{true: "t1"}[s.Package.Name != ""], nil }
	for _, tc := range []struct {
		name, tool, args string
		issue            func(Start) (string, error)
		deny             error
		want, trace      string
	}{
		{"typed", "p.echo", `{"text":"hi"}`, t1, nil, env + `{"echo":"hi"}}`, pkg + "authorize module"},
		{"projected", "p.proj", `{"q":"x"}`, t1, nil, env + `{"n":{"event_id":"domain"},"r":"x"}}`, pkg + "authorize module"},
		{"invalid typed input", "p.echo", `{"text":1}`, t1, nil, "invalid\n[event_id: t1]", pkg + "authorize"},
		{"projected verdict", "p.proj", `{"q":1}`, t1, nil, "invalid\n[event_id: t1]", pkg + "authorize module"},
		{"host refusal", "p.echo", `{}`, t1, errDenied, "host denied\n[event_id: t1]", pkg + "authorize"},
		{"unmatched refusal", "p.echo", `{}`, t1, keyed{"a", errGone}, "failed\n[event_id: t1]", pkg + "authorize"},
		{"module error", "p.echo", `{"text":"fail"}`, t1, nil, "gone a\n[event_id: t1]", pkg + "authorize module"},
		{"module panic", "p.echo", `{"text":"panic"}`, t1, nil, "failed\n[event_id: t1]", pkg + "authorize module recovered"},
		{"payload event_id", "p.proj", `{"q":"collide"}`, t1, nil, "failed\n[event_id: t1]", pkg + "authorize module packfailed"},
		{"packing panic", "p.proj", `{"q":"marshal"}`, t1, nil, "failed\n[event_id: t1]", pkg + "authorize module recovered"},
		{"payload error", "p.proj", `{"q":"tool-error"}`, t1, nil, env + `{"n":{"event_id":"domain"},"r":"tool-error"}}`, pkg + "authorize module"},
		{"opt-out", "p.echo", `{"text":"hi"}`, func(Start) (string, error) { return "", nil }, nil, `{"schema_version":2,"untrusted_data":{"echo":"hi"}}`, pkg + "authorize module"},
		{"opt-out failure", "p.echo", `{"text":"fail"}`, func(Start) (string, error) { return "", nil }, nil, "gone a", pkg + "authorize module"},
		{"issuer error", "p.echo", `{}`, func(Start) (string, error) { return "t1", errDenied }, nil, "failed", pkg[:len(pkg)-1]},
		{"invalid token", "p.echo", `{}`, func(Start) (string, error) { return "t 1", nil }, nil, "failed", pkg + "packfailed"},
		{"issuer panic", "p.echo", `{}`, func(Start) (string, error) { panic("issuer") }, nil, "failed", pkg + "recovered"},
		{"direct migrates later", "echo", `{"text":"hi"}`, optOut, nil, `{"schema_version":2,"event_id":"evt","untrusted_data":{"echo":"hi"}}`, "started TestPackagedCalls0/ issue module"},
		{"direct with token", "echo", `{"text":"hi"}`, t1, nil, env + `{"echo":"hi"}}`, "started TestPackagedCalls0/ issue module"},
	} {
		trace, issue, deny = nil, tc.issue, tc.deny
		res := call(t, cs, tc.tool, json.RawMessage(tc.args))
		got := text(res)
		token, team := "", map[bool]string{true: "Team"}[tc.tool != "echo"]
		if strings.Contains(got, "t1") {
			token = "t1"
		}
		want := fmt.Sprintf("%s completed TestPackagedCalls0/%s %q %d", tc.trace, team, token, len(got))
		if got != tc.want || strings.Join(trace, " ") != want || (res.StructuredContent == nil) != (got[0] != '{') {
			t.Errorf("%s: %q\n%s\nwant %q\n%s", tc.name, got, strings.Join(trace, " "), tc.want, want)
		}
	}

	issue = t1
	for tool, args := range map[string]any{"p.echo": map[string]any{"text": "hi"}, "p.proj": map[string]any{"q": "hi"}} {
		if a, b := text(call(t, cs, tool, args)), text(call(t, cs365, tool, args)); a != b || !strings.HasPrefix(a, env) {
			t.Errorf("%s: default %s, M365 %s", tool, a, b)
		}
	}
}
