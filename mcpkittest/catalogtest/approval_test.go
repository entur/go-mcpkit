package catalogtest_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/mcpkittest/catalogtest"
)

// approvals is a module's package with an approval-required write and a read.
func approvals(c *calls, effect mcpkit.WriteEffect) mcpkit.Package {
	failures := mcpkit.Failures{Fallback: "The request failed; it may still have been recorded."}
	return mcpkit.Package{Name: "approvals", Owner: mcpkit.Owner{Team: "Records", Contact: "records@example.com"}, Tools: []mcpkit.Tool{
		mcpkit.Write(mcpkit.WriteTool[lookupIn, lookupOut]{Tool: &mcp.Tool{Name: "record_write", Title: "Write a record", Description: "Writes a record."},
			Output: budget, Failures: failures, Effect: effect,
			Prepare: func(context.Context, lookupIn) (mcpkit.WritePlan[lookupOut], error) {
				c.n++
				return mcpkit.WritePlan[lookupOut]{Domain: "d", Canonical: []byte("c"), Text: "t", Commit: func(context.Context) (lookupOut, error) {
					c.n++
					return lookupOut{}, nil
				}}, nil
			}}),
		mcpkit.Read(mcpkit.ReadTool[lookupIn, lookupOut]{Tool: &mcp.Tool{Name: "record_get", Title: "Get a record", Description: "Gets a record by id."},
			Output: budget, Failures: failures, Handle: c.handle}),
	}}
}

// TestSuggestionsApprovalPackages: read, legacy-write and approval packages
// all yield their suggestions and pins, with no registration and no
// callback; an approval write's pin is the same as on a real endpoint.
func TestSuggestionsApprovalPackages(t *testing.T) {
	var c calls
	for name, p := range map[string]mcpkit.Package{
		"legacy writes": records(&c), "approval": approvals(&c, mcpkit.Additive),
		"update": approvals(&c, mcpkit.Update), "soft delete": approvals(&c, mcpkit.SoftDelete),
	} {
		s, err := catalogtest.Suggestions(p)
		if err != nil || len(s) != len(p.Tools) {
			t.Fatalf("%s: %v %+v", name, err, s)
		}
		for _, sg := range s {
			if sg.Based == "" || sg.Package.Name != p.Name {
				t.Errorf("%s: %+v", name, sg)
			}
		}
	}
	if c.n != 0 {
		t.Errorf("the probes ran %d callbacks", c.n)
	}
	mixed := approvals(&c, mcpkit.Additive)
	mixed.Tools = append(mixed.Tools, records(&c).Tools[0])
	if _, err := catalogtest.Suggestions(mixed); err == nil || !strings.Contains(err.Error(), "only Prepare writes") {
		t.Errorf("a mixed package: %v", err)
	}

	// The pin a host reviews is the one a real approval endpoint admits.
	p := approvals(&c, mcpkit.SoftDelete)
	changes := map[string]mcpkit.WriteEffect{"record_write": mcpkit.SoftDelete}
	s, _ := catalogtest.Suggestions(p)
	b := mcpkit.New(mcpkit.Options{})
	var trusted int
	ep, err := b.Endpoint("real", mcpkit.EndpointOptions{Implementation: mcp.Implementation{Name: "real"},
		Access: mcpkit.Protected(func(h http.Handler) http.Handler { return h }, "test"), Instructions: rule(t),
		Writes: &mcpkit.WritePolicy{Authorize: c.authorize, AllowedChanges: changes, Approval: &mcpkit.Approval{Audience: "a", Epoch: "1", Question: "q",
			Keys:        []mcpkit.ApprovalKey{{ID: "k", Secret: []byte(strings.Repeat("s", 32))}},
			Principal:   func(context.Context) (string, error) { trusted++; return "p", nil },
			TrustClient: func(context.Context) error { trusted++; return nil }}}})
	if err != nil {
		t.Fatal(err)
	}
	host := mcpkit.HostPolicy{AllowWrites: true, AllowedChanges: changes, Failures: []mcpkit.Summary{{Class: mcpkit.ErrApprovalUnavailable, Text: "u"},
		{Class: mcpkit.ErrApprovalDeclined, Text: "d"}, {Class: mcpkit.ErrApprovalInvalid, Text: "i"}}}
	if err := ep.AddPackage(p, host); err != nil {
		t.Fatal(err)
	}
	for _, e := range ep.Catalog() {
		for _, sg := range s {
			if sg.Name == e.Tool.Name && sg.Based != e.Based {
				t.Errorf("%s: pin %s, registered %s", sg.Name, sg.Based, e.Based)
			}
		}
	}
	if c.n != 0 || trusted != 0 {
		t.Errorf("registration ran %d callbacks, %d approval callbacks", c.n, trusted)
	}

	// Only the soft delete needs approval and an explicit effect.
	out, err := catalogtest.Render(ep.Catalog(), mcpkit.ProfileDefault)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(out), `"requiresApproval": true`) != 1 || strings.Count(string(out), `"effect": "softDelete"`) != 1 {
		t.Errorf("render:\n%s", out)
	}
}
