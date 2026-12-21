package mcpkit

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/entur/go-mcpkit/httpguard"
	"github.com/entur/go-mcpkit/mcpkittest"
	"github.com/entur/go-mcpkit/output"
)

// The values ADR 0007 fixes on the wire.
const (
	wantNotFound = `{"jsonrpc":"2.0","id":7,"error":{"code":-32602,"message":"Task not found"}}`
	wantInternal = `{"jsonrpc":"2.0","id":7,"error":{"code":-32603,"message":"Internal error"}}`
	wantMismatch = `{"jsonrpc":"2.0","id":7,"error":{"code":-32020,"message":"Header mismatch"}}`
	wantRequired = `{"requiredCapabilities":{"extensions":{"io.modelcontextprotocol/tasks":{}}}}`
	taskKeys     = "[_meta createdAt lastUpdatedAt pollIntervalMs resultType status taskId ttlMs]"
	stampLayout  = "2006-01-02T15:04:05.000Z"
)

type watchIn struct {
	Job string `json:"job"`
	Pad string `json:"pad,omitempty"`
}

// strictIn is a later input schema of the same tool: it requires region.
type strictIn struct {
	Job    string `json:"job"`
	Region string `json:"region"`
}

// watchNote breaks its published string schema when it is "bad".
type watchNote string

func (n watchNote) MarshalJSON() ([]byte, error) {
	if n == "bad" {
		return []byte("1"), nil
	}
	return json.Marshal(string(n))
}

type watchOut struct {
	Job     string    `json:"job"`
	Status  string    `json:"status"`
	Attempt string    `json:"attempt,omitempty"`
	Note    watchNote `json:"note,omitempty"`
	Many    []string  `json:"many,omitempty"`
}

// watchPending reports a running job pending, its attempt the selector.
func watchPending(o watchOut) (string, bool) {
	switch o.Status {
	case "pendpanic":
		panic("pending panic")
	case "running":
		return o.Attempt, true
	}
	return "", false
}

type taskPrincipalKey struct{}

// taskConfig varies one replica of the task server.
type taskConfig struct {
	audience string
	secret   byte
	endpoint string
	profile  Profile
	routes   []string
	strict   bool // the tool requires region
	plain    bool // watch has no task policy; spare does
	ttl      time.Duration
	issue    func(context.Context, Start) (string, error)
	body     int64                           // the body cap; 8 KiB when zero
	after    func(http.Handler) http.Handler // each route's AfterLimit hook
}

// seenRun is what one handler run saw.
type seenRun struct {
	id       any
	trace    string
	meta     any
	selector string
	poll     bool
}

type taskFixture struct {
	t     *testing.T
	h     http.Handler
	mu    sync.Mutex
	state map[string]string
	runs  []seenRun
	start []Start
	done  []Completion
	packs []PackFailure
	recs  []Recovery
	reqs  []string
}

// newTaskFixture serves one Protected endpoint whose watch tool reports the
// state the test sets for a job. X-Principal names the caller.
func newTaskFixture(t *testing.T, cfg taskConfig) *taskFixture {
	t.Helper()
	f := &taskFixture{t: t, state: map[string]string{}}
	note := func(add func()) { f.mu.Lock(); add(); f.mu.Unlock() }
	b := New(Options{EventID: cfg.issue, Observer: Observer{
		Started:    func(_ context.Context, s Start) { note(func() { f.start = append(f.start, s) }) },
		Completed:  func(_ context.Context, c Completion) { note(func() { f.done = append(f.done, c) }) },
		PackFailed: func(_ context.Context, p PackFailure) { note(func() { f.packs = append(f.packs, p) }) },
		Recovered:  func(_ context.Context, r Recovery) { note(func() { f.recs = append(f.recs, r) }) },
		Request: func(_ context.Context, s RequestSummary) {
			note(func() { f.reqs = append(f.reqs, s.Method+" "+s.Outcome) })
		},
	}})
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), taskPrincipalKey{}, r.Header.Get("X-Principal"))))
		})
	}
	keys := []TaskKey{{ID: "k1", Secret: bytes.Repeat([]byte{cmp.Or(cfg.secret, 1)}, 32)}}
	ep, err := b.Endpoint(or(cfg.endpoint, "tasks"), EndpointOptions{Implementation: mcp.Implementation{Name: "tasks", Version: "1"},
		Access: Protected(auth, "staff"), Instructions: instructions(t), Profile: cfg.profile,
		Tasks: &Tasks{Audience: or(cfg.audience, "test-audience"), Keys: keys, Principal: func(ctx context.Context) (string, error) {
			switch p, _ := ctx.Value(taskPrincipalKey{}).(string); p {
			case "panic":
				panic("principal panic")
			case "", "refused":
				return "", errDenied
			default:
				return "issuer|user|" + p, nil
			}
		}}})
	if err != nil {
		t.Fatal(err)
	}
	keys[0].Secret[0] ^= 0xff // the endpoint keeps its own copy
	task := &TaskPolicy[watchOut]{Pending: watchPending, PollInterval: 15 * time.Second, TTL: cmp.Or(cfg.ttl, time.Hour)}
	tool := func(name string) *mcp.Tool {
		return &mcp.Tool{Name: name, Title: "Watch", Description: "watches a job"}
	}
	fails := Failures{Fallback: failures.Fallback, Ordered: failures.Ordered}
	switch {
	case cfg.strict:
		err = AddReadTool(ep, ReadTool[strictIn, watchOut]{Tool: tool("watch"), Output: policy, Failures: fails, Task: task,
			Handle: func(ctx context.Context, req *mcp.CallToolRequest, in strictIn) (watchOut, error) {
				return f.handle(ctx, req, in.Job)
			}})
	case cfg.plain:
		err = errors.Join(
			AddReadTool(ep, ReadTool[watchIn, watchOut]{Tool: tool("watch"), Output: policy, Failures: fails, Handle: f.watch}),
			AddReadTool(ep, ReadTool[watchIn, watchOut]{Tool: tool("spare"), Output: policy, Failures: fails, Handle: f.watch, Task: task}))
	default:
		err = AddReadTool(ep, ReadTool[watchIn, watchOut]{Tool: tool("watch"), Output: policy, Failures: fails, Handle: f.watch, Task: task})
	}
	if err != nil {
		t.Fatal(err)
	}
	*task = TaskPolicy[watchOut]{} // the registration keeps its own copy
	var routes []Route
	for _, path := range or2(cfg.routes, []string{"/mcp"}) {
		routes = append(routes, Route{Path: path, Endpoint: ep, AfterLimit: cfg.after})
	}
	if f.h, err = b.Handler(HTTPOptions{Routes: routes, Limiter: httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute),
		Subject: func(context.Context) (string, bool) { return "s", true }, BodyBytes: cmp.Or(cfg.body, minTaskBody), WriteDeadline: time.Minute}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *taskFixture) watch(ctx context.Context, req *mcp.CallToolRequest, in watchIn) (watchOut, error) {
	return f.handle(ctx, req, in.Job)
}

func (f *taskFixture) handle(ctx context.Context, req *mcp.CallToolRequest, job string) (watchOut, error) {
	selector, poll := PollSelector(ctx)
	seen := seenRun{id: req.ID.Raw(), meta: req.Params.Meta["trace"], selector: selector, poll: poll}
	if req.Extra != nil {
		seen.trace = req.Extra.Header.Get("X-Trace")
	}
	f.mu.Lock()
	f.runs = append(f.runs, seen)
	state := f.state[job]
	f.mu.Unlock()
	o := watchOut{Job: job, Status: state, Attempt: "a1"}
	switch state {
	case "noobs":
		return watchOut{}, fmt.Errorf("upstream timeout: %w", ErrNoTaskObservation)
	case "gone":
		return watchOut{}, errGone
	case "panic":
		panic("run panic")
	case "rerun":
		o.Status, o.Attempt = "running", "a2"
	case "longsel":
		o.Status, o.Attempt = "running", strings.Repeat("s", maxSelectorBytes+1)
	case "large", "largedone":
		o.Status, o.Many = map[string]string{"large": "running", "largedone": "done"}[state], slices.Repeat([]string{strings.Repeat("x", 60)}, 20)
	case "baddone":
		o.Status, o.Note = "done", "bad"
	}
	return o, nil
}

// counts returns how many runs, starts and completions were seen so far.
func (f *taskFixture) counts() (runs, starts, done int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs), len(f.start), len(f.done)
}

func (f *taskFixture) lastDone() Completion {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.done) == 0 {
		f.t.Fatal("no completion")
	}
	return f.done[len(f.done)-1]
}

// rpcCall is one JSON-RPC call; its header entries replace the defaults (an
// empty list deletes one).
type rpcCall struct {
	path, principal, method string
	params                  map[string]any
	header                  http.Header
}

type taskReply struct {
	status int
	body   string
	result map[string]json.RawMessage
	err    *jsonrpc.Error
}

func (f *taskFixture) do(c rpcCall) taskReply {
	f.t.Helper()
	return serveRPC(f.t, f.h, c)
}

func serveRPC(t *testing.T, h http.Handler, c rpcCall) taskReply {
	t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "id": 7, "method": c.method}
	if c.params != nil {
		msg["params"] = c.params
	}
	req := httptest.NewRequest(http.MethodPost, or(c.path, "/mcp"), bytes.NewReader(mustJSON(msg)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Principal", or(c.principal, "alice"))
	if meta, _ := c.params["_meta"].(map[string]any); meta != nil {
		req.Header.Set("Mcp-Protocol-Version", meta[mcp.MetaKeyProtocolVersion].(string))
		req.Header.Set("Mcp-Method", c.method)
	}
	maps.Copy(req.Header, c.header)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	r := taskReply{status: rec.Code, body: strings.TrimSpace(rec.Body.String())}
	var res struct {
		Result map[string]json.RawMessage `json:"result"`
		Error  *jsonrpc.Error             `json:"error"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &res) == nil {
		r.result, r.err = res.Result, res.Error
	}
	return r
}

// withMeta returns params with a per-request _meta of version and client
// capabilities caps.
func withMeta(params map[string]any, version string, caps any) map[string]any {
	p := maps.Clone(params)
	if p == nil {
		p = map[string]any{}
	}
	p["_meta"] = map[string]any{mcp.MetaKeyProtocolVersion: version, mcp.MetaKeyClientCapabilities: caps,
		mcp.MetaKeyClientInfo: map[string]any{"name": "client", "version": "1"}}
	return p
}

// declaring is the client capabilities that declare the extension.
func declaring() map[string]any {
	return map[string]any{"extensions": map[string]any{taskExtension: map[string]any{}}}
}

// call is a declaring tools/call of watch for job.
func (f *taskFixture) call(job string) taskReply {
	f.t.Helper()
	return f.do(rpcCall{method: "tools/call", params: withMeta(map[string]any{"name": "watch", "arguments": map[string]any{"job": job}}, taskRevision, declaring()),
		header: http.Header{"Mcp-Name": {"watch"}}})
}

// task sends a declaring task method for id, with Mcp-Name set to id.
func (f *taskFixture) task(method, id string) taskReply {
	f.t.Helper()
	return f.do(taskCall(method, id))
}

func taskCall(method, id string) rpcCall {
	return rpcCall{method: method, params: withMeta(map[string]any{"taskId": id}, taskRevision, declaring()), header: http.Header{"Mcp-Name": {id}}}
}

func str(r taskReply, key string) string {
	var s string
	_ = json.Unmarshal(r.result[key], &s)
	return s
}

func resultKeys(m map[string]json.RawMessage) string { return fmt.Sprint(slices.Sorted(maps.Keys(m))) }

// created checks a task answer to a call and returns its taskId.
func (f *taskFixture) created(r taskReply) string {
	f.t.Helper()
	if r.status != http.StatusOK || resultKeys(r.result) != taskKeys || str(r, "resultType") != "task" || str(r, "status") != "working" ||
		!strings.HasPrefix(str(r, "taskId"), "t1.k1.") || str(r, "createdAt") != str(r, "lastUpdatedAt") {
		f.t.Fatalf("not a created task: %d %s", r.status, r.body)
	}
	return str(r, "taskId")
}

func TestTaskRegistrationRules(t *testing.T) {
	key := func(id string, fill byte) TaskKey { return TaskKey{ID: id, Secret: bytes.Repeat([]byte{fill}, 32)} }
	principal := func(context.Context) (string, error) { return "p", nil }
	pass := func(h http.Handler) http.Handler { return h }
	ok := Tasks{Audience: "aud", Keys: []TaskKey{key("k1", 1)}}
	for _, tc := range []struct {
		name   string
		access Access
		edit   func(*Tasks)
	}{
		{"LocalProcess", LocalProcess("stdio"), nil},
		{"Protected without Principal", Protected(pass, "staff"), nil},
		{"PublicReadOnly with Principal", PublicReadOnly("open"), func(t *Tasks) { t.Principal = principal }},
		{"blank audience", PublicReadOnly("open"), func(t *Tasks) { t.Audience = " " }},
		{"long audience", PublicReadOnly("open"), func(t *Tasks) { t.Audience = strings.Repeat("a", 257) }},
		{"no keys", PublicReadOnly("open"), func(t *Tasks) { t.Keys = nil }},
		{"five keys", PublicReadOnly("open"), func(t *Tasks) {
			t.Keys = []TaskKey{key("a", 1), key("b", 2), key("c", 3), key("d", 4), key("e", 5)}
		}},
		{"dotted key ID", PublicReadOnly("open"), func(t *Tasks) { t.Keys = []TaskKey{key("k.1", 1)} }},
		{"long key ID", PublicReadOnly("open"), func(t *Tasks) { t.Keys = []TaskKey{key(strings.Repeat("k", 33), 1)} }},
		{"short secret", PublicReadOnly("open"), func(t *Tasks) { t.Keys = []TaskKey{{ID: "k", Secret: make([]byte, 31)}} }},
		{"long secret", PublicReadOnly("open"), func(t *Tasks) { t.Keys = []TaskKey{{ID: "k", Secret: make([]byte, 65)}} }},
		{"repeated ID", PublicReadOnly("open"), func(t *Tasks) { t.Keys = []TaskKey{key("k", 1), key("k", 2)} }},
		{"repeated secret", PublicReadOnly("open"), func(t *Tasks) { t.Keys = []TaskKey{key("a", 1), key("b", 1)} }},
	} {
		tasks := ok
		if tc.edit != nil {
			tc.edit(&tasks)
		}
		if _, err := New(Options{}).Endpoint("e", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: tc.access,
			Instructions: instructions(t), Tasks: &tasks}); err == nil {
			t.Errorf("%s: endpoint accepted", tc.name)
		}
	}

	b := New(Options{})
	ep, err := b.Endpoint("e", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: PublicReadOnly("open"), Instructions: instructions(t), Tasks: &ok})
	if err != nil {
		t.Fatal(err)
	}
	bare, err := b.Endpoint("bare", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: PublicReadOnly("open"), Instructions: instructions(t)})
	if err != nil {
		t.Fatal(err)
	}
	tool := func(name string, p TaskPolicy[out]) ReadTool[in, out] {
		r := echo(new(int))
		r.Tool.Name, r.Task = name, &p
		return r
	}
	valid := TaskPolicy[out]{Pending: func(out) (string, bool) { return "", false }, PollInterval: time.Second, TTL: time.Minute}
	for _, tc := range []struct {
		name string
		ep   *Endpoint
		edit func(*TaskPolicy[out])
		tool string
	}{
		{"endpoint without Tasks", bare, nil, "t"},
		{"long name", ep, nil, strings.Repeat("n", 129)},
		{"no Pending", ep, func(p *TaskPolicy[out]) { p.Pending = nil }, "t"},
		{"no poll interval", ep, func(p *TaskPolicy[out]) { p.PollInterval = 0 }, "t"},
		{"fractional poll interval", ep, func(p *TaskPolicy[out]) { p.PollInterval = 1500 * time.Millisecond }, "t"},
		{"long poll interval", ep, func(p *TaskPolicy[out]) { p.PollInterval, p.TTL = 6*time.Minute, time.Hour }, "t"},
		{"short TTL", ep, func(p *TaskPolicy[out]) { p.TTL = 59 * time.Second }, "t"},
		{"long TTL", ep, func(p *TaskPolicy[out]) { p.TTL = 25 * time.Hour }, "t"},
		{"fractional TTL", ep, func(p *TaskPolicy[out]) { p.TTL = 90500 * time.Millisecond }, "t"},
		{"TTL below four polls", ep, func(p *TaskPolicy[out]) { p.PollInterval, p.TTL = time.Minute, 3*time.Minute }, "t"},
	} {
		p := valid
		if tc.edit != nil {
			tc.edit(&p)
		}
		if err := AddReadTool(tc.ep, tool(tc.tool, p)); err == nil {
			t.Errorf("%s: registered", tc.name)
		}
	}
	// The bounds themselves register, under another name each.
	if err := errors.Join(AddReadTool(ep, tool("min", valid)),
		AddReadTool(ep, tool("max", TaskPolicy[out]{Pending: valid.Pending, PollInterval: 5 * time.Minute, TTL: 24 * time.Hour})),
		AddReadTool(ep, tool(strings.Repeat("n", 128), valid))); err != nil {
		t.Fatal(err)
	}

	// A package that declares a task policy is refused before admission.
	admitted := false
	if err := ep.AddPackage(Package{Name: "pkg", Owner: Owner{Team: "team", Contact: "contact"}, Tools: []Tool{Read(tool("pkg_tool", valid))}},
		HostPolicy{Admit: func(PackageInfo, []ToolInfo) error { admitted = true; return nil }}); err == nil || admitted {
		t.Errorf("package with a task policy: err %v, admitted %v", err, admitted)
	}

	// A duplicate registration makes nothing eligible: with no task tool,
	// the endpoint serves with any body cap.
	dup := New(Options{})
	dupEP, err := dup.Endpoint("dup", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: PublicReadOnly("open"), Instructions: instructions(t), Tasks: &ok})
	if err != nil {
		t.Fatal(err)
	}
	if err := AddReadTool(dupEP, echo(new(int))); err != nil {
		t.Fatal(err)
	}
	if err := AddReadTool(dupEP, tool("echo", valid)); err == nil {
		t.Error("a duplicate task registration committed")
	}
	if _, err := dup.Handler(HTTPOptions{Routes: []Route{{Path: "/mcp", Endpoint: dupEP}}, BodyBytes: 1, WriteDeadline: time.Minute}); err != nil {
		t.Errorf("a refused registration made a tool eligible: %v", err)
	}
}

// TestTaskLifecycle drives a task from creation to completion over HTTP and
// checks every answer's exact fields, the runs and the observations.
func TestTaskLifecycle(t *testing.T) {
	var reports []string
	defer mcpkittest.ValidateResults(func(tool string, _ error) { reports = append(reports, tool) })()
	var issued int
	f := newTaskFixture(t, taskConfig{issue: func(context.Context, Start) (string, error) {
		issued++
		return fmt.Sprintf("evt-%d", issued), nil
	}})
	f.state["j"] = "running"
	r := f.call("j")
	id := f.created(r)
	if string(r.result["ttlMs"]) != "3600000" || string(r.result["pollIntervalMs"]) != "15000" ||
		string(r.result["_meta"]) != `{"io.modelcontextprotocol/serverInfo":{"name":"tasks","version":"1"}}` || strings.Contains(r.body, "evt-") {
		t.Errorf("creation: %s", r.body)
	}
	createdAt := str(r, "createdAt")
	if _, err := time.Parse(stampLayout, createdAt); err != nil {
		t.Errorf("createdAt %q: %v", createdAt, err)
	}
	if d := f.lastDone(); d.Task != TaskCreated || d.EventID != "evt-1" || d.IsError || !d.HasOutput || d.OutputBytes == 0 {
		t.Errorf("creation completion %+v", d)
	}

	// A working poll: one run with the poll's own ID, extras and metadata,
	// the sealed selector, and no token in the answer.
	get := taskCall(methodTaskGet, id)
	get.params["_meta"].(map[string]any)["trace"] = "meta-1"
	get.header["X-Trace"] = []string{"trace-1"}
	r = f.do(get)
	if r.status != http.StatusOK || resultKeys(r.result) != taskKeys || str(r, "resultType") != "complete" || str(r, "status") != "working" ||
		str(r, "taskId") != id || str(r, "createdAt") != createdAt || string(r.result["ttlMs"]) != "3600000" || strings.Contains(r.body, "evt-") {
		t.Errorf("working poll: %s", r.body)
	}
	if runs, _, _ := f.counts(); runs != 2 || f.runs[1] != (seenRun{id: int64(7), trace: "trace-1", meta: "meta-1", selector: "a1", poll: true}) ||
		f.runs[0].poll {
		t.Errorf("runs %+v", f.runs)
	}
	if s := f.start[1]; !s.Poll || s.InputBytes != len(`{"job":"j"}`) || !s.HasInput || s.Continuation || f.start[0].Poll {
		t.Errorf("poll start %+v", s)
	}
	if d := f.lastDone(); d.Task != TaskWorking || d.EventID != "evt-2" {
		t.Errorf("working completion %+v", d)
	}

	// A completed poll inlines this run's packed result, with its own token.
	f.state["j"] = "done"
	r = f.task(methodTaskGet, id)
	var inline map[string]json.RawMessage
	_ = json.Unmarshal(r.result["result"], &inline)
	const envelope = `{"schema_version":2,"event_id":"evt-3","untrusted_data":{"attempt":"a1","job":"j","status":"done"}}`
	if str(r, "status") != "completed" || resultKeys(r.result) != "[_meta createdAt lastUpdatedAt pollIntervalMs result resultType status taskId ttlMs]" ||
		resultKeys(inline) != "[content structuredContent]" || string(inline["structuredContent"]) != envelope ||
		string(inline["content"]) != `[{"type":"text","text":`+string(mustJSON(envelope))+`}]` {
		t.Errorf("completed poll: %s", r.body)
	}
	if d := f.lastDone(); d.Task != TaskCompleted || d.EventID != "evt-3" || d.IsError {
		t.Errorf("completed completion %+v", d)
	}
	// A tool error is completed too, with the literal inline.
	f.state["j"] = "gone"
	r = f.task(methodTaskGet, id)
	if str(r, "status") != "completed" || string(r.result["result"]) != `{"content":[{"type":"text","text":"gone\n[event_id: evt-4]"}],"isError":true}` {
		t.Errorf("completed tool error: %s", r.body)
	}
	if d := f.lastDone(); d.Task != TaskCompleted || !d.IsError {
		t.Errorf("tool error completion %+v", d)
	}
	// The test hook checks a poll's result against the output schema.
	f.state["j"] = "baddone"
	if r = f.task(methodTaskGet, id); str(r, "status") != "completed" || fmt.Sprint(reports) != "[watch]" {
		t.Errorf("schema check on a poll: %s, reports %v", r.body, reports)
	}

	// Cancel and update run nothing.
	runs, starts, _ := f.counts()
	if r = f.task(methodTaskCancel, id); r.status != http.StatusOK || r.body != `{"jsonrpc":"2.0","id":7,"result":{"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"tasks","version":"1"}},"resultType":"complete"}}` {
		t.Errorf("cancel: %d %s", r.status, r.body)
	}
	if r = f.task(methodTaskUpdate, id); r.err == nil || r.err.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("update: %s", r.body)
	}
	if n, s, _ := f.counts(); n != runs || s != starts {
		t.Errorf("cancel or update ran the tool")
	}
	// One request event per call; a poll is never a second tools/call.
	want := []string{"tools/call result", "tasks/get result", "tasks/get result", "tasks/get result", "tasks/get result",
		"tasks/cancel result", "tasks/update -32602"}
	if !slices.Equal(f.reqs, want) {
		t.Errorf("request events %q, want %q", f.reqs, want)
	}
}

// TestTaskOrdinaryAnswers: a call gets a task only when everything holds.
func TestTaskOrdinaryAnswers(t *testing.T) {
	f := newTaskFixture(t, taskConfig{})
	f.state["j"] = "running"
	args := func(pad int) map[string]any {
		m := map[string]any{"job": "j"}
		if pad > 0 {
			m["pad"] = strings.Repeat("p", pad)
		}
		return m
	}
	params := func(a map[string]any) map[string]any { return map[string]any{"name": "watch", "arguments": a} }
	named := http.Header{"Mcp-Name": {"watch"}}
	// {"job":"j","pad":""} is 20 bytes.
	for _, tc := range []struct {
		name string
		c    rpcCall
		task bool
	}{
		{"declared", rpcCall{params: withMeta(params(args(0)), taskRevision, declaring()), header: named}, true},
		{"arguments of exactly 2 KiB", rpcCall{params: withMeta(params(args(2048-20)), taskRevision, declaring()), header: named}, true},
		{"arguments over 2 KiB", rpcCall{params: withMeta(params(args(2049-20)), taskRevision, declaring()), header: named}, false},
		{"no _meta", rpcCall{params: params(args(0))}, false},
		{"an earlier revision", rpcCall{params: withMeta(params(args(0)), "2025-11-25", declaring())}, false},
		{"no extension", rpcCall{params: withMeta(params(args(0)), taskRevision, map[string]any{}), header: named}, false},
		{"null extension", rpcCall{params: withMeta(params(args(0)), taskRevision, map[string]any{"extensions": map[string]any{taskExtension: nil}}), header: named}, false},
		{"string extension", rpcCall{params: withMeta(params(args(0)), taskRevision, map[string]any{"extensions": map[string]any{taskExtension: "yes"}}), header: named}, false},
		{"principal error", rpcCall{principal: "refused", params: withMeta(params(args(0)), taskRevision, declaring()), header: named}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.c.method = "tools/call"
			runs, _, _ := f.counts()
			r := f.do(tc.c)
			if n, _, _ := f.counts(); n != runs+1 {
				t.Fatalf("runs %d, want one more than %d", n, runs)
			}
			step := f.lastDone().Task
			if tc.task {
				f.created(r)
				if step != TaskCreated {
					t.Errorf("step %d", step)
				}
				return
			}
			if r.status != http.StatusOK || r.result["taskId"] != nil || !strings.Contains(string(r.result["structuredContent"]), `"status":"running"`) || step != TaskNone {
				t.Errorf("not the ordinary answer: %s, step %d", r.body, step)
			}
		})
	}
	// A later revision is the SDK's to refuse before dispatch: no run, no task.
	runs, _, _ := f.counts()
	r := f.do(rpcCall{method: "tools/call", params: withMeta(params(args(0)), "2027-01-01", declaring()), header: named})
	if n, _, _ := f.counts(); n != runs || r.err == nil || r.err.Code != mcp.CodeUnsupportedProtocolVersion {
		t.Errorf("later revision: %s", r.body)
	}
}

// TestTaskMethodOrder: the declaration, then taskId, then Mcp-Name, then the
// handle; none of them runs a tool.
func TestTaskMethodOrder(t *testing.T) {
	f := newTaskFixture(t, taskConfig{})
	f.state["j"] = "running"
	id := f.created(f.call("j"))
	runs, starts, _ := f.counts()
	for _, method := range []string{methodTaskGet, methodTaskCancel, methodTaskUpdate} {
		for _, tc := range []struct {
			name   string
			c      rpcCall
			code   int64
			status int
		}{
			{"undeclared", rpcCall{params: withMeta(map[string]any{"taskId": id}, taskRevision, map[string]any{}), header: http.Header{"Mcp-Name": {id}}},
				mcp.CodeMissingRequiredClientCapabilities, http.StatusBadRequest},
			{"legacy", rpcCall{params: map[string]any{"taskId": id}}, mcp.CodeMissingRequiredClientCapabilities, http.StatusOK},
			{"no params", rpcCall{}, mcp.CodeMissingRequiredClientCapabilities, http.StatusOK},
			{"undeclared, bad taskId", rpcCall{params: withMeta(map[string]any{"taskId": 5}, taskRevision, map[string]any{})},
				mcp.CodeMissingRequiredClientCapabilities, http.StatusBadRequest},
			{"no taskId", rpcCall{params: withMeta(nil, taskRevision, declaring()), header: http.Header{"Mcp-Name": {id}}}, jsonrpc.CodeInvalidParams, http.StatusBadRequest},
			{"null taskId", rpcCall{params: withMeta(map[string]any{"taskId": nil}, taskRevision, declaring())}, jsonrpc.CodeInvalidParams, http.StatusBadRequest},
			{"number taskId", rpcCall{params: withMeta(map[string]any{"taskId": 5}, taskRevision, declaring())}, jsonrpc.CodeInvalidParams, http.StatusBadRequest},
			{"no Mcp-Name", rpcCall{params: withMeta(map[string]any{"taskId": id}, taskRevision, declaring())}, mcp.CodeHeaderMismatch, http.StatusBadRequest},
			{"two Mcp-Name", rpcCall{params: withMeta(map[string]any{"taskId": id}, taskRevision, declaring()), header: http.Header{"Mcp-Name": {id, id}}},
				mcp.CodeHeaderMismatch, http.StatusBadRequest},
			{"other Mcp-Name", rpcCall{params: withMeta(map[string]any{"taskId": id}, taskRevision, declaring()), header: http.Header{"Mcp-Name": {id + "x"}}},
				mcp.CodeHeaderMismatch, http.StatusBadRequest},
			{"invalid encoded Mcp-Name", rpcCall{params: withMeta(map[string]any{"taskId": id}, taskRevision, declaring()), header: http.Header{"Mcp-Name": {"=?base64?!?="}}},
				mcp.CodeHeaderMismatch, http.StatusBadRequest},
			{"other encoded Mcp-Name", rpcCall{params: withMeta(map[string]any{"taskId": id}, taskRevision, declaring()),
				header: http.Header{"Mcp-Name": {"=?base64?" + base64.StdEncoding.EncodeToString([]byte(id+"x")) + "?="}}}, mcp.CodeHeaderMismatch, http.StatusBadRequest},
			{"Mcp-Name before the handle", rpcCall{params: withMeta(map[string]any{"taskId": "t1.k1.AAAA"}, taskRevision, declaring())},
				mcp.CodeHeaderMismatch, http.StatusBadRequest},
		} {
			tc.c.method = method
			r := f.do(tc.c)
			if r.err == nil || r.err.Code != tc.code || r.status != tc.status {
				t.Errorf("%s %s: %d %s, want %d with HTTP %d", method, tc.name, r.status, r.body, tc.code, tc.status)
				continue
			}
			switch tc.code {
			case mcp.CodeMissingRequiredClientCapabilities:
				if string(r.err.Data) != wantRequired {
					t.Errorf("%s %s: data %s", method, tc.name, r.err.Data)
				}
			case jsonrpc.CodeInvalidParams:
				if r.body != wantNotFound {
					t.Errorf("%s %s: %s", method, tc.name, r.body)
				}
			case mcp.CodeHeaderMismatch:
				if r.body != wantMismatch {
					t.Errorf("%s %s: %s", method, tc.name, r.body)
				}
			}
		}
	}
	if n, s, _ := f.counts(); n != runs || s != starts {
		t.Error("a refused task method ran the tool")
	}
	// Mcp-Name is compared after decoding an encoded value.
	get := taskCall(methodTaskGet, id)
	get.header["Mcp-Name"] = []string{"=?base64?" + base64.StdEncoding.EncodeToString([]byte(id)) + "?="}
	if r := f.do(get); r.status != http.StatusOK || str(r, "status") != "working" {
		t.Errorf("encoded Mcp-Name: %d %s", r.status, r.body)
	}
	for _, want := range []string{"tasks/get -32021", "tasks/cancel -32602", "tasks/update -32020"} {
		if !slices.Contains(f.reqs, want) {
			t.Errorf("no request event %q in %q", want, f.reqs)
		}
	}
}

// TestTaskHandleBinding: every handle that does not open under this
// endpoint's keys, binding, tools and clock answers the same bytes.
func TestTaskHandleBinding(t *testing.T) {
	var early, late string // handles issued 29 s and 31 s after the epoch
	synctest.Test(t, func(t *testing.T) {
		f := newTaskFixture(t, taskConfig{routes: []string{"/mcp", "/alt"}})
		f.state["j"] = "running"
		id := f.created(f.call("j"))
		prefix, body := id[:len("t1.k1.")], id[len("t1.k1."):]
		sealed, err := base64.RawURLEncoding.DecodeString(body)
		if err != nil || len(sealed)%3 == 0 {
			t.Fatalf("handle %q: %v, or no unused bits", id, err)
		}
		// The same bytes, with an unused low bit of the last character set.
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		loose := body[:len(body)-1] + string(alphabet[strings.IndexByte(alphabet, body[len(body)-1])^1])
		if same, _ := base64.RawURLEncoding.DecodeString(loose); !bytes.Equal(same, sealed) {
			t.Fatal("the loose encoding changed the bytes")
		}
		flipped := []byte(body)
		flipped[len(body)/2] = alphabet[(strings.IndexByte(alphabet, flipped[len(body)/2])+1)%len(alphabet)]

		replica := func(cfg taskConfig) *taskFixture {
			r := newTaskFixture(t, cfg)
			r.state["j"] = "running"
			return r
		}
		same := replica(taskConfig{})
		if r := same.task(methodTaskGet, id); str(r, "status") != "working" {
			t.Fatalf("a replica with the same configuration: %s", r.body)
		}
		cases := []struct {
			name string
			f    *taskFixture
			c    rpcCall
		}{
			{"another principal", f, rpcCall{principal: "bob"}},
			{"no principal", f, rpcCall{principal: "refused"}},
			{"another route", f, rpcCall{path: "/alt"}},
			{"another endpoint", replica(taskConfig{endpoint: "other"}), rpcCall{}},
			{"another audience", replica(taskConfig{audience: "other-audience"}), rpcCall{}},
			{"another profile", replica(taskConfig{profile: ProfileM365}), rpcCall{}},
			{"another key ring", replica(taskConfig{secret: 2}), rpcCall{}},
			{"an ineligible tool", replica(taskConfig{plain: true}), rpcCall{}},
			{"a shorter TTL", replica(taskConfig{ttl: 30 * time.Minute}), rpcCall{}},
			{"tampered", f, taskCall(methodTaskGet, prefix+string(flipped))},
			{"truncated", f, taskCall(methodTaskGet, id[:len(id)-1])},
			{"non-canonical", f, taskCall(methodTaskGet, prefix+loose)},
			{"padded", f, taskCall(methodTaskGet, id+"=")},
			{"unknown key", f, taskCall(methodTaskGet, "t1.k9."+body)},
			{"another version", f, taskCall(methodTaskGet, "t2.k1."+body)},
			{"oversized", f, taskCall(methodTaskGet, id+strings.Repeat("A", maxTaskID))},
		}
		for _, tc := range cases {
			c := tc.c
			if c.method == "" {
				p, h := c.path, c.principal
				c = taskCall(methodTaskGet, id)
				c.path, c.principal = p, h
			}
			if r := tc.f.do(c); r.body != wantNotFound || r.status != http.StatusBadRequest {
				t.Errorf("%s: %d %s", tc.name, r.status, r.body)
			}
		}

		// The handle lives exactly its TTL.
		time.Sleep(time.Hour - time.Millisecond)
		if r := f.task(methodTaskGet, id); str(r, "status") != "working" || str(r, "lastUpdatedAt") != time.Now().UTC().Format(stampLayout) {
			t.Errorf("before expiry: %s", r.body)
		}
		time.Sleep(time.Millisecond)
		if r := f.task(methodTaskGet, id); r.body != wantNotFound {
			t.Errorf("expired: %s", r.body)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		f := newTaskFixture(t, taskConfig{})
		f.state["j"] = "running"
		time.Sleep(29 * time.Second)
		early = f.created(f.call("j"))
		time.Sleep(2 * time.Second)
		late = f.created(f.call("j"))
	})
	// A replica whose clock is 29 s behind opens the first; 31 s, not the second.
	synctest.Test(t, func(t *testing.T) {
		f := newTaskFixture(t, taskConfig{})
		f.state["j"] = "running"
		// lastUpdatedAt is never before createdAt.
		if r := f.task(methodTaskGet, early); str(r, "status") != "working" || str(r, "lastUpdatedAt") != str(r, "createdAt") {
			t.Errorf("29 s ahead: %s", r.body)
		}
		if r := f.task(methodTaskGet, late); r.body != wantNotFound {
			t.Errorf("31 s ahead: %s", r.body)
		}
	})
}

// TestTaskWithoutOutcome: a poll without a tool outcome answers the fixed
// internal error with no status, and the run is unused.
func TestTaskWithoutOutcome(t *testing.T) {
	refuse := false
	f := newTaskFixture(t, taskConfig{issue: func(_ context.Context, s Start) (string, error) {
		if refuse && s.Poll {
			return "", errDenied
		}
		return "", nil
	}})
	f.state["j"] = "running"
	id := f.created(f.call("j"))
	strict := newTaskFixture(t, taskConfig{strict: true})
	for _, tc := range []struct {
		name, state string
		f           *taskFixture
		refuse      bool
		ran         int
		packs, recs int
	}{
		{"no observation", "noobs", f, false, 1, 0, 0},
		{"another selector", "rerun", f, false, 1, 0, 0},
		{"a final result that does not pack", "largedone", f, false, 1, 1, 0},
		{"a run panic", "panic", f, false, 1, 0, 1},
		{"a panic in Pending", "pendpanic", f, false, 1, 0, 1},
		{"refused issuance", "running", f, true, 0, 0, 0},
		{"sealed input that no longer validates", "running", strict, false, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refuse = tc.refuse
			tc.f.state["j"] = tc.state
			runs, starts, done := tc.f.counts()
			packs, recs := len(tc.f.packs), len(tc.f.recs)
			r := tc.f.task(methodTaskGet, id)
			if n, s, d := tc.f.counts(); r.body != wantInternal || s != starts+1 || d != done+1 || n != runs+tc.ran {
				t.Errorf("%s: %s; runs %d→%d, starts %d→%d, completions %d→%d", tc.state, r.body, runs, n, starts, s, done, d)
			}
			if d := tc.f.lastDone(); d.Task != TaskUnused || !d.HasOutput {
				t.Errorf("completion %+v", d)
			}
			if len(tc.f.packs)-packs != tc.packs || len(tc.f.recs)-recs != tc.recs {
				t.Errorf("pack failures %d, recoveries %d", len(tc.f.packs)-packs, len(tc.f.recs)-recs)
			}
			if tc.recs == 1 && tc.f.recs[len(tc.f.recs)-1].Tool != "watch" {
				t.Errorf("recovery %+v", tc.f.recs[len(tc.f.recs)-1])
			}
		})
	}
	refuse = false

	// A pending result that does not pack still answers working.
	f.state["j"] = "large"
	packs := len(f.packs)
	if r := f.task(methodTaskGet, id); str(r, "status") != "working" || len(f.packs) != packs+1 || f.lastDone().Task != TaskWorking {
		t.Errorf("pending pack failure on a poll: %s", r.body)
	}
	// A panic in Principal: no tool is known yet, none runs, and only
	// Recovered and Request fire.
	for _, method := range []string{methodTaskGet, methodTaskCancel, methodTaskUpdate} {
		runs, starts, done := f.counts()
		recs, reqs := len(f.recs), len(f.reqs)
		c := taskCall(method, id)
		c.principal = "panic"
		if r := f.do(c); r.body != wantInternal || len(f.recs) != recs+1 || f.recs[recs].Tool != "" || f.recs[recs].Value != "principal panic" {
			t.Errorf("Principal panic on %s: %s, %+v", method, r.body, f.recs[recs:])
		}
		if n, s, d := f.counts(); n != runs || s != starts || d != done || !slices.Equal(f.reqs[reqs:], []string{method + " -32603"}) {
			t.Errorf("Principal panic on %s: runs %d→%d, starts %d→%d, completions %d→%d, requests %q", method, runs, n, starts, s, done, d, f.reqs[reqs:])
		}
	}
}

// TestTaskCreation pins the creation answers that depend on the run.
func TestTaskCreation(t *testing.T) {
	f := newTaskFixture(t, taskConfig{})
	// A pending result that does not pack still creates the task.
	f.state["j"] = "large"
	f.created(f.call("j"))
	if len(f.packs) != 1 || !errors.Is(f.packs[0].Err, output.ErrResultTooLarge) || f.lastDone().Task != TaskCreated {
		t.Errorf("pending pack failure on creation: %+v", f.packs)
	}
	// A selector over 32 bytes, and a run panic, answer as without a policy.
	for state, want := range map[string]string{"longsel": `"status":"running"`, "panic": `"text":"failed"`} {
		f.state["j"] = state
		if r := f.call("j"); r.result["taskId"] != nil || !strings.Contains(r.body, want) || f.lastDone().Task != TaskNone {
			t.Errorf("%s: %s", state, r.body)
		}
	}
	// A panic in Pending or Principal answers the internal error and is
	// recovered once, with the tool's name.
	recs := len(f.recs)
	f.state["j"] = "pendpanic"
	if r := f.call("j"); r.body != wantInternal || f.lastDone().Task != TaskUnused || f.lastDone().IsError {
		t.Errorf("Pending panic on creation: %s", r.body)
	}
	runs, _, _ := f.counts()
	c := rpcCall{method: "tools/call", principal: "panic", params: withMeta(map[string]any{"name": "watch", "arguments": map[string]any{"job": "j"}}, taskRevision, declaring()),
		header: http.Header{"Mcp-Name": {"watch"}}}
	if r := f.do(c); r.body != wantInternal {
		t.Errorf("Principal panic on creation: %s", r.body)
	}
	if n, _, _ := f.counts(); n != runs || len(f.recs) != recs+2 || f.recs[recs].Value != "pending panic" || f.recs[recs+1].Value != "principal panic" ||
		f.recs[recs].Tool != "watch" || f.recs[recs+1].Tool != "watch" {
		t.Errorf("recoveries %+v", f.recs[recs:])
	}
}

// TestTaskCapability: only an HTTP route to an endpoint with a task tool
// discovers the extension and serves task methods; descriptors, initialize,
// other endpoints and stdio stay as they were.
func TestTaskCapability(t *testing.T) {
	b := New(Options{})
	tasks := &Tasks{Audience: "aud", Keys: []TaskKey{{ID: "k", Secret: bytes.Repeat([]byte{1}, 32)}}}
	var eps [2]*Endpoint
	for i, name := range []string{"tasks", "plain"} {
		ep, err := b.Endpoint(name, EndpointOptions{Implementation: mcp.Implementation{Name: "ep", Version: "1"}, Access: PublicReadOnly("open"),
			Instructions: instructions(t), Tasks: tasks})
		if err != nil {
			t.Fatal(err)
		}
		tool := ReadTool[watchIn, watchOut]{Tool: &mcp.Tool{Name: "watch", Title: "Watch"}, Output: policy, Failures: failures,
			Handle: func(context.Context, *mcp.CallToolRequest, watchIn) (watchOut, error) {
				return watchOut{Status: "running"}, nil
			}}
		if i == 0 {
			tool.Task = &TaskPolicy[watchOut]{Pending: watchPending, PollInterval: time.Second, TTL: time.Minute}
		}
		if err := AddReadTool(ep, tool); err != nil {
			t.Fatal(err)
		}
		eps[i] = ep
	}
	h, err := b.Handler(HTTPOptions{Routes: []Route{{Path: "/tasks", Endpoint: eps[0]}, {Path: "/plain", Endpoint: eps[1]}}, BodyBytes: minTaskBody, WriteDeadline: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	discover := func(path string) json.RawMessage {
		r := serveRPC(t, h, rpcCall{path: path, method: "server/discover", params: withMeta(nil, taskRevision, declaring())})
		return r.result["capabilities"]
	}
	if got := discover("/tasks"); !sameJSON(got, `{"extensions":{"io.modelcontextprotocol/tasks":{}},"tools":{}}`) {
		t.Errorf("discover on the task route: %s", got)
	}
	if got := discover("/plain"); !sameJSON(got, `{"tools":{}}`) {
		t.Errorf("discover on another endpoint: %s", got)
	}
	initialize := serveRPC(t, h, rpcCall{path: "/tasks", method: "initialize", params: map[string]any{"protocolVersion": "2025-11-25",
		"capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "c", "version": "1"}}})
	if got := initialize.result["capabilities"]; !sameJSON(got, `{"tools":{}}`) {
		t.Errorf("initialize: %s", got)
	}
	list := func(path string) string {
		return string(serveRPC(t, h, rpcCall{path: path, method: "tools/list", params: withMeta(nil, taskRevision, declaring())}).result["tools"])
	}
	if a, b := list("/tasks"), list("/plain"); a != b || a == "" {
		t.Errorf("descriptors differ:\n%s\n%s", a, b)
	}
	// Another endpoint has no task methods: the SDK refuses before dispatch.
	if r := serveRPC(t, h, rpcCall{path: "/plain", method: methodTaskGet, params: withMeta(map[string]any{"taskId": "t"}, taskRevision, declaring()),
		header: http.Header{"Mcp-Name": {"t"}}}); r.err == nil || r.err.Code != jsonrpc.CodeMethodNotFound {
		t.Errorf("tasks/get on another endpoint: %s", r.body)
	}

	// Over a transport without a configured route (the path stdio takes).
	ct, st := mcp.NewInMemoryTransports()
	ss, err := eps[0].server.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := ct.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(); _ = ss.Close() })
	send := func(method string, params map[string]any) *jsonrpc.Response {
		t.Helper()
		id, _ := jsonrpc.MakeID(float64(1))
		if err := conn.Write(context.Background(), &jsonrpc.Request{ID: id, Method: method, Params: mustJSON(params)}); err != nil {
			t.Fatal(err)
		}
		msg, err := conn.Read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return msg.(*jsonrpc.Response)
	}
	if res := send("server/discover", withMeta(nil, taskRevision, declaring())); bytes.Contains(res.Result, []byte("extensions")) {
		t.Errorf("stdio discover: %s", res.Result)
	}
	var wire *jsonrpc.Error
	if res := send(methodTaskGet, withMeta(map[string]any{"taskId": "t"}, taskRevision, declaring())); !errors.As(res.Error, &wire) || wire.Code != jsonrpc.CodeMethodNotFound {
		t.Errorf("stdio tasks/get: %v", res.Error)
	}
	if res := send("tools/call", withMeta(map[string]any{"name": "watch", "arguments": map[string]any{"job": "j"}}, taskRevision, declaring())); res.Error != nil ||
		bytes.Contains(res.Result, []byte("taskId")) || !bytes.Contains(res.Result, []byte("structuredContent")) {
		t.Errorf("stdio tools/call: %s %v", res.Result, res.Error)
	}
}

// TestTaskBodyCap: every Handler refuses a task endpoint's route below 8 KiB
// and leaves an open builder open.
func TestTaskBodyCap(t *testing.T) {
	b := New(Options{})
	ep, err := b.Endpoint("e", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: PublicReadOnly("open"), Instructions: instructions(t),
		Tasks: &Tasks{Audience: "aud", Keys: []TaskKey{{ID: "k", Secret: bytes.Repeat([]byte{1}, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := b.Endpoint("plain", EndpointOptions{Implementation: mcp.Implementation{Name: "plain"}, Access: PublicReadOnly("open"), Instructions: instructions(t)})
	if err != nil {
		t.Fatal(err)
	}
	tool := echo(new(int))
	tool.Task = &TaskPolicy[out]{Pending: func(out) (string, bool) { return "", false }, PollInterval: time.Second, TTL: time.Minute}
	if err := AddReadTool(ep, tool); err != nil {
		t.Fatal(err)
	}
	opts := func(cap int64, routes ...Route) HTTPOptions {
		return HTTPOptions{Routes: routes, BodyBytes: cap, WriteDeadline: time.Minute}
	}
	if _, err := b.Handler(opts(minTaskBody-1, Route{Path: "/mcp", Endpoint: ep})); err == nil || !strings.Contains(err.Error(), "8 KiB") {
		t.Fatalf("8191: %v", err)
	}
	if b.sealed || AddReadTool(plain, echo(new(int))) != nil {
		t.Fatal("a refused route closed registration")
	}
	if _, err := b.Handler(opts(minTaskBody, Route{Path: "/mcp", Endpoint: ep})); err != nil {
		t.Fatalf("8192: %v", err)
	}
	if _, err := b.Handler(opts(minTaskBody-1, Route{Path: "/mcp", Endpoint: ep})); err == nil {
		t.Error("a second Handler accepted 8191")
	}
	if _, err := b.Handler(opts(1, Route{Path: "/plain", Endpoint: plain})); err != nil {
		t.Errorf("an endpoint without a task tool: %v", err)
	}
	if _, err := b.Handler(opts(minTaskBody, Route{Path: "/mcp", Endpoint: ep})); err != nil {
		t.Errorf("a second Handler at 8192: %v", err)
	}
}

// TestTaskInflatedBody: a body a hook inflates past go-sdk's 4 MiB limit is
// still the transport's 413, never dispatched, and closes an HTTP/1.1
// connection on a task route.
func TestTaskInflatedBody(t *testing.T) {
	gunzip := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.Body = z
			next.ServeHTTP(w, r)
		})
	}
	f := newTaskFixture(t, taskConfig{body: 8 << 20, after: gunzip})
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	var body bytes.Buffer
	z := gzip.NewWriter(&body)
	_, _ = io.WriteString(z, strings.Repeat(" ", mcp.DefaultMaxRequestBodyBytes+1-len(call))+call)
	_ = z.Close()
	postTooLarge(t, f.h, body.Bytes(), nil)
	if len(f.reqs) != 0 {
		t.Errorf("events %q", f.reqs)
	}
}

func sameJSON(got json.RawMessage, want string) bool {
	var a, b any
	return json.Unmarshal(got, &a) == nil && json.Unmarshal([]byte(want), &b) == nil && reflect.DeepEqual(a, b)
}

// TestTaskListen: a dispatched listen that names task IDs without the
// declaration answers -32021; every other listen is the SDK's, which
// acknowledges no task ID.
func TestTaskListen(t *testing.T) {
	f := newTaskFixture(t, taskConfig{})
	listen := func(caps any, notifications any) taskReply {
		return f.do(rpcCall{method: "subscriptions/listen", params: withMeta(map[string]any{"notifications": notifications}, taskRevision, caps)})
	}
	ids := map[string]any{"taskIds": []string{"t1.k1.x"}, "toolsListChanged": true}
	r := listen(map[string]any{}, ids)
	if r.status != http.StatusBadRequest || r.err == nil || r.err.Code != mcp.CodeMissingRequiredClientCapabilities || string(r.err.Data) != wantRequired {
		t.Errorf("undeclared listen with task IDs: %d %s", r.status, r.body)
	}
	for name, c := range map[string]struct{ caps, n any }{
		"declared with task IDs":    {declaring(), ids},
		"undeclared, empty list":    {map[string]any{}, map[string]any{"taskIds": []string{}}},
		"undeclared, no task IDs":   {map[string]any{}, map[string]any{"toolsListChanged": true}},
		"undeclared, taskIds value": {map[string]any{}, map[string]any{"taskIds": "t1"}},
	} {
		if r := listen(c.caps, c.n); r.status != http.StatusOK || !strings.HasPrefix(r.body, "event: message\ndata: ") ||
			!strings.Contains(r.body, "notifications/subscriptions/acknowledged") || strings.Contains(r.body, "taskIds") {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// The SDK still validates: a listen without notifications is its -32602.
	if r := listen(map[string]any{}, nil); r.err == nil || r.err.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("listen without notifications: %s", r.body)
	}
	// A body over the cap or go-sdk's 4 MiB is still the transport's 413,
	// never dispatched, and still closes an HTTP/1.1 connection: the task
	// route adds no limit and relies on the body caps.
	overCap := func(f *taskFixture, size int) {
		t.Helper()
		reqs := len(f.reqs)
		body := mustJSON(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "subscriptions/listen",
			"params": withMeta(map[string]any{"notifications": ids}, taskRevision, map[string]any{})})
		postTooLarge(t, f.h, append(bytes.Repeat([]byte(" "), size-len(body)), body...),
			http.Header{"Mcp-Protocol-Version": {taskRevision}, "Mcp-Method": {"subscriptions/listen"}})
		if len(f.reqs) != reqs {
			t.Errorf("%d bytes: events %q", size, f.reqs[reqs:])
		}
	}
	overCap(f, minTaskBody+1)
	overCap(newTaskFixture(t, taskConfig{body: 8 << 20}), mcp.DefaultMaxRequestBodyBytes+1)
	if want := []string{"subscriptions/listen -32021", "subscriptions/listen result"}; !slices.Equal(f.reqs[:2], want) {
		t.Errorf("request events %q", f.reqs)
	}

	// Each member of a batch is checked on its own: the first is
	// acknowledged, the second, naming task IDs, refused.
	reqs := len(f.reqs)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`[`+
		`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{}}},`+
		`{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{"notifications":{"taskIds":["sample"]}}}]`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-03-26")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if !rec.Flushed {
		t.Error("the acknowledged listen was not flushed through the task route's writer")
	}
	answers := map[string]string{}
	for line := range strings.Lines(rec.Body.String()) {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta map[string]json.RawMessage `json:"_meta"`
			} `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if !ok || json.Unmarshal([]byte(data), &msg) != nil {
			continue
		}
		switch {
		case msg.Method == "notifications/subscriptions/acknowledged":
			answers["ack "+string(msg.Params.Meta[mcp.MetaKeySubscriptionID])] = "ack"
		case msg.Error != nil:
			answers[string(msg.ID)] = string(msg.Error)
		default:
			answers[string(msg.ID)] = "result"
		}
	}
	if want := map[string]string{"ack 1": "ack", "1": "result",
		"2": `{"code":-32021,"message":"Missing required client capability","data":` + wantRequired + `}`}; !maps.Equal(answers, want) {
		t.Errorf("batch: %v\n%s", answers, rec.Body)
	}
	if got := slices.Sorted(slices.Values(f.reqs[reqs:])); !slices.Equal(got, []string{"subscriptions/listen -32021", "subscriptions/listen result"}) {
		t.Errorf("batch request events %q", got)
	}
}

// TestTaskListenFirstID: in a body that repeats a listen's ID, the first
// listen with that ID decides, as the SDK dispatches the first and refuses
// the repeat.
func TestTaskListenFirstID(t *testing.T) {
	named := `{"jsonrpc":"2.0","id":12,"method":"subscriptions/listen","params":{"notifications":{"taskIds":["sample"]}}}`
	empty := `{"jsonrpc":"2.0","id":12,"method":"subscriptions/listen","params":{"notifications":{}}}`
	id, err := jsonrpc.MakeID(float64(12))
	if err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]bool{"[" + named + "," + empty + "]": true, "[" + empty + "," + named + "]": false} {
		if got := (&taskExchange{data: []byte(body)}).namesTaskIDs(id); got != want {
			t.Errorf("%s: %v, want %v", body, got, want)
		}
	}
}
