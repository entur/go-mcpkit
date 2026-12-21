package mcpkit

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/entur/go-mcpkit/httpguard"
)

func TestHandlerRefusals(t *testing.T) {
	b, other := New(Options{}), New(Options{})
	pass := func(h http.Handler) http.Handler { return h }
	ep := func(b *Builder, name string, access Access) *Endpoint {
		e, err := b.Endpoint(name, EndpointOptions{Implementation: mcp.Implementation{Name: name}, Access: access, Instructions: instructions(t)})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	protected, open, local := ep(b, "p", Protected(pass, "staff")), ep(b, "o", PublicReadOnly("open data")), ep(b, "l", LocalProcess("stdio"))
	foreign := ep(other, "f", PublicReadOnly("open data"))
	ok := HTTPOptions{Limiter: httpguard.NewSubjectLimiter(1, 1, time.Minute), Subject: func(context.Context) (string, bool) { return "", false },
		BodyBytes: 1, WriteDeadline: time.Second}
	for _, tc := range []struct {
		name   string
		routes []Route
		edit   func(*HTTPOptions)
		want   string
	}{
		{"no body cap", []Route{{Path: "/o", Endpoint: open}}, func(o *HTTPOptions) { o.BodyBytes = 0 }, "positive body cap"},
		{"no deadline", []Route{{Path: "/o", Endpoint: open}}, func(o *HTTPOptions) { o.WriteDeadline = -1 }, "write deadline"},
		{"no endpoint", []Route{{Path: "/o"}}, nil, "not from this builder"},
		{"foreign endpoint", []Route{{Path: "/f", Endpoint: foreign}}, nil, "not from this builder"},
		{"relative path", []Route{{Path: "mcp", Endpoint: open}}, nil, "clean absolute path"},
		{"trailing slash", []Route{{Path: "/mcp/", Endpoint: open}}, nil, "clean absolute path"},
		{"method pattern", []Route{{Path: "/mcp POST", Endpoint: open}}, nil, "clean absolute path"},
		{"wildcard", []Route{{Path: "/mcp/{x}", Endpoint: open}}, nil, "clean absolute path"},
		{"escaped path", []Route{{Path: "/mcp", Endpoint: open}, {Path: "/m%63p", Endpoint: protected}}, nil, "clean absolute path"},
		{"escaped metrics path", []Route{{Path: "/%6detrics", Endpoint: open}}, func(o *HTTPOptions) { o.Metrics = http.NotFoundHandler() }, "clean absolute path"},
		{"duplicate path", []Route{{Path: "/o", Endpoint: open}, {Path: "/o", Endpoint: protected}}, nil, "conflicts with"},
		{"application pattern", []Route{{Path: "/", Endpoint: open}}, func(o *HTTPOptions) { o.Mux = http.NewServeMux(); o.Mux.Handle("/", http.NotFoundHandler()) }, "conflicts with"},
		{"metrics path", []Route{{Path: "/metrics", Endpoint: open}}, func(o *HTTPOptions) { o.Metrics = http.NotFoundHandler() }, "conflicts with"},
		{"LocalProcess", []Route{{Path: "/l", Endpoint: local}}, nil, "LocalProcess"},
		{"no limiter", []Route{{Path: "/p", Endpoint: protected}}, func(o *HTTPOptions) { o.Limiter = nil }, "without a subject limiter"},
		{"no subject key", []Route{{Path: "/p", Endpoint: protected}}, func(o *HTTPOptions) { o.Subject = nil }, "without a subject limiter"},
	} {
		o := ok
		o.Routes = tc.routes
		if tc.edit != nil {
			tc.edit(&o)
		}
		if _, err := b.Handler(o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if r := echo(new(int)); b.sealed || other.sealed || AddReadTool(open, r) != nil {
		t.Error("a refused handler sealed its builder")
	}
}

// deadlineProbe records the write deadline the chain sets on it.
type deadlineProbe struct {
	http.ResponseWriter
	trace *[]string
}

func (p deadlineProbe) SetWriteDeadline(time.Time) error {
	*p.trace = append(*p.trace, "deadline")
	return nil
}

func (p deadlineProbe) Unwrap() http.ResponseWriter { return p.ResponseWriter }

// TestHandlerComposition drives every hook and guard with probes: the order
// of one admitted request, a shared limiter across Protected routes, an
// unlimited public route, panic recovery around everything, the application's
// own routes and loopback-only /metrics.
func TestHandlerComposition(t *testing.T) {
	var trace []string
	note := func(s string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				trace = append(trace, s)
				// The route and the request record are innermost: no hook or
				// guard sees them.
				if _, ok := routeFrom(r.Context()); ok {
					trace = append(trace, "route visible to "+s)
				}
				if r.Context().Value(requestRecordKey{}) != nil {
					trace = append(trace, "record visible to "+s)
				}
				if r.URL.Path == "/boom" {
					panic("boom")
				}
				next.ServeHTTP(w, r)
			})
		}
	}
	var uncapped io.ReadCloser
	before := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			trace, uncapped = append(trace, "before"), r.Body
			next.ServeHTTP(deadlineProbe{w, &trace}, r)
		})
	}
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != uncapped {
				trace = append(trace, "capped")
			}
			note("auth")(next).ServeHTTP(w, r)
		})
	}
	var requests []RequestSummary
	b := New(Options{Observer: Observer{Request: func(_ context.Context, s RequestSummary) { requests = append(requests, s) }}})
	var routes []Route
	for _, r := range []struct {
		path   string
		access Access
	}{{"/p", Protected(auth, "staff")}, {"/q", Protected(auth, "staff")}, {"/open", PublicReadOnly("open data")}} {
		ep, err := b.Endpoint(r.path, EndpointOptions{Implementation: mcp.Implementation{Name: r.path}, Access: r.access, Instructions: instructions(t)})
		if err != nil {
			t.Fatal(err)
		}
		routes = append(routes, Route{Path: r.path, Endpoint: ep, BeforeGuards: before, AfterLimit: note("after")})
	}
	app := http.NewServeMux()
	app.HandleFunc("/", func(http.ResponseWriter, *http.Request) { trace = append(trace, "app") })
	var panics, limited int
	opts := HTTPOptions{
		Mux:       app,
		BeforeMux: note("mux"),
		Routes:    routes,
		Metrics:   http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "metrics") }),
		Limiter:   httpguard.NewSubjectLimiter(rate.Every(time.Hour), 2, time.Minute),
		Subject: func(context.Context) (string, bool) {
			trace = append(trace, "limit")
			return "s", true
		},
		BodyBytes: 1 << 10, WriteDeadline: time.Minute,
		OnPanic:       func(*http.Request, any, []byte) { panics++ },
		OnRateLimited: func(*http.Request) { limited++ },
	}
	h, err := b.Handler(opts)
	if err != nil {
		t.Fatal(err)
	}
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`
	do := func(method, path, body, peer string) *httptest.ResponseRecorder {
		trace = nil
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.RemoteAddr = peer
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s %s: no security headers", method, path)
		}
		return rec
	}
	const peer = "203.0.113.5:1"
	for _, tc := range []struct {
		method, path, body, peer string
		status                   int
		trace                    string
	}{
		{"POST", "/p", initialize, peer, 200, "mux before deadline capped auth limit after"},
		{"POST", "/q", initialize, peer, 200, "mux before deadline capped auth limit after"},
		{"POST", "/p", initialize, peer, 429, "mux before deadline capped auth limit"}, // one bucket across routes
		{"POST", "/open", initialize, peer, 200, "mux before deadline after"},
		{"POST", "/open", strings.Repeat(" ", 1<<10) + initialize, peer, 413, "mux before deadline after"},
		{"GET", "/other", "", peer, 200, "mux app"},
		{"GET", "/boom", "", peer, 500, "mux"},
		{"GET", "/metrics", "", peer, 404, "mux"},
		{"GET", "/metrics", "", "127.0.0.1:1", 200, "mux"},
	} {
		rec := do(tc.method, tc.path, tc.body, tc.peer)
		if got := strings.Join(trace, " "); rec.Code != tc.status || got != tc.trace {
			t.Errorf("%s %s from %s: %d [%s], want %d [%s]", tc.method, tc.path, tc.peer, rec.Code, got, tc.status, tc.trace)
		}
	}
	if panics != 1 || limited != 1 {
		t.Errorf("panics %d, rate-limited %d; want 1 and 1", panics, limited)
	}
	// Only the three admitted initialize calls are reported, not the
	// rate-limited one or the body over the cap.
	if len(requests) != 3 || slices.ContainsFunc(requests, func(s RequestSummary) bool { return s.Method != "initialize" || s.Outcome != "result" }) {
		t.Errorf("requests %+v, want three initialize results", requests)
	}

	opts.Mux, opts.Routes, opts.MetricsPublic = nil, nil, "debugging"
	if h, err = b.Handler(opts); err != nil {
		t.Fatal(err)
	}
	if rec := do("GET", "/metrics", "", peer); rec.Code != 200 || rec.Body.String() != "metrics" || !slices.Equal(trace, []string{"mux"}) {
		t.Errorf("public /metrics: %d %q", rec.Code, rec.Body)
	}
}

// hookWriter is a hook's transparent writer wrapper; it marks each response
// written through it.
type hookWriter struct{ http.ResponseWriter }

func (w hookWriter) WriteHeader(code int) {
	w.Header().Set("X-Hook", "1")
	w.ResponseWriter.WriteHeader(code)
}

func (w hookWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// postTooLarge posts body with header to /mcp on a real HTTP/1.1 server
// running h, waits for the handler, and fails unless the answer is a 413 that
// closes the connection. It returns the answer's header.
func postTooLarge(t *testing.T, h http.Handler, body []byte, header http.Header) http.Header {
	t.Helper()
	srv := httptest.NewServer(h)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	srv.Close() // waits for the handler
	if resp.StatusCode != http.StatusRequestEntityTooLarge || resp.Proto != "HTTP/1.1" || !resp.Close {
		t.Errorf("%d bytes: %s %d, close %v", len(body), resp.Proto, resp.StatusCode, resp.Close)
	}
	return resp.Header
}

// TestOversizedBody: a body over the configured cap or go-sdk's transport
// limit answers 413 through every hook, is never dispatched and closes the
// HTTP/1.1 connection, whichever hook wraps the writer.
func TestOversizedBody(t *testing.T) {
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(hookWriter{w}, r) })
	}
	open := PublicReadOnly("open data")
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, hook := range []struct {
		name   string
		access Access
		set    func(*HTTPOptions)
	}{
		{"none", open, nil},
		{"BeforeMux", open, func(o *HTTPOptions) { o.BeforeMux = wrap }},
		{"BeforeGuards", open, func(o *HTTPOptions) { o.Routes[0].BeforeGuards = wrap }},
		{"BeforeMux+BeforeGuards", open, func(o *HTTPOptions) {
			o.BeforeMux = wrap
			o.Routes[0].BeforeGuards = wrap
		}},
		{"Protected", Protected(wrap, "staff"), nil},
		{"AfterLimit", open, func(o *HTTPOptions) { o.Routes[0].AfterLimit = wrap }},
	} {
		for _, limit := range []struct {
			name string
			cap  int64
			size int
		}{{"BodyBytes", 8 << 10, 8<<10 + 1}, {"go-sdk", 8 << 20, mcp.DefaultMaxRequestBodyBytes + 1}} {
			t.Run(hook.name+"/"+limit.name, func(t *testing.T) {
				t.Parallel() // each closed connection waits 500 ms in net/http
				var events int
				b := New(Options{Observer: Observer{Request: func(context.Context, RequestSummary) { events++ }}})
				ep, err := b.Endpoint("e", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: hook.access, Instructions: instructions(t)})
				if err != nil {
					t.Fatal(err)
				}
				opts := HTTPOptions{Routes: []Route{{Path: "/mcp", Endpoint: ep}}, Limiter: httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute),
					Subject: func(context.Context) (string, bool) { return "s", true }, BodyBytes: limit.cap, WriteDeadline: time.Minute}
				if hook.set != nil {
					hook.set(&opts)
				}
				h, err := b.Handler(opts)
				if err != nil {
					t.Fatal(err)
				}
				got := postTooLarge(t, h, []byte(strings.Repeat(" ", limit.size-len(call))+call), nil)
				if events != 0 || (got.Get("X-Hook") != "") != (hook.name != "none") {
					t.Errorf("%d events, X-Hook %q", events, got.Get("X-Hook"))
				}
			})
		}
	}
}

// TestHookReadsWholeBody: with BodyBytes above go-sdk's 4 MiB limit, a hook
// after authentication reads a body past that limit whole.
func TestHookReadsWholeBody(t *testing.T) {
	var n int64
	var readErr error
	read := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { n, readErr = io.Copy(io.Discard, r.Body) })
	}
	b := New(Options{})
	ep, err := b.Endpoint("e", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: PublicReadOnly("open data"), Instructions: instructions(t)})
	if err != nil {
		t.Fatal(err)
	}
	h, err := b.Handler(HTTPOptions{Routes: []Route{{Path: "/mcp", Endpoint: ep, AfterLimit: read}}, BodyBytes: 8 << 20, WriteDeadline: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(make([]byte, mcp.DefaultMaxRequestBodyBytes+1))))
	if n != mcp.DefaultMaxRequestBodyBytes+1 || readErr != nil {
		t.Errorf("the hook read %d bytes, %v; want %d", n, readErr, mcp.DefaultMaxRequestBodyBytes+1)
	}
}

// TestRequestObserver drives single calls through Handler and checks the one
// request event each gives, or that it gives none.
func TestRequestObserver(t *testing.T) {
	type hookKey struct{}
	type event struct {
		RequestSummary
		route string
		hook  any
	}
	var events []event
	b := New(Options{Observer: Observer{Request: func(ctx context.Context, s RequestSummary) {
		route, _ := routeFrom(ctx)
		events = append(events, event{s, route, ctx.Value(hookKey{})})
	}}})
	ep, err := b.Endpoint("ep", EndpointOptions{Implementation: mcp.Implementation{Name: "ep"}, Access: PublicReadOnly("open data"), Instructions: instructions(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := AddReadTool(ep, echo(new(int))); err != nil {
		t.Fatal(err)
	}
	if err := ep.UseCatalogFilter(CatalogFilter{Visible: func(context.Context, string) bool { return true }, CursorError: "c", IncompletePageError: "p"}); err != nil {
		t.Fatal(err)
	}
	refuse := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Refuse") != "" {
				http.Error(w, "refused", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), hookKey{}, "hook")))
		})
	}
	h, err := b.Handler(HTTPOptions{Routes: []Route{{Path: "/mcp", Endpoint: ep, AfterLimit: refuse}}, BodyBytes: 1 << 16, WriteDeadline: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body     string
		refused        bool
		method, result string // "" for no event
	}{
		{"tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, false, "tools/list", "result"},
		{"tool result", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"text":"a"}}}`, false, "tools/call", "result"},
		{"tool failure text", `{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"echo","arguments":{"text":"fail:gone"}}}`, false, "tools/call", "result"},
		{"unknown tool", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope","arguments":{}}}`, false, "tools/call", "-32602"},
		{"filter refuses a cursor", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"cursor":"c"}}`, false, "tools/list", "-32602"},
		{"params that do not decode", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":1}}`, false, "tools/call", "undispatched"},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"Tools/List"}`, false, "unknown", "undispatched"},
		{"notification", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, false, "", ""},
		{"malformed body", `{"jsonrpc":"2.0","id":1,`, false, "", ""},
		{"refused by a hook", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events = nil
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tc.refused {
				req.Header.Set("X-Refuse", "1")
			}
			h.ServeHTTP(httptest.NewRecorder(), req)
			if tc.method == "" {
				if len(events) != 0 {
					t.Errorf("events %+v, want none", events)
				}
				return
			}
			if len(events) != 1 {
				t.Fatalf("events %+v, want one", events)
			}
			e := events[0]
			if e.Endpoint != "ep" || e.Method != tc.method || e.Outcome != tc.result || e.Duration < 0 || e.route != "/mcp" || e.hook != "hook" {
				t.Errorf("event %+v, want ep %s %s from /mcp with the hook's value", e, tc.method, tc.result)
			}
		})
	}
}
