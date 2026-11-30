package packagetest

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

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/mcpkittest"
	"github.com/entur/go-mcpkit/output"
)

type in struct {
	Text string `json:"text"`
}

type out struct {
	Echo string `json:"echo"`
}

var errMissing = errors.New("missing")

// tiny is a module's package: a typed echo that fails on "missing", and a
// projected lookup whose payload reports a tool error for "bad".
func tiny() mcpkit.Package {
	policy := output.Policy{MaxEnvelopeBytes: 1024, MaxStringBytes: 128}
	catalog := mcpkit.Failures{Fallback: "The lookup failed.", Ordered: []mcpkit.Summary{{Class: errMissing, Text: "Nothing found."}}}
	return mcpkit.Package{Name: "tiny", Owner: mcpkit.Owner{Team: "Tiny", Contact: "tiny@example.com"}, Tools: []mcpkit.Tool{
		mcpkit.Read(mcpkit.ReadTool[in, out]{Tool: &mcp.Tool{Name: "echo", Title: "Echo"}, Output: policy, Failures: catalog,
			Handle: func(_ context.Context, _ *mcp.CallToolRequest, i in) (out, error) {
				if i.Text == "missing" {
					return out{}, errMissing
				}
				return out{Echo: i.Text}, nil
			}}),
		mcpkit.Projected(mcpkit.ProjectedTool{Tool: &mcp.Tool{Name: "lookup", Title: "Lookup", InputSchema: &jsonschema.Schema{Type: "object"}},
			DataSchema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"r": {Type: "string"}}}, Output: policy, Failures: catalog,
			Handle: func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any, invalid error) (any, bool, error) {
				return map[string]any{"r": fmt.Sprint(args["q"])}, args["q"] == "bad", invalid
			}}).WithShortDescription("Looks up."),
	}}
}

func TestCheck(t *testing.T) {
	var checked []string
	Check(t, tiny(), []Case{
		{Tool: "echo", Arguments: map[string]any{"text": "hi"}, Check: func(t testing.TB, r *mcp.CallToolResult) {
			checked = append(checked, r.Content[0].(*mcp.TextContent).Text)
		}},
		{Tool: "echo", Arguments: map[string]any{"text": "missing"}, WantError: true},
		{Tool: "lookup", Arguments: map[string]any{"q": "x"}},
		{Tool: "lookup", Arguments: map[string]any{"q": "bad"}, WantError: true},
	})
	want := `{"schema_version":2,"event_id":"packagetest","untrusted_data":{"echo":"hi"}}`
	if len(checked) != 2 || checked[0] != want || checked[1] != want {
		t.Errorf("Case.Check saw %q", checked)
	}
}

// many is a valid package of more tools than one tools/list page.
func many() (mcpkit.Package, []Case) {
	p := mcpkit.Package{Name: "many", Owner: mcpkit.Owner{Team: "Many", Contact: "many@example.com"}}
	var cases []Case
	for i := range mcp.DefaultPageSize + 1 {
		name := fmt.Sprintf("t%04d", i)
		p.Tools = append(p.Tools, mcpkit.Read(mcpkit.ReadTool[struct{}, struct{}]{Tool: &mcp.Tool{Name: name, Title: name},
			Output: output.Policy{MaxEnvelopeBytes: 128, MaxStringBytes: 8}, Failures: mcpkit.Failures{Fallback: "Failed."},
			Handle: func(context.Context, *mcp.CallToolRequest, struct{}) (struct{}, error) { return struct{}{}, nil }}))
		cases = append([]Case{{Tool: name}}, cases...) // the last page's tool first
	}
	return p, cases
}

func TestRunnerFindings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pkg   func() (mcpkit.Package, []Case)
		cases []Case
		want  string
	}{
		{"unknown tool and uncovered tools", nil, []Case{{Tool: "nope"}, {Tool: "echo", WantError: true}},
			`case for unknown tool "nope"|tool "echo" has no successful case|tool "lookup" has no successful case`},
		{"wrong outcome", nil, []Case{{Tool: "echo", Arguments: map[string]any{"text": "missing"}}, {Tool: "lookup"}},
			"echo on default: isError = true, want false|echo on m365: isError = true, want false"},
		{"every tools/list page", many, nil, ""},
	} {
		p, cases := tiny(), tc.cases
		if tc.pkg != nil {
			p, cases = tc.pkg()
		}
		var got []string
		for _, err := range run(t, func(testing.TB) mcpkit.Package { return p }, cases, false) {
			got = append(got, err.Error())
		}
		if strings.Join(got, "|") != tc.want {
			t.Errorf("%s: %q", tc.name, got)
		}
	}

	schema, err := mcpkittest.ResultCheck(map[string]any{"type": "object", "required": []string{"untrusted_data"}})
	if err != nil {
		t.Fatal(err)
	}
	result := func(isError bool, structured string, texts ...string) json.RawMessage {
		content := []map[string]string{}
		for _, s := range texts {
			content = append(content, map[string]string{"type": "text", "text": s})
		}
		r := map[string]any{"isError": isError, "content": content}
		if structured != "" {
			r["structuredContent"] = json.RawMessage(structured)
		}
		raw, _ := json.Marshal(r)
		return raw
	}
	env := `{"schema_version":2,"event_id":"packagetest","untrusted_data":{"n":9007199254740993}}`
	for _, tc := range []struct {
		name    string
		res     json.RawMessage
		isError bool
		want    string
	}{
		{"large integer", result(false, env, env), false, ""},
		{"literal", result(true, "", "Failed.\n[event_id: packagetest]"), true, ""},
		{"literal without suffix", result(true, "", "Failed."), true, "neither"},
		{"success without structure", result(false, "", env), false, "neither"},
		{"two items", result(false, env, env, env), false, "one text item"},
		{"schema", result(false, `{}`, `{}`), false, "published output schema"},
		{"text with a suffix", result(false, env, env+"\n[event_id: packagetest]"), false, "not the structured envelope"},
		{"unequal integers", result(false, env, strings.Replace(env, "993", "992", 1)), false, "not the structured envelope"},
		{"no token", result(false, `{"untrusted_data":1}`, `{"untrusted_data":1}`), false, "event_id"},
	} {
		if err := verify(tc.res, tc.isError, schema); tc.want == "" && err != nil || !strings.Contains(fmt.Sprint(err), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

var errSink = errors.New("sink unavailable")

// proposals is a module's package with one additive write into a fake sink
// the factory creates, and one read of that sink. A broken package answers
// every write as an error.
func proposals(made *[][]string, broken bool) func(testing.TB) mcpkit.Package {
	return func(testing.TB) mcpkit.Package {
		sink := &[]string{}
		*made = append(*made, nil)
		i := len(*made) - 1
		policy := output.Policy{MaxEnvelopeBytes: 1024, MaxStringBytes: 128}
		catalog := mcpkit.Failures{Fallback: "The proposal may or may not have been saved.",
			Ordered: []mcpkit.Summary{{Class: errSink, Text: "The proposal may or may not have been saved; check before submitting it again."}}}
		return mcpkit.Package{Name: "proposals", Owner: mcpkit.Owner{Team: "Proposals", Contact: "proposals@example.com"}, Tools: []mcpkit.Tool{
			mcpkit.Write(mcpkit.WriteTool[in, out]{Tool: &mcp.Tool{Name: "propose", Title: "Propose"}, Output: policy, Failures: catalog,
				Handle: func(_ context.Context, _ *mcp.CallToolRequest, a in) (out, error) {
					*sink = append(*sink, a.Text)
					(*made)[i] = slices.Clone(*sink)
					if a.Text == "timeout" || broken {
						return out{}, errSink
					}
					return out{Echo: "received"}, nil
				}}),
			mcpkit.Read(mcpkit.ReadTool[struct{}, out]{Tool: &mcp.Tool{Name: "count", Title: "Count"}, Output: policy, Failures: catalog,
				Handle: func(context.Context, *mcp.CallToolRequest, struct{}) (out, error) {
					return out{Echo: fmt.Sprint(len(*sink))}, nil
				}}),
		}}
	}
}

func TestCheckRefusesWrites(t *testing.T) {
	var made [][]string
	errs := run(t, func(tb testing.TB) mcpkit.Package { return proposals(&made, false)(tb) }, []Case{{Tool: "propose"}, {Tool: "count"}}, false)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), `declares the writes ["propose"]; test it with CheckWrites`) {
		t.Errorf("Check on a write package: %v", errs)
	}
	for _, sink := range made {
		if sink != nil {
			t.Errorf("Check ran a write: %v", made)
		}
	}
}

func TestCheckWrites(t *testing.T) {
	var made [][]string
	cases := []Case{
		{Tool: "propose", Arguments: map[string]any{"text": "a"}},
		{Tool: "propose", Arguments: map[string]any{"text": "timeout"}, WantError: true},
		{Tool: "count"},
	}
	CheckWrites(t, proposals(&made, false), cases)
	// One fresh package per profile: each sink saw each write once.
	if fmt.Sprint(made) != "[[a timeout] [a timeout]]" {
		t.Errorf("sinks = %v", made)
	}

	made = nil
	var got []string
	for _, err := range run(t, proposals(&made, true), cases, true) {
		got = append(got, err.Error())
	}
	if strings.Join(got, "|") != "propose on default: isError = true, want false|propose on m365: isError = true, want false" {
		t.Errorf("broken write package: %q", got)
	}
	made = nil
	if errs := run(t, proposals(&made, false), cases[2:], true); len(errs) != 1 || !strings.Contains(errs[0].Error(), `tool "propose" has no successful case`) {
		t.Errorf("uncovered write: %v", errs)
	}
}

// receipt is a write's payload in the catalog tests.
type receipt struct {
	Status string `json:"status"`
}

func receiptWrite(name string) mcpkit.Tool {
	return mcpkit.Write(mcpkit.WriteTool[struct{}, receipt]{Tool: &mcp.Tool{Name: name, Title: name},
		Output: output.Policy{MaxEnvelopeBytes: 1024, MaxStringBytes: 128}, Failures: mcpkit.Failures{Fallback: "The outcome is unknown."},
		Handle: func(context.Context, *mcp.CallToolRequest, struct{}) (receipt, error) {
			return receipt{Status: "received"}, nil
		}})
}

// TestCheckWritesCatalog: a factory must return the same tools for every
// profile, and every tool of that one catalog needs a successful case.
func TestCheckWritesCatalog(t *testing.T) {
	factory := func(extraOn int) func(testing.TB) mcpkit.Package {
		calls := 0
		return func(testing.TB) mcpkit.Package {
			calls++
			p := mcpkit.Package{Name: "receipts", Owner: mcpkit.Owner{Team: "Receipts", Contact: "receipts@example.com"}, Tools: []mcpkit.Tool{receiptWrite("covered")}}
			if extraOn == 0 || extraOn == calls {
				p.Tools = append(p.Tools, receiptWrite("uncovered"))
			}
			return p
		}
	}
	cases := []Case{{Tool: "covered"}}
	for _, tc := range []struct {
		name    string
		extraOn int // the factory call that adds "uncovered"; 0 for every call
		want    string
	}{
		{"extra write only on the first endpoint", 1, `the package admitted tools ["covered" "uncovered"] on default but ["covered"] on m365; a package factory must return the same tools for every profile`},
		{"extra write only on the second endpoint", 2, `the package admitted tools ["covered"] on default but ["covered" "uncovered"] on m365; a package factory must return the same tools for every profile`},
		{"the same uncovered write on both", 0, `tool "uncovered" has no successful case`},
	} {
		var got []string
		for _, err := range run(t, factory(tc.extraOn), cases, true) {
			got = append(got, err.Error())
		}
		if strings.Join(got, "|") != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
