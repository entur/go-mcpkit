package packagetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/output"
)

// fakeQueue is a module's fake sink, one per package.
type fakeQueue struct {
	mu      sync.Mutex
	commits []string
}

var errTooLong = errors.New("too long")

// approvedProposals is a package with an approval-required write and a read. Each
// call of the factory builds its own fake sink, recorded in queues.
func approvedProposals(queues *[]*fakeQueue, effect mcpkit.WriteEffect) func(testing.TB) mcpkit.Package {
	var mu sync.Mutex
	return func(testing.TB) mcpkit.Package {
		q := &fakeQueue{}
		mu.Lock()
		*queues = append(*queues, q)
		mu.Unlock()
		policy := output.Policy{MaxEnvelopeBytes: 1024, MaxStringBytes: 128}
		failures := mcpkit.Failures{Fallback: "The proposal could not be confirmed; it may have been saved.",
			Ordered: []mcpkit.Summary{{Class: errTooLong, Text: "The proposal is too long."}}}
		return mcpkit.Package{Name: "proposals", Owner: mcpkit.Owner{Team: "P", Contact: "p@example.com"}, Tools: []mcpkit.Tool{
			mcpkit.Write(mcpkit.WriteTool[in, out]{Tool: &mcp.Tool{Name: "propose", Title: "Propose a `term`"}, Output: policy, Failures: failures, Effect: effect,
				Prepare: func(_ context.Context, i in) (mcpkit.WritePlan[out], error) {
					if len(i.Text) > 10 {
						return mcpkit.WritePlan[out]{}, errTooLong
					}
					text := "Term: " + i.Text
					return mcpkit.WritePlan[out]{Domain: "proposals/v1", Canonical: []byte(i.Text), Text: text,
						Commit: func(context.Context) (out, error) {
							q.mu.Lock()
							defer q.mu.Unlock()
							q.commits = append(q.commits, i.Text)
							return out{Echo: "received"}, nil
						}}, nil
				}}),
			mcpkit.Read(mcpkit.ReadTool[in, out]{Tool: &mcp.Tool{Name: "peek", Title: "Peek"}, Output: policy, Failures: failures,
				Handle: func(_ context.Context, _ *mcp.CallToolRequest, i in) (out, error) { return out{Echo: i.Text}, nil }}),
		}}
	}
}

func approvedCases() []ApprovedCase {
	return []ApprovedCase{
		{Case: Case{Tool: "propose", Arguments: map[string]any{"text": "a ``` b"}}, WantReviewBody: "Term: a ``` b"},
		{Case: Case{Tool: "propose", Arguments: map[string]any{"text": "far too long"}, WantError: true}},
		{Case: Case{Tool: "peek", Arguments: map[string]any{"text": "x"}}},
	}
}

func TestCheckApprovedWrites(t *testing.T) {
	var queues []*fakeQueue
	var checked []string
	cases := approvedCases()
	cases[0].Check = func(_ testing.TB, r *mcp.CallToolResult) {
		checked = append(checked, r.Content[0].(*mcp.TextContent).Text)
	}
	CheckApprovedWrites(t, approvedProposals(&queues, mcpkit.Additive), cases)
	// Two case endpoints and two probe endpoints: only the case packages
	// commit, once per profile; the probes never reach a sink.
	var commits []string
	for _, q := range queues {
		commits = append(commits, fmt.Sprint(q.commits))
	}
	if len(queues) != 4 || fmt.Sprint(commits) != "[[a ``` b] [a ``` b] [] []]" || len(checked) != 2 {
		t.Errorf("commits %v, checked %v", commits, checked)
	}
}

func TestApprovedEffects(t *testing.T) {
	var queues []*fakeQueue
	for _, effect := range []mcpkit.WriteEffect{mcpkit.Update, mcpkit.SoftDelete} {
		CheckApprovedWrites(t, approvedProposals(&queues, effect), approvedCases())
	}
	// Both profiles must agree on more than the name and destructive hint.
	effect := mcpkit.Update
	errs := runApproved(t, func(t testing.TB) mcpkit.Package {
		p := approvedProposals(&queues, effect)(t)
		effect = mcpkit.SoftDelete
		return p
	}, approvedCases())
	if len(errs) == 0 {
		t.Error("accepted a different effect on the second profile")
	}
}

func TestApprovedRunnerFindings(t *testing.T) {
	var queues []*fakeQueue
	for name, tc := range map[string]struct {
		mutate func([]ApprovedCase) []ApprovedCase
		want   string
	}{
		"wrong body": {func(c []ApprovedCase) []ApprovedCase { c[0].WantReviewBody = "Term: other"; return c }, "the question is"},
		"no body":    {func(c []ApprovedCase) []ApprovedCase { c[0].WantReviewBody = ""; return c }, "asked for approval"},
		"body on a read": {func(c []ApprovedCase) []ApprovedCase {
			c[2].WantReviewBody = "x"
			return c
		}, "no approval challenge"},
		"no success": {func(c []ApprovedCase) []ApprovedCase { return c[1:] }, `tool "propose" has no successful case`},
	} {
		errs := runApproved(t, approvedProposals(&queues, mcpkit.Additive), tc.mutate(approvedCases()))
		if !strings.Contains(fmt.Sprint(errs), tc.want) {
			t.Errorf("%s: %v", name, errs)
		}
	}
}

func TestChecksRefuseApprovalPackages(t *testing.T) {
	var queues []*fakeQueue
	for _, writes := range []bool{false, true} {
		errs := run(t, approvedProposals(&queues, mcpkit.Additive), []Case{{Tool: "propose", Arguments: map[string]any{"text": "a"}}}, writes)
		if !strings.Contains(fmt.Sprint(errs), "CheckApprovedWrites") {
			t.Errorf("writes=%v: %v", writes, errs)
		}
	}
}

func TestApprovalMessage(t *testing.T) {
	if got, want := approvalMessage("A <b>`x`</b>", "x ```` y"), "A \\<b\\>\\`x\\`\\<\\/b\\>\n\n`````\nx ```` y\n`````"; got != want {
		t.Errorf("approvalMessage = %q, want %q", got, want)
	}
}
