package packagetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func TestRunnerFindings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cases []Case
		want  string
	}{
		{"unknown tool and uncovered tools", []Case{{Tool: "nope"}, {Tool: "echo", WantError: true}},
			`case for unknown tool "nope"|tool "echo" has no successful case|tool "lookup" has no successful case`},
		{"wrong outcome", []Case{{Tool: "echo", Arguments: map[string]any{"text": "missing"}}, {Tool: "lookup"}},
			"echo on default: isError = true, want false|echo on m365: isError = true, want false"},
	} {
		var got []string
		for _, err := range run(t, tiny(), tc.cases) {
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
	text := func(s string) []mcp.Content { return []mcp.Content{&mcp.TextContent{Text: s}} }
	env := `{"schema_version":2,"event_id":"packagetest","untrusted_data":{}}`
	for _, tc := range []struct {
		name string
		res  mcp.CallToolResult
		want string
	}{
		{"envelope", mcp.CallToolResult{Content: text(env), StructuredContent: json.RawMessage(env)}, ""},
		{"literal", mcp.CallToolResult{IsError: true, Content: text("Failed.\n[event_id: packagetest]")}, ""},
		{"literal without suffix", mcp.CallToolResult{IsError: true, Content: text("Failed.")}, "neither"},
		{"success without structure", mcp.CallToolResult{Content: text(env)}, "neither"},
		{"two items", mcp.CallToolResult{Content: append(text(env), text(env)...), StructuredContent: json.RawMessage(env)}, "one text item"},
		{"schema", mcp.CallToolResult{Content: text(`{}`), StructuredContent: json.RawMessage(`{}`)}, "published output schema"},
		{"text differs", mcp.CallToolResult{Content: text(env + "\n[event_id: packagetest]"), StructuredContent: json.RawMessage(env)}, "not the structured envelope"},
		{"no token", mcp.CallToolResult{Content: text(`{"untrusted_data":1}`), StructuredContent: json.RawMessage(`{"untrusted_data":1}`)}, "event_id"},
	} {
		if err := verify(&tc.res, tc.res.IsError, schema); tc.want == "" && err != nil || !strings.Contains(fmt.Sprint(err), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}
