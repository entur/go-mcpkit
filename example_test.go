package mcpkit_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/httpguard"
	"github.com/entur/go-mcpkit/output"
)

type echoIn struct {
	Text string `json:"text" jsonschema:"the text to echo"`
}

type echoOut struct {
	Text string `json:"text"`
}

// addEcho registers a read-only tool that echoes its input.
func addEcho(ep *mcpkit.Endpoint) error {
	return mcpkit.AddReadTool(ep, mcpkit.ReadTool[echoIn, echoOut]{
		Tool:     &mcp.Tool{Name: "echo", Title: "Echo", Description: "Echoes the text."},
		Output:   output.Policy{MaxEnvelopeBytes: 4 * output.KiB, MaxStringBytes: 512},
		Failures: mcpkit.Failures{Fallback: "The lookup failed."},
		Handle: func(_ context.Context, _ *mcp.CallToolRequest, in echoIn) (echoOut, error) {
			return echoOut(in), nil
		},
	})
}

func newEndpoint(b *mcpkit.Builder, name string, access mcpkit.Access, profile mcpkit.Profile) *mcpkit.Endpoint {
	instructions, err := mcpkit.UntrustedDataRule(mcpkit.English, "an echo result", "", "Use echo to repeat text.")
	if err != nil {
		log.Fatal(err)
	}
	ep, err := b.Endpoint(name, mcpkit.EndpointOptions{
		Implementation: mcp.Implementation{Name: name, Version: "0.1.0"},
		Access:         access,
		Instructions:   instructions,
		Profile:        profile,
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := addEcho(ep); err != nil {
		log.Fatal(err)
	}
	return ep
}

// call posts one tools/call to the handler's path and returns the response body.
func call(h http.Handler, path, token string) string {
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out, _ := io.ReadAll(rec.Result().Body)
	return fmt.Sprintf("%d %s", rec.Code, strings.TrimSpace(string(out)))
}

// A local server for a user's own MCP client: one endpoint, one tool, stdio.
// It is not run as a test because RunStdio reads standard input.
func Example_minimalStdio() {
	ep := newEndpoint(mcpkit.New(mcpkit.Options{}), "echo", mcpkit.LocalProcess("started by the user's own MCP client"), mcpkit.ProfileDefault)
	if err := ep.RunStdio(context.Background()); err != nil {
		log.Fatal(err)
	}
}

// A Protected endpoint states its own authentication: a wrapper the kit runs
// after the body cap and before the subject limiter. This one is a toy.
func Example_protectedHTTP() {
	type subjectKey struct{}
	bearer := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), subjectKey{}, "alice")))
		})
	}
	b := mcpkit.New(mcpkit.Options{})
	ep := newEndpoint(b, "echo", mcpkit.Protected(bearer, "holders of the demo token"), mcpkit.ProfileDefault)
	h, err := b.Handler(mcpkit.HTTPOptions{
		Routes:  []mcpkit.Route{{Path: "/mcp", Endpoint: ep}},
		Limiter: httpguard.NewSubjectLimiter(rate.Every(time.Second), 10, time.Minute),
		Subject: func(ctx context.Context) (string, bool) {
			s, ok := ctx.Value(subjectKey{}).(string)
			return s, ok
		},
		BodyBytes:     64 * output.KiB,
		WriteDeadline: time.Minute,
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(call(h, "/mcp", ""))
	fmt.Println(strings.Contains(call(h, "/mcp", "secret"), `\"untrusted_data\":{\"text\":\"hi\"}`))
	// Output:
	// 401 unauthorized
	// true
}

// One builder serves several endpoints, each with its own posture and
// descriptor profile: here a public one and a Microsoft 365 Copilot one that
// publishes no output schema.
func Example_multipleEndpoints() {
	b := mcpkit.New(mcpkit.Options{})
	public := newEndpoint(b, "public", mcpkit.PublicReadOnly("open timetable data"), mcpkit.ProfileDefault)
	m365 := newEndpoint(b, "m365", mcpkit.PublicReadOnly("open timetable data"), mcpkit.ProfileM365)
	h, err := b.Handler(mcpkit.HTTPOptions{
		Routes:        []mcpkit.Route{{Path: "/mcp", Endpoint: public}, {Path: "/m365/mcp", Endpoint: m365}},
		BodyBytes:     64 * output.KiB,
		WriteDeadline: time.Minute,
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, p := range b.Posture() {
		fmt.Println(p.Name, p.Kind)
	}
	fmt.Println(strings.HasPrefix(call(h, "/mcp", ""), "200 "), strings.HasPrefix(call(h, "/m365/mcp", ""), "200 "))
	// Output:
	// public public-read-only
	// m365 public-read-only
	// true true
}

// stopNames is a dependency the host builds and a module's tools read.
type stopNames map[string]string

type stopIn struct {
	ID string `json:"id" jsonschema:"the stop id"`
}

type stopOut struct {
	Name string `json:"name"`
}

var errNoStop = errors.New("no such stop")

// stopTools is a module's factory. It declares its tools and owner, and
// never receives an endpoint, a builder or host configuration.
func stopTools(names stopNames) mcpkit.Package {
	return mcpkit.Package{Name: "stops", Owner: mcpkit.Owner{Team: "Stops", Contact: "stops@example.com"}, Tools: []mcpkit.Tool{
		mcpkit.Read(mcpkit.ReadTool[stopIn, stopOut]{
			Tool:     &mcp.Tool{Name: "stop_name", Title: "Stop name", Description: "Names a public-transport stop by its id."},
			Output:   output.Policy{MaxEnvelopeBytes: 4 * output.KiB, MaxStringBytes: 512},
			Failures: mcpkit.Failures{Fallback: "The lookup failed.", Ordered: []mcpkit.Summary{{Class: errNoStop, Text: "No such stop."}}},
			Handle: func(_ context.Context, _ *mcp.CallToolRequest, in stopIn) (stopOut, error) {
				name, ok := names[in.ID]
				if !ok {
					return stopOut{}, errNoStop
				}
				return stopOut{Name: name}, nil
			},
		}).WithShortDescription("Names a stop."),
	}}
}

// callTool posts one tools/call and returns its result's text.
func callTool(h http.Handler, tool, args string) string { return callToolAs(h, "", tool, args) }

// callToolAs is callTool with a bearer token, when token is not empty.
func callToolAs(h http.Handler, token, tool, args string) string {
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp struct {
		Result struct{ Content []struct{ Text string } }
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil || len(resp.Result.Content) != 1 {
		return fmt.Sprint(rec.Code, err)
	}
	return resp.Result.Content[0].Text
}

// A host admits a module's tool package on its endpoint: it builds the
// module's dependencies, issues each call's correlation token, reviews the
// tools before any registers, and owns refusals and failure wording.
func Example_toolPackage() {
	b := mcpkit.New(mcpkit.Options{EventID: func(context.Context, mcpkit.Start) (string, error) { return "evt-1", nil }})
	ep := newEndpoint(b, "stops", mcpkit.PublicReadOnly("open stop data"), mcpkit.ProfileDefault)
	err := ep.AddPackage(stopTools(stopNames{"1": "Central"}), mcpkit.HostPolicy{
		Admit: func(p mcpkit.PackageInfo, tools []mcpkit.ToolInfo) error {
			for _, t := range tools {
				if t.Output.MaxEnvelopeBytes > 8*output.KiB {
					return fmt.Errorf("%s: output budget too large", t.Name)
				}
				fmt.Println("admitting", t.Name, "from", p.Owner.Team)
			}
			return nil
		},
		Authorize: func(context.Context, string) error { return nil },
		Failures:  []mcpkit.Summary{{Class: output.ErrInvalidArgument, Text: "Give a stop id."}},
	})
	if err != nil {
		log.Fatal(err)
	}
	h, err := b.Handler(mcpkit.HTTPOptions{Routes: []mcpkit.Route{{Path: "/mcp", Endpoint: ep}}, BodyBytes: 64 * output.KiB, WriteDeadline: time.Minute})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(callTool(h, "stop_name", `{"id":"1"}`))
	fmt.Println(callTool(h, "stop_name", `{"id":"2"}`))
	fmt.Println(callTool(h, "stop_name", `{}`))
	// Output:
	// admitting stop_name from Stops
	// {"schema_version":2,"event_id":"evt-1","untrusted_data":{"name":"Central"}}
	// No such stop.
	// [event_id: evt-1]
	// Give a stop id.
	// [event_id: evt-1]
}

type proposalIn struct {
	Text string `json:"text" jsonschema:"the proposed change, in the user's words"`
}

type proposalOut struct {
	Status string `json:"status"`
}

// proposalTools is a module's factory for a package with one additive write:
// it adds a proposal to a review queue the host built. Its failure texts hold
// for an unknown outcome, since a failed write may still have been saved.
func proposalTools(queue *[]string) mcpkit.Package {
	return mcpkit.Package{Name: "proposals", Owner: mcpkit.Owner{Team: "Proposals", Contact: "proposals@example.com"}, Tools: []mcpkit.Tool{
		mcpkit.Write(mcpkit.WriteTool[proposalIn, proposalOut]{
			Tool:     &mcp.Tool{Name: "propose", Title: "Propose a change", Description: "Adds a proposal to the review queue.", Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false)}},
			Output:   output.Policy{MaxEnvelopeBytes: 1 * output.KiB, MaxStringBytes: 64},
			Failures: mcpkit.Failures{Fallback: "The proposal may or may not have been saved; check the queue before proposing it again."},
			Handle: func(_ context.Context, _ *mcp.CallToolRequest, in proposalIn) (proposalOut, error) {
				*queue = append(*queue, in.Text)
				return proposalOut{Status: "received"}, nil
			},
		}),
	}}
}

// A host serves a module's additive write on purpose, twice: on a Protected
// endpoint with a write policy, and for the package with AllowWrites. The
// toy authentication says who calls; the write policy decides who may write.
func Example_writeTool() {
	type callerKey struct{}
	bearer := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			caller, ok := map[string]string{"Bearer editor": "editor", "Bearer viewer": "viewer"}[r.Header.Get("Authorization")]
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, caller)))
		})
	}
	errNotEditor := errors.New("not an editor")
	rule, err := mcpkit.UntrustedDataRule(mcpkit.English, "a proposal receipt", "", "Use propose only for a change the user asked to submit.")
	if err != nil {
		log.Fatal(err)
	}
	b := mcpkit.New(mcpkit.Options{EventID: func(context.Context, mcpkit.Start) (string, error) { return "evt-1", nil }})
	ep, err := b.Endpoint("proposals", mcpkit.EndpointOptions{
		Implementation: mcp.Implementation{Name: "proposals", Version: "0.1.0"},
		Access:         mcpkit.Protected(bearer, "holders of a demo token"),
		Instructions:   rule,
		Writes: &mcpkit.WritePolicy{Authorize: func(ctx context.Context, _ string) error {
			if ctx.Value(callerKey{}) != "editor" {
				return errNotEditor
			}
			return nil
		}},
	})
	if err != nil {
		log.Fatal(err)
	}
	var queue []string
	err = ep.AddPackage(proposalTools(&queue), mcpkit.HostPolicy{
		AllowWrites: true,
		Admit: func(_ mcpkit.PackageInfo, tools []mcpkit.ToolInfo) error {
			for _, t := range tools {
				fmt.Println("admitting", t.Name, "read-only:", t.ReadOnly, "idempotent:", t.Idempotent, "open world:", t.OpenWorld)
			}
			return nil
		},
		Failures: []mcpkit.Summary{{Class: errNotEditor, Text: "Only editors may propose changes."}},
	})
	if err != nil {
		log.Fatal(err)
	}
	h, err := b.Handler(mcpkit.HTTPOptions{
		Routes:  []mcpkit.Route{{Path: "/mcp", Endpoint: ep}},
		Limiter: httpguard.NewSubjectLimiter(rate.Every(time.Second), 10, time.Minute),
		Subject: func(ctx context.Context) (string, bool) {
			s, ok := ctx.Value(callerKey{}).(string)
			return s, ok
		},
		BodyBytes:     64 * output.KiB,
		WriteDeadline: time.Minute,
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(callToolAs(h, "viewer", "propose", `{"text":"Rename the harbour stop"}`))
	fmt.Println(callToolAs(h, "editor", "propose", `{"text":"Rename the harbour stop"}`))
	fmt.Println(queue)
	// Output:
	// admitting propose read-only: false idempotent: false open world: false
	// Only editors may propose changes.
	// [event_id: evt-1]
	// {"schema_version":2,"event_id":"evt-1","untrusted_data":{"status":"received"}}
	// [Rename the harbour stop]
}
