package mcpkit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestSDKApprovalAssumptions pins the go-sdk v1.9.0 behaviour ADR 0005
// relies on, on a raw stateless JSON server, so a dependency bump that
// changes any of it fails here first.
func TestSDKApprovalAssumptions(t *testing.T) {
	type seen struct {
		version   string
		form      bool
		args      string
		state     string
		responses int
	}
	var mu sync.Mutex
	var calls []seen
	answer := func(req *mcp.CallToolRequest) *mcp.CallToolResult {
		return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"q": &mcp.ElicitParams{Message: "ok?",
			RequestedSchema: json.RawMessage(`{"type":"object","properties":{"approve":{"type":"boolean"}}}`)}}, RequestState: "s"}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "sdk", Version: "0"}, &mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}})
	server.AddTool(&mcp.Tool{Name: "ask", InputSchema: json.RawMessage(`{"type":"object"}`)}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		caps := req.ClientCapabilities()
		mu.Lock()
		calls = append(calls, seen{req.ProtocolVersion(), caps != nil && caps.Elicitation != nil, string(req.Params.Arguments), req.Params.RequestState, len(req.Params.InputResponses)})
		mu.Unlock()
		if req.Params.RequestState == "" {
			return answer(req), nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "always", InputSchema: json.RawMessage(`{"type":"object"}`)}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		mu.Lock()
		calls = append(calls, seen{state: req.Params.RequestState})
		mu.Unlock()
		return answer(req), nil
	})
	server.AddTool(&mcp.Tool{Name: "both", InputSchema: json.RawMessage(`{"type":"object"}`)}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res := answer(req)
		res.Content = []mcp.Content{&mcp.TextContent{Text: "x"}}
		return res, nil
	})
	// In memory, with no socket.
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, StreamKeepAlive: -1})
	hc := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
	const url = "http://sdk.invalid/"
	post := func(tool string, modern bool, extra string) string {
		params := `{"name":"` + tool + `","arguments":{"x":1}` + extra
		if modern {
			params += `,"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"elicitation":{"form":{}}}}`
		}
		req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if modern {
			req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
			req.Header.Set("Mcp-Method", "tools/call")
			req.Header.Set("Mcp-Name", tool)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	reset := func() []seen {
		mu.Lock()
		defer mu.Unlock()
		out := calls
		calls = nil
		return out
	}

	// The legacy bridge turns input requests into SDK error text on a
	// stateless transport: the reason the kit never returns them to a legacy
	// request. The accessors report the synthesized legacy version, without
	// capabilities.
	if got := post("ask", false, ""); !strings.Contains(got, `"code":-32603`) || !strings.Contains(got, "client does not support elicitation") {
		t.Errorf("legacy bridge: %s", got)
	}
	if c := reset(); len(c) != 1 || c[0].version != "2025-03-26" || c[0].form {
		t.Errorf("legacy accessors: %+v", c)
	}
	// A modern request: the accessors read the request's own _meta, and the
	// result is labelled input_required.
	if got := post("ask", true, ""); !strings.Contains(got, `"resultType":"input_required"`) {
		t.Errorf("modern: %s", got)
	}
	if c := reset(); len(c) != 1 || c[0].version != "2026-07-28" || !c[0].form {
		t.Errorf("modern accessors: %+v", c)
	}
	// Content beside input requests is a protocol error.
	if got := post("both", true, ""); !strings.Contains(got, `"code":-32603`) || !strings.Contains(got, "server bug") {
		t.Errorf("content and input requests: %s", got)
	}
	// An undecodable response entry fails before the handler.
	if got := post("ask", true, `,"requestState":"s","inputResponses":{"junk":{"x":1}}`); !strings.Contains(got, `"error"`) {
		t.Errorf("undecodable entry: %s", got)
	}
	if c := reset(); len(c) != 0 {
		t.Errorf("an undecodable entry reached the handler: %+v", c)
	}

	// The go-sdk client resends the same argument bytes with the state, and
	// caps an exchange at ten input-required invocations.
	client := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
		}})
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: hc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{"b": 2, "a": 1}}); err != nil {
		t.Fatal(err)
	}
	if c := reset(); len(c) != 2 || c[0].args != c[1].args || c[1].state != "s" || c[1].responses != 1 || !bytes.Equal([]byte(c[0].args), []byte(`{"a":1,"b":2}`)) {
		t.Errorf("auto-retry: %+v", c)
	}
	_, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "always", Arguments: map[string]any{}})
	if c := reset(); err == nil || !strings.Contains(err.Error(), "exceeded maximum retries (10)") || len(c) != 10 {
		t.Errorf("retry cap: %v after %d invocations", err, len(c))
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
