// Package packagetest checks a module's mcpkit.Package the way a host serves
// it: registered with AddPackage on a default and a ProfileM365 endpoint of
// one builder, with an issuer that gives every call EventID, and called
// through mcpkit's Handler over an in-memory transport, with no socket.
// Import it only from _test.go files.
package packagetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/mcpkittest"
)

// EventID is the token the runner's issuer gives every call.
const EventID = "packagetest"

// bodyBytes is the runner's request body cap.
const bodyBytes = 1 << 20

// Case is one call of a package tool, made on both endpoints.
type Case struct {
	Tool      string
	Arguments any
	// WantError is the result's isError: a literal failure, or a projected
	// payload that reports a tool error.
	WantError bool
	// Check, when set, asserts what the runner cannot, once per endpoint.
	Check func(testing.TB, *mcp.CallToolResult)
}

// Check registers p and runs cases. It requires a successful case for every
// tool and refuses cases for tools p does not declare. Every envelope result
// must validate, on both profiles, against the output schema the default
// endpoint published, with its text and structured content the same
// envelope and EventID at its root; every literal failure must be one text
// item, with no structured content, ending in the EventID suffix.
func Check(t *testing.T, p mcpkit.Package, cases []Case) {
	t.Helper()
	for _, err := range run(t, p, cases) {
		t.Error(err)
	}
}

func run(t testing.TB, p mcpkit.Package, cases []Case) []error {
	ctx := t.Context()
	profiles := [...]struct {
		name    string
		profile mcpkit.Profile
	}{{"default", mcpkit.ProfileDefault}, {"m365", mcpkit.ProfileM365}}
	var tools []string
	host := mcpkit.HostPolicy{Admit: func(_ mcpkit.PackageInfo, infos []mcpkit.ToolInfo) error {
		tools = tools[:0]
		for _, info := range infos {
			tools = append(tools, info.Name)
		}
		return nil
	}}
	b := mcpkit.New(mcpkit.Options{EventID: func(context.Context, mcpkit.Start) (string, error) { return EventID, nil }})
	rule, err := mcpkit.UntrustedDataRule(mcpkit.English, "a package test result", "", "")
	if err != nil {
		return []error{err}
	}
	var routes []mcpkit.Route
	for _, pr := range profiles {
		ep, err := b.Endpoint(pr.name, mcpkit.EndpointOptions{Implementation: mcp.Implementation{Name: "packagetest", Version: "0"},
			Access: mcpkit.PublicReadOnly("package test"), Instructions: rule, Profile: pr.profile})
		if err == nil {
			err = ep.AddPackage(p, host)
		}
		if err != nil {
			return []error{err}
		}
		routes = append(routes, mcpkit.Route{Path: "/" + pr.name, Endpoint: ep})
	}
	if errs := coverage(tools, cases); errs != nil {
		return errs
	}
	h, err := b.Handler(mcpkit.HTTPOptions{Routes: routes, BodyBytes: bodyBytes, WriteDeadline: time.Minute})
	if err != nil {
		return []error{err}
	}
	sessions := make([]*mcp.ClientSession, len(routes))
	defer func() {
		for _, s := range sessions {
			if s != nil {
				_ = s.Close()
			}
		}
	}()
	for i, r := range routes {
		tr := &mcp.StreamableClientTransport{Endpoint: "https://packagetest" + r.Path, HTTPClient: &http.Client{Transport: inMemory{h}}, DisableStandaloneSSE: true}
		if sessions[i], err = mcp.NewClient(&mcp.Implementation{Name: "packagetest", Version: "0"}, nil).Connect(ctx, tr, nil); err != nil {
			return []error{err}
		}
	}
	list, err := sessions[0].ListTools(ctx, nil)
	if err != nil {
		return []error{err}
	}
	checks := map[string]func([]byte) error{}
	for _, tool := range list.Tools {
		if checks[tool.Name], err = mcpkittest.ResultCheck(tool.OutputSchema); err != nil {
			return []error{fmt.Errorf("%s: published output schema: %w", tool.Name, err)}
		}
	}
	var errs []error
	for _, c := range cases {
		for i, cs := range sessions {
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: c.Tool, Arguments: c.Arguments})
			if err == nil {
				err = verify(res, c.WantError, checks[c.Tool])
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s on %s: %w", c.Tool, profiles[i].name, err))
				continue
			}
			if c.Check != nil {
				c.Check(t, res)
			}
		}
	}
	return errs
}

// coverage requires a successful case for every tool and no case for an
// unknown tool.
func coverage(tools []string, cases []Case) []error {
	var errs []error
	ok := map[string]bool{}
	for _, c := range cases {
		if !slices.Contains(tools, c.Tool) {
			errs = append(errs, fmt.Errorf("case for unknown tool %q", c.Tool))
		}
		ok[c.Tool] = ok[c.Tool] || !c.WantError
	}
	for _, tool := range tools {
		if !ok[tool] {
			errs = append(errs, fmt.Errorf("tool %q has no successful case", tool))
		}
	}
	return errs
}

// verify checks one result against the wire contract.
func verify(res *mcp.CallToolResult, wantError bool, check func([]byte) error) error {
	if res.IsError != wantError {
		return fmt.Errorf("isError = %t, want %t", res.IsError, wantError)
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if len(res.Content) != 1 || !ok {
		return errors.New("the result is not one text item")
	}
	if res.StructuredContent == nil {
		literal, ok := strings.CutSuffix(text.Text, "\n[event_id: "+EventID+"]")
		if !res.IsError || !ok || strings.TrimSpace(literal) == "" {
			return fmt.Errorf("%q is neither an envelope nor a literal failure with the event_id suffix", text.Text)
		}
		return nil
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return err
	}
	if err := check(structured); err != nil {
		return fmt.Errorf("the envelope does not validate against the published output schema: %w", err)
	}
	var fromText, fromStructured map[string]any
	if json.Unmarshal([]byte(text.Text), &fromText) != nil || json.Unmarshal(structured, &fromStructured) != nil || !reflect.DeepEqual(fromText, fromStructured) {
		return fmt.Errorf("the text %q is not the structured envelope", text.Text)
	}
	if fromText["event_id"] != EventID {
		return fmt.Errorf("event_id = %v, want %q", fromText["event_id"], EventID)
	}
	return nil
}

// inMemory serves requests with h directly, with no socket.
type inMemory struct{ h http.Handler }

func (m inMemory) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if r.Body == nil {
		r.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	m.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}
