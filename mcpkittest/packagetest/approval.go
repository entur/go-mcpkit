package packagetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/httpguard"
)

// The approval runner's host wording: the checkbox label and the literals
// its host policy answers approval refusals with.
const (
	ApprovalQuestion        = "packagetest: I approve exactly this text"
	ApprovalUnavailableText = "packagetest: approval unavailable; this attempt submitted nothing."
	ApprovalDeclinedText    = "packagetest: approval declined; this attempt submitted nothing."
	ApprovalInvalidText     = "packagetest: approval invalid; this attempt submitted nothing."
)

// ApprovedCase is one call of a package tool on an approval endpoint.
type ApprovedCase struct {
	Case
	// WantReviewBody is the exact WritePlan.Text the call's challenge shows;
	// the runner pins the whole question around it. Empty when the call
	// ends in one round without a challenge: a read, or a write refused
	// before approval, such as invalid input.
	WantReviewBody string
}

// CheckApprovedWrites registers a package that declares approval-required
// writes (WriteTool.Prepare) and runs cases with every check of CheckWrites.
// Its endpoints are Protected, with an allow-all WritePolicy whose Approval
// is the runner's test policy (a fixed key, principal "packagetest", every
// client trusted, ApprovalQuestion) and host summaries for the three
// approval classes. Each call is a 2026-07-28 request declaring form
// elicitation, with distinct JSON-RPC IDs. A case with WantReviewBody must
// answer a challenge whose question is exactly the tool's escaped title and
// that body in its fence; the runner then accepts it and checks the final
// result, so a success counts only after acceptance. For each write with a
// successful approved case, it also probes a legacy request, a decline, a
// tampered state and a crossed answer on separately built packages, so the
// cases' fake sinks never see them; every probe must answer the matching
// literal. makePackage builds a fresh package for each endpoint. Both test
// profiles admit the same declared updates and soft deletes by name.
func CheckApprovedWrites(t *testing.T, makePackage func(testing.TB) mcpkit.Package, cases []ApprovedCase) {
	t.Helper()
	for _, err := range runApproved(t, makePackage, cases) {
		t.Error(err)
	}
}

// approvalPolicy is the runner's test policy.
func approvalPolicy() *mcpkit.Approval {
	return &mcpkit.Approval{Audience: "packagetest", Epoch: "1", Question: ApprovalQuestion,
		Keys:        []mcpkit.ApprovalKey{{ID: "packagetest", Secret: []byte("packagetest approval key, never served")}},
		Principal:   func(context.Context) (string, error) { return "packagetest", nil },
		TrustClient: func(context.Context) error { return nil }}
}

func approvalSummaries() []mcpkit.Summary {
	return []mcpkit.Summary{{Class: mcpkit.ErrApprovalUnavailable, Text: ApprovalUnavailableText},
		{Class: mcpkit.ErrApprovalDeclined, Text: ApprovalDeclinedText}, {Class: mcpkit.ErrApprovalInvalid, Text: ApprovalInvalidText}}
}

// approvedServer is the runner's server: fresh packages on a default and an
// M365 endpoint with the test policy, and the catalog each admitted.
type approvedServer struct {
	client   *http.Client
	routes   []mcpkit.Route
	catalogs [][]string
}

// serveApproved builds an approvedServer.
func serveApproved(t testing.TB, makePackage func(testing.TB) mcpkit.Package) (*approvedServer, error) {
	var catalogs [][]string
	host := mcpkit.HostPolicy{AllowWrites: true, Failures: approvalSummaries(), Admit: func(_ mcpkit.PackageInfo, infos []mcpkit.ToolInfo) error {
		var tools []string
		for _, info := range infos {
			tools = append(tools, info.Name)
		}
		catalogs = append(catalogs, tools)
		return nil
	}}
	b := mcpkit.New(mcpkit.Options{EventID: func(context.Context, mcpkit.Start) (string, error) { return EventID, nil }})
	rule, err := mcpkit.UntrustedDataRule(mcpkit.English, "a package test result", "", "")
	if err != nil {
		return nil, err
	}
	var routes []mcpkit.Route
	for _, pr := range [...]struct {
		name    string
		profile mcpkit.Profile
	}{{"default", mcpkit.ProfileDefault}, {"m365", mcpkit.ProfileM365}} {
		p := makePackage(t)
		// Pin both profiles to the first package's effects. Registration
		// rejects a factory that changes an effect under the same name.
		if pr.profile == mcpkit.ProfileDefault {
			host.AllowedChanges = make(map[string]mcpkit.WriteEffect)
			for _, tool := range p.Tools {
				if name, effect := tool.Change(); effect != mcpkit.Additive {
					host.AllowedChanges[name] = effect
				}
			}
		}
		ep, err := b.Endpoint(pr.name, mcpkit.EndpointOptions{Implementation: mcp.Implementation{Name: "packagetest", Version: "0"},
			Access: mcpkit.Protected(passThrough, "package test: every request is admitted"), Instructions: rule, Profile: pr.profile,
			Writes: &mcpkit.WritePolicy{Authorize: allow, Approval: approvalPolicy(), AllowedChanges: host.AllowedChanges}})
		if err == nil {
			err = ep.AddPackage(p, host)
		}
		if err != nil {
			return nil, err
		}
		routes = append(routes, mcpkit.Route{Path: "/" + pr.name, Endpoint: ep})
	}
	h, err := b.Handler(mcpkit.HTTPOptions{Routes: routes, BodyBytes: bodyBytes, WriteDeadline: time.Minute,
		Limiter: httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute), Subject: subjectKey})
	if err != nil {
		return nil, err
	}
	return &approvedServer{client: &http.Client{Transport: inMemory{h}}, routes: routes, catalogs: catalogs}, nil
}

func runApproved(t testing.TB, makePackage func(testing.TB) mcpkit.Package, cases []ApprovedCase) []error {
	ctx := t.Context()
	srv, err := serveApproved(t, makePackage)
	if err != nil {
		return []error{err}
	}
	client, routes := srv.client, srv.routes
	tools, err := sameCatalog(srv.catalogs, "default", "m365")
	if err != nil {
		return []error{err}
	}
	plain := make([]Case, 0, len(cases))
	for _, c := range cases {
		plain = append(plain, c.Case)
	}
	if errs := coverage(tools, plain); errs != nil {
		return errs
	}
	schemas, err := published(ctx, client, routes[0].Path)
	if err != nil {
		return []error{err}
	}
	titles, err := publishedTitles(ctx, client, routes[0].Path)
	if err != nil {
		return []error{err}
	}
	var errs []error
	checks := map[string]func([]byte) error{}
	for _, tool := range tools {
		if checks[tool], err = resultCheck(schemas[tool]); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", tool, err))
		}
	}
	if errs != nil {
		return errs
	}
	r := &rounds{ctx: ctx, client: client}
	for _, c := range cases {
		for _, route := range routes {
			if err := r.approvedCase(route.Path, titles[c.Tool], c, checks[c.Tool], t); err != nil {
				errs = append(errs, fmt.Errorf("%s on %s: %w", c.Tool, route.Path[1:], err))
			}
		}
	}
	return append(errs, probes(t, makePackage, cases)...)
}

// rounds sends 2026-07-28 tool calls with distinct JSON-RPC IDs.
type rounds struct {
	ctx    context.Context
	client *http.Client
	id     int
}

// call sends one tools/call; modern adds the 2026-07-28 metadata and
// headers that declare form elicitation.
func (r *rounds) call(path string, c Case, modern bool, state string, responses any) (json.RawMessage, error) {
	r.id++
	params := map[string]any{"name": c.Tool}
	if c.Arguments != nil {
		params["arguments"] = c.Arguments
	}
	if state != "" {
		params["requestState"] = state
	}
	if responses != nil {
		params["inputResponses"] = responses
	}
	header := http.Header{}
	if modern {
		params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28",
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}},
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "packagetest", "version": "0"}}
		header.Set("Mcp-Protocol-Version", "2026-07-28")
		header.Set("Mcp-Method", "tools/call")
		header.Set("Mcp-Name", c.Tool)
	}
	return rpcWith(r.ctx, r.client, path, r.id, "tools/call", params, header)
}

func (r *rounds) approvedCase(path, title string, c ApprovedCase, check func([]byte) error, t testing.TB) error {
	raw, err := r.call(path, c.Case, true, "", nil)
	if err != nil {
		return err
	}
	if c.WantReviewBody == "" {
		if _, ok := challengeOf(raw); ok {
			return errors.New("the call asked for approval; set WantReviewBody")
		}
	} else {
		ch, ok := challengeOf(raw)
		if !ok {
			return fmt.Errorf("no approval challenge: %s", raw)
		}
		if want := approvalMessage(title, c.WantReviewBody); ch.message != want {
			return fmt.Errorf("the question is %q, want %q", ch.message, want)
		}
		var got any
		_ = json.Unmarshal(ch.schema, &got)
		// The expected form, built as a value: the question is data, never spliced into JSON text.
		want := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"approve": map[string]any{"type": "boolean", "title": ApprovalQuestion, "default": false},
			},
			"required": []any{"approve"},
		}
		if !reflect.DeepEqual(got, want) || ch.mode != "form" {
			return fmt.Errorf("the form is %s %s", ch.mode, ch.schema)
		}
		if raw, err = r.call(path, c.Case, true, ch.state, accept(ch)); err != nil {
			return err
		}
	}
	if err := verify(raw, c.WantError, check); err != nil {
		return err
	}
	if c.Check != nil {
		var res mcp.CallToolResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return err
		}
		c.Check(t, &res)
	}
	return nil
}

// probes refuses a legacy request, a decline, a tampered state and a crossed
// answer for each write with a successful approved case, on packages built
// for the probes alone.
func probes(t testing.TB, makePackage func(testing.TB) mcpkit.Package, cases []ApprovedCase) []error {
	srv, err := serveApproved(t, makePackage)
	if err != nil {
		return []error{err}
	}
	routes := srv.routes
	r := &rounds{ctx: t.Context(), client: srv.client}
	var errs []error
	probed := map[string]bool{}
	for _, c := range cases {
		if c.WantReviewBody == "" || c.WantError || probed[c.Tool] {
			continue
		}
		probed[c.Tool] = true
		for _, route := range routes {
			fail := func(probe string, err error) {
				errs = append(errs, fmt.Errorf("%s on %s, %s probe: %w", c.Tool, route.Path[1:], probe, err))
			}
			raw, err := r.call(route.Path, c.Case, false, "", nil)
			if err == nil {
				err = literal(raw, ApprovalUnavailableText)
			}
			if err != nil {
				fail("legacy", err)
			}
			for _, probe := range []string{"decline", "tamper", "crossed"} {
				first, err := r.call(route.Path, c.Case, true, "", nil)
				ch, ok := challengeOf(first)
				if err != nil || !ok {
					fail(probe, fmt.Errorf("no challenge: %w %s", err, first))
					continue
				}
				state, responses, want := ch.state, accept(ch), ApprovalInvalidText
				switch probe {
				case "decline":
					responses, want = map[string]any{ch.id: map[string]any{"action": "decline"}}, ApprovalDeclinedText
				case "tamper":
					state = tamper(state)
				case "crossed":
					second, err := r.call(route.Path, c.Case, true, "", nil)
					other, ok := challengeOf(second)
					if err != nil || !ok {
						fail(probe, fmt.Errorf("no second challenge: %w %s", err, second))
						continue
					}
					state = other.state
				}
				raw, err := r.call(route.Path, c.Case, true, state, responses)
				if err == nil {
					err = literal(raw, want)
				}
				if err != nil {
					fail(probe, err)
				}
			}
		}
	}
	return errs
}

// tamper changes one character in the middle of a state.
func tamper(state string) string {
	b := []byte(state)
	i := len(b) >> 1
	if b[i] == 'A' {
		b[i] = 'B'
	} else {
		b[i] = 'A'
	}
	return string(b)
}

// literal requires raw to be the literal failure want, with the suffix.
func literal(raw json.RawMessage, want string) error {
	var res struct {
		Content []textItem `json:"content"`
		IsError bool       `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	if !res.IsError || len(res.Content) != 1 || res.Content[0].Text != want+"\n[event_id: "+EventID+"]" {
		return fmt.Errorf("answered %s, want the literal %q", raw, want)
	}
	return nil
}

// minFence is the shortest review-text fence.
const minFence = 3

type challenge struct {
	id, mode, message, state string
	schema                   json.RawMessage
}

// The wire shape of a challenge.
type (
	elicitation struct {
		Mode            string          `json:"mode"`
		Message         string          `json:"message"`
		RequestedSchema json.RawMessage `json:"requestedSchema"`
	}
	inputRequest struct {
		Method string      `json:"method"`
		Params elicitation `json:"params"`
	}
	controlResult struct {
		ResultType        string                  `json:"resultType"`
		RequestState      string                  `json:"requestState"`
		InputRequests     map[string]inputRequest `json:"inputRequests"`
		Content           []json.RawMessage       `json:"content"`
		StructuredContent json.RawMessage         `json:"structuredContent"`
	}
	titled struct {
		Name  string `json:"name"`
		Title string `json:"title"`
	}
)

// challengeOf parses an input-required result with one form elicitation and
// no content.
func challengeOf(raw json.RawMessage) (challenge, bool) {
	var res controlResult
	if json.Unmarshal(raw, &res) != nil || res.ResultType != "input_required" || len(res.InputRequests) != 1 ||
		len(res.Content) != 0 || len(res.StructuredContent) != 0 || res.RequestState == "" {
		return challenge{}, false
	}
	for id, ir := range res.InputRequests {
		if ir.Method != "elicitation/create" {
			return challenge{}, false
		}
		return challenge{id: id, mode: ir.Params.Mode, message: ir.Params.Message, state: res.RequestState, schema: ir.Params.RequestedSchema}, true
	}
	return challenge{}, false
}

func accept(ch challenge) map[string]any {
	return map[string]any{ch.id: map[string]any{"action": "accept", "content": map[string]any{"approve": true}}}
}

// approvalMessage is the question ADR 0005 specifies: the title with every
// ASCII punctuation character backslash-escaped, a blank line, and the body
// in a backtick fence one longer than its longest backtick run, at least
// three. It is written independently of the kit's own.
func approvalMessage(title, body string) string {
	var b strings.Builder
	for _, r := range title {
		if r < utf8.RuneSelf && (r >= '!' && r <= '/' || r >= ':' && r <= '@' || r >= '[' && r <= '`' || r >= '{' && r <= '~') {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	longest := 0
	for _, run := range strings.FieldsFunc(body, func(r rune) bool { return r != '`' }) {
		longest = max(longest, len(run))
	}
	fence := strings.Repeat("`", max(minFence, longest+1))
	return b.String() + "\n\n" + fence + "\n" + body + "\n" + fence
}

// publishedTitles returns every listed tool's title on path.
func publishedTitles(ctx context.Context, client *http.Client, path string) (map[string]string, error) {
	titles := map[string]string{}
	params := map[string]any{}
	for {
		var page struct {
			Tools      []titled `json:"tools"`
			NextCursor string   `json:"nextCursor"`
		}
		raw, err := rpc(ctx, client, path, "tools/list", params)
		if err == nil {
			err = json.Unmarshal(raw, &page)
		}
		if err != nil {
			return nil, err
		}
		for _, tool := range page.Tools {
			titles[tool.Name] = tool.Title
		}
		if page.NextCursor == "" {
			return titles, nil
		}
		params["cursor"] = page.NextCursor
	}
}
