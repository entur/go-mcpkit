// Package packagetest checks a module's mcpkit.Package the way a host serves
// it: registered with AddPackage on a default and a ProfileM365 endpoint of
// one builder, with an issuer that gives every call EventID, and called
// through mcpkit's Handler over an in-memory transport, with no socket.
// Check serves a read-only package on public endpoints and refuses one that
// declares a write; CheckWrites serves a package with writes on protected
// endpoints that a host opted into writes; CheckApprovedWrites serves a
// package with approval-required writes (WriteTool.Prepare) on protected
// endpoints with a test approval policy, and drives the two rounds.
// Schema validation uses float64 numbers like JavaScript clients and does not
// distinguish integers beyond 2^53; the text and structured envelopes are
// compared separately, from the raw responses, without that rounding.
// Import it only from _test.go files.
package packagetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/httpguard"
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
	// Check, when set, asserts what the runner cannot, once per endpoint. It
	// receives the result as the SDK client decodes it: since go-sdk v1.9.0,
	// numbers in StructuredContent are json.Number, not float64 (the
	// MCPGODEBUG setting structuredcontentfloat64=1 restores float64 until
	// go-sdk v1.11.0). Assert on json.Number, or decode the structured
	// content into a typed value.
	Check func(testing.TB, *mcp.CallToolResult)
}

// Check registers p and runs cases. It requires a successful case for every
// tool and refuses cases for tools p does not declare. Every envelope result
// must validate, on both profiles, against the output schema the default
// endpoint published, with its text and structured content the same
// envelope and EventID at its root; every literal failure must be one text
// item, with no structured content, ending in the EventID suffix.
//
// Check is read-only: it refuses a package that declares a write, which
// CheckWrites tests instead.
func Check(t *testing.T, p mcpkit.Package, cases []Case) {
	t.Helper()
	for _, err := range run(t, func(testing.TB) mcpkit.Package { return p }, cases, false) {
		t.Error(err)
	}
}

// CheckWrites registers a package that declares writes and runs cases, with
// every check of Check. Its endpoints are Protected, behind a pass-through
// test authenticator and the subject limiter Handler requires, with an
// allow-all WritePolicy and HostPolicy.AllowWrites: it proves the package,
// not the host's authorization, which needs its own tests. makePackage
// builds a fresh package for each endpoint, so fake sinks are never shared
// between the two profiles; production persistence never belongs in it. A
// package with an approval-required write is refused: test it with
// CheckApprovedWrites.
func CheckWrites(t *testing.T, makePackage func(testing.TB) mcpkit.Package, cases []Case) {
	t.Helper()
	for _, err := range run(t, makePackage, cases, true) {
		t.Error(err)
	}
}

// errProbe ends the probe's registration after admission.
var errProbe = errors.New("probe")

// declaredWrites returns the writes p declares, read from what AddPackage
// admits on a throwaway endpoint that would serve them; nothing registers.
// A package that does not prepare is reported by the run itself.
func declaredWrites(p mcpkit.Package, rule mcpkit.Instructions) []string {
	b := mcpkit.New(mcpkit.Options{})
	ep, err := b.Endpoint("probe", mcpkit.EndpointOptions{Implementation: mcp.Implementation{Name: "packagetest", Version: "0"},
		Access: mcpkit.Protected(passThrough, "package test probe"), Instructions: rule, Writes: &mcpkit.WritePolicy{Authorize: allow}})
	if err != nil {
		return nil
	}
	var writes []string
	_ = ep.AddPackage(p, mcpkit.HostPolicy{AllowWrites: true, Admit: func(_ mcpkit.PackageInfo, infos []mcpkit.ToolInfo) error {
		for _, info := range infos {
			if !info.ReadOnly {
				writes = append(writes, info.Name)
			}
		}
		return errProbe
	}})
	return writes
}

// needsApproval refuses a package with an approval-required write, which
// only CheckApprovedWrites serves.
func needsApproval(p mcpkit.Package) error {
	if slices.ContainsFunc(p.Tools, mcpkit.Tool.RequiresApproval) {
		return fmt.Errorf("package %q declares an approval-required write (WriteTool.Prepare); test it with CheckApprovedWrites", p.Name)
	}
	return nil
}

// passThrough is the write runner's test authenticator: it admits every
// request, as the subject subjectKey names.
func passThrough(next http.Handler) http.Handler { return next }

func subjectKey(context.Context) (string, bool) { return "packagetest", true }

func allow(context.Context, string) error { return nil }

func run(t testing.TB, makePackage func(testing.TB) mcpkit.Package, cases []Case, writes bool) []error {
	ctx := t.Context()
	profiles := [...]struct {
		name    string
		profile mcpkit.Profile
	}{{"default", mcpkit.ProfileDefault}, {"m365", mcpkit.ProfileM365}}
	var catalogs [][]string // each endpoint's admitted tool names, in profile order
	host := mcpkit.HostPolicy{AllowWrites: writes, Admit: func(_ mcpkit.PackageInfo, infos []mcpkit.ToolInfo) error {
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
		return []error{err}
	}
	opts := mcpkit.EndpointOptions{Implementation: mcp.Implementation{Name: "packagetest", Version: "0"},
		Access: mcpkit.PublicReadOnly("package test"), Instructions: rule}
	httpOpts := mcpkit.HTTPOptions{BodyBytes: bodyBytes, WriteDeadline: time.Minute}
	if writes {
		opts.Access = mcpkit.Protected(passThrough, "package test: every request is admitted")
		opts.Writes = &mcpkit.WritePolicy{Authorize: allow}
		httpOpts.Limiter, httpOpts.Subject = httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute), subjectKey
	}
	if !writes {
		p := makePackage(t)
		if err := needsApproval(p); err != nil {
			return []error{err}
		}
		if w := declaredWrites(p, rule); w != nil {
			return []error{fmt.Errorf("package %q declares the writes %q; test it with CheckWrites", p.Name, w)}
		}
	}
	var routes []mcpkit.Route
	for _, pr := range profiles {
		opts.Profile = pr.profile
		ep, err := b.Endpoint(pr.name, opts)
		if err == nil {
			p := makePackage(t)
			if err = needsApproval(p); err == nil {
				err = ep.AddPackage(p, host)
			}
		}
		if err != nil {
			return []error{err}
		}
		routes = append(routes, mcpkit.Route{Path: "/" + pr.name, Endpoint: ep})
	}
	tools, err := sameCatalog(catalogs, profiles[0].name, profiles[1].name)
	if err != nil {
		return []error{err}
	}
	if errs := coverage(tools, cases); errs != nil {
		return errs
	}
	httpOpts.Routes = routes
	h, err := b.Handler(httpOpts)
	if err != nil {
		return []error{err}
	}
	client := &http.Client{Transport: inMemory{h}}
	schemas, err := published(ctx, client, routes[0].Path)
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
	for _, c := range cases {
		params := map[string]any{"name": c.Tool}
		if c.Arguments != nil {
			params["arguments"] = c.Arguments
		}
		for _, r := range routes {
			raw, err := rpc(ctx, client, r.Path, "tools/call", params)
			if err == nil {
				err = verify(raw, c.WantError, checks[c.Tool])
			}
			var res mcp.CallToolResult
			if err == nil && c.Check != nil {
				if err = json.Unmarshal(raw, &res); err == nil {
					c.Check(t, &res)
				}
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s on %s: %w", c.Tool, r.Path[1:], err))
			}
		}
	}
	return errs
}

// resultCheck validates results against a tool's published output schema.
func resultCheck(schema json.RawMessage) (func([]byte) error, error) {
	if schema == nil {
		return nil, errors.New("the default endpoint lists no output schema")
	}
	check, err := mcpkittest.ResultCheck(schema)
	if err != nil {
		return nil, fmt.Errorf("published output schema: %w", err)
	}
	return check, nil
}

// published returns the raw output schema of every tool path lists, over
// every page.
func published(ctx context.Context, client *http.Client, path string) (map[string]json.RawMessage, error) {
	schemas := map[string]json.RawMessage{}
	params := map[string]any{}
	for {
		var page struct {
			Tools      []listed `json:"tools"`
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
			schemas[tool.Name] = tool.OutputSchema
		}
		if page.NextCursor == "" {
			return schemas, nil
		}
		params["cursor"] = page.NextCursor
	}
}

// listed is a tools/list entry, its output schema as the server wrote it.
type listed struct {
	Name         string          `json:"name"`
	OutputSchema json.RawMessage `json:"outputSchema"`
}

type rpcError struct {
	Message string `json:"message"`
}

type textItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// rpc posts one JSON-RPC request to path and returns its result's raw bytes.
func rpc(ctx context.Context, client *http.Client, path, method string, params any) (json.RawMessage, error) {
	return rpcWith(ctx, client, path, 1, method, params, nil)
}

// rpcWith is rpc with a request ID and extra headers.
func rpcWith(ctx context.Context, client *http.Client, path string, id int, method string, params any, header http.Header) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://packagetest"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var msg struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		return nil, fmt.Errorf("%s: HTTP %d: %w", method, resp.StatusCode, err)
	}
	if msg.Error != nil {
		return nil, fmt.Errorf("%s: %s", method, msg.Error.Message)
	}
	return msg.Result, nil
}

// sameCatalog returns the one catalog both endpoints admitted, or an error
// when a package factory returned different tools for the two profiles:
// cases, coverage and schema checks apply to one catalog.
func sameCatalog(catalogs [][]string, first, second string) ([]string, error) {
	a, b := slices.Sorted(slices.Values(catalogs[0])), slices.Sorted(slices.Values(catalogs[1]))
	if !slices.Equal(a, b) {
		return nil, fmt.Errorf("the package admitted tools %q on %s but %q on %s; a package factory must return the same tools for every profile", a, first, b, second)
	}
	return catalogs[0], nil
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

// verify checks one raw tools/call result against the wire contract. The
// text and structured envelopes are compared with exact numbers.
func verify(raw json.RawMessage, wantError bool, check func([]byte) error) error {
	var res struct {
		Content           []textItem      `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	if res.IsError != wantError {
		return fmt.Errorf("isError = %t, want %t", res.IsError, wantError)
	}
	if len(res.Content) != 1 || res.Content[0].Type != "text" {
		return errors.New("the result is not one text item")
	}
	text := res.Content[0].Text
	if len(res.StructuredContent) == 0 || string(res.StructuredContent) == "null" {
		literal, ok := strings.CutSuffix(text, "\n[event_id: "+EventID+"]")
		if !res.IsError || !ok || strings.TrimSpace(literal) == "" {
			return fmt.Errorf("%q is neither an envelope nor a literal failure with the event_id suffix", text)
		}
		return nil
	}
	if err := check(res.StructuredContent); err != nil {
		return fmt.Errorf("the envelope does not validate against the published output schema: %w", err)
	}
	fromText, err := decode([]byte(text))
	fromStructured, err2 := decode(res.StructuredContent)
	if err != nil || err2 != nil || !reflect.DeepEqual(fromText, fromStructured) {
		return fmt.Errorf("the text %q is not the structured envelope", text)
	}
	if root, _ := fromText.(map[string]any); root["event_id"] != EventID {
		return fmt.Errorf("event_id = %v, want %q", root["event_id"], EventID)
	}
	return nil
}

// decode decodes exactly one JSON value, keeping numbers as json.Number.
func decode(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the JSON value")
	}
	return v, nil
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
