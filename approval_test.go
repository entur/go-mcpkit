package mcpkit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/entur/go-mcpkit/httpguard"
	"github.com/entur/go-mcpkit/output"
)

var (
	approvalKey1 = ApprovalKey{ID: "k1", Secret: bytes.Repeat([]byte{1}, 32)}
	approvalKey2 = ApprovalKey{ID: "k2", Secret: bytes.Repeat([]byte{2}, 32)}
	errNoteBad   = errors.New("bad note")
)

const (
	litUnavailable = "This client cannot approve the text. This attempt submitted nothing."
	litDeclined    = "The text was not approved. This attempt submitted nothing."
	litInvalid     = "The approval could not be verified. This attempt submitted nothing."
	litBad         = "That note cannot be used."
	litTooLarge    = "The receipt is too large; the note may have been saved."
	noteFallback   = "The note could not be confirmed; it may have been saved."
	noteQuestion   = "I approve saving exactly this text"
)

func approvalSummaries() []Summary {
	return []Summary{{Class: ErrApprovalUnavailable, Text: litUnavailable}, {Class: ErrApprovalDeclined, Text: litDeclined},
		{Class: ErrApprovalInvalid, Text: litInvalid}}
}

type noteIn struct {
	Text  string   `json:"text"`
	N     int64    `json:"n,omitempty"`
	Tags  []string `json:"tags,omitempty"`
	Draft *draft   `json:"draft,omitempty"`
	Extra any      `json:"extra,omitempty"`
}

type draft struct {
	Route string `json:"route,omitempty"`
	Term  string `json:"term,omitempty"`
}

type noteOut struct {
	Saved string   `json:"saved"`
	Many  []string `json:"many,omitempty"`
}

// packErrors are receipt encoding failures that follow a successful save:
// each matches "too large" and an approval class, or an approval class only.
var packErrors = map[string]error{
	"pack-join-unavailable": errors.Join(output.ErrResultTooLarge, ErrApprovalUnavailable),
	"pack-join-declined":    errors.Join(output.ErrResultTooLarge, ErrApprovalDeclined),
	"pack-join-invalid":     errors.Join(output.ErrResultTooLarge, ErrApprovalInvalid),
	"pack-wrap-declined":    fmt.Errorf("encode: %w (%w)", output.ErrResultTooLarge, ErrApprovalDeclined),
	"pack-nested-invalid":   fmt.Errorf("encode: %w", errors.Join(fmt.Errorf("size: %w", output.ErrResultTooLarge), ErrApprovalInvalid)),
	"pack-only-invalid":     fmt.Errorf("encode: %w", ErrApprovalInvalid),
}

// MarshalJSON fails for the receipts packErrors names.
func (n noteOut) MarshalJSON() ([]byte, error) {
	if err, ok := packErrors[n.Saved]; ok {
		return nil, err
	}
	type plain noteOut
	return json.Marshal(plain(n))
}

// noteSink is a module's fake: it records preparations and commits, and
// plan, when set, replaces the default plan.
type noteSink struct {
	mu       sync.Mutex
	prepares []string
	commits  []string
	plan     func(ctx context.Context, in noteIn) (WritePlan[noteOut], error)
}

func (s *noteSink) record(list *[]string, v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*list = append(*list, v)
}

func (s *noteSink) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.prepares), len(s.commits)
}

// prepare is the default plan: the text decides failures, the review text
// shows every field.
func (s *noteSink) prepare(ctx context.Context, in noteIn) (WritePlan[noteOut], error) {
	s.record(&s.prepares, in.Text)
	if s.plan != nil {
		return s.plan(ctx, in)
	}
	switch in.Text {
	case "invalid":
		return WritePlan[noteOut]{}, errNoteBad
	case "reserved":
		return WritePlan[noteOut]{}, ErrApprovalDeclined
	case "panic-prepare":
		panic("prepare")
	}
	text := fmt.Sprintf("Text: %s\nN: %d\nTags: %s", in.Text, in.N, strings.Join(in.Tags, ", "))
	return WritePlan[noteOut]{Domain: "notes/v1", Canonical: []byte(text), Text: text, Commit: func(context.Context) (noteOut, error) {
		s.record(&s.commits, in.Text)
		switch in.Text {
		case "commit-fail":
			return noteOut{}, errNoteBad
		case "commit-reserved":
			return noteOut{}, fmt.Errorf("wrapped: %w", ErrApprovalInvalid)
		case "commit-panic":
			panic("commit")
		case "large":
			return noteOut{Many: slices.Repeat([]string{strings.Repeat("x", 60)}, 40)}, nil
		}
		return noteOut{Saved: in.Text}, nil
	}}, nil
}

func (s *noteSink) tool(name, title string) WriteTool[noteIn, noteOut] {
	return WriteTool[noteIn, noteOut]{
		Tool:   &mcp.Tool{Name: name, Title: title, Description: "saves a note"},
		Output: output.Policy{MaxEnvelopeBytes: 1024, MaxStringBytes: 256},
		Failures: Failures{Fallback: noteFallback, Ordered: append(approvalSummaries(),
			Summary{Class: errNoteBad, Text: litBad}, Summary{Class: output.ErrResultTooLarge, Text: litTooLarge},
			Summary{Class: output.ErrInvalidArgument, Text: "The arguments are invalid."})},
		Prepare: s.prepare,
	}
}

// afxConfig shapes an approval fixture; zero values take defaults.
type afxConfig struct {
	name, audience, epoch, question, title string
	effect                                 WriteEffect // direct note tool
	keys                                   []ApprovalKey
	profile                                Profile
	paths                                  []string
	implTitle                              string
	noIssuer                               bool
	limiter                                *httpguard.SubjectLimiter
	bodyBytes                              int64
	lifetime                               time.Duration
}

// afx serves one approval endpoint at one or more paths: the direct write
// "note", and the package "pk" with the writes "pk.note" and "pk.other".
type afx struct {
	t      *testing.T
	path   string // the first route
	ep     *Endpoint
	h      http.Handler
	sink   *noteSink
	trace  []string
	mu     sync.Mutex
	done   []Completion
	starts []Start
	packs  []PackFailure
	recs   []Recovery
	clock  atomic.Int64 // Unix seconds; 0 follows the real clock
	deny   atomic.Value // string: "write", "package" or "trust" to refuse that check
	ids    atomic.Int64
	events atomic.Int64
}

func (f *afx) note(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trace = append(f.trace, s)
}

func newAFX(t *testing.T, cfg afxConfig) *afx {
	t.Helper()
	f := &afx{t: t, sink: &noteSink{}}
	f.deny.Store("")
	opts := Options{Observer: Observer{
		Started:    func(_ context.Context, s Start) { f.mu.Lock(); f.starts = append(f.starts, s); f.mu.Unlock() },
		Completed:  func(_ context.Context, c Completion) { f.mu.Lock(); f.done = append(f.done, c); f.mu.Unlock() },
		PackFailed: func(_ context.Context, p PackFailure) { f.mu.Lock(); f.packs = append(f.packs, p); f.mu.Unlock() },
		Recovered:  func(_ context.Context, r Recovery) { f.mu.Lock(); f.recs = append(f.recs, r); f.mu.Unlock() },
	}}
	if !cfg.noIssuer {
		opts.EventID = func(context.Context, Start) (string, error) {
			f.note("issue")
			return fmt.Sprint("e", f.events.Add(1)), nil
		}
	}
	b := New(opts)
	approval := &Approval{Audience: or(cfg.audience, "notes.example/test"), Epoch: or(cfg.epoch, "1"),
		Keys: cfg.keys, Question: or(cfg.question, noteQuestion), Lifetime: cfg.lifetime,
		Principal: func(ctx context.Context) (string, error) {
			f.note("principal")
			p, _ := ctx.Value(principalKey{}).(string)
			return p, nil
		},
		TrustClient: func(context.Context) error {
			f.note("trust")
			if f.deny.Load() == "trust" {
				return errors.New("untrusted client")
			}
			return nil
		}}
	if approval.Keys == nil {
		approval.Keys = []ApprovalKey{approvalKey1}
	}
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, r.Header.Get("X-Principal"))))
		})
	}
	var changes map[string]WriteEffect
	if cfg.effect != Additive {
		changes = map[string]WriteEffect{"note": cfg.effect}
	}
	ep, err := b.Endpoint(or(cfg.name, "notes"), EndpointOptions{
		Implementation: mcp.Implementation{Name: "notes", Version: "1", Title: cfg.implTitle},
		Access:         Protected(auth, "test principals"), Instructions: instructions(t), Profile: cfg.profile,
		Writes: &WritePolicy{Approval: approval, AllowedChanges: changes, Authorize: func(_ context.Context, tool string) error {
			f.note("write " + tool)
			if f.deny.Load() == "write" {
				return errDenied
			}
			return nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ep.approval.now = func() time.Time {
		if s := f.clock.Load(); s != 0 {
			return time.Unix(s, 0)
		}
		return time.Now()
	}
	title := or(cfg.title, "Save a note")
	direct := f.sink.tool("note", title)
	direct.Effect = cfg.effect
	if err := AddWriteTool(ep, direct); err != nil {
		t.Fatal(err)
	}
	err = ep.AddPackage(Package{Name: "pk", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{
		Write(f.sink.tool("pk.note", title)), Write(f.sink.tool("pk.other", title)),
	}}, HostPolicy{AllowWrites: true, Failures: append(approvalSummaries(), Summary{Class: errDenied, Text: "host denied"}),
		Authorize: func(_ context.Context, tool string) error {
			f.note("package " + tool)
			if f.deny.Load() == "package" {
				return errDenied
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	f.ep = ep
	var routes []Route
	f.path = or2(cfg.paths, []string{"/notes"})[0]
	for _, p := range or2(cfg.paths, []string{"/notes"}) {
		routes = append(routes, Route{Path: p, Endpoint: ep})
	}
	limiter := cfg.limiter
	if limiter == nil {
		limiter = httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute)
	}
	f.h, err = b.Handler(HTTPOptions{Routes: routes, Limiter: limiter,
		Subject: func(ctx context.Context) (string, bool) {
			p, _ := ctx.Value(principalKey{}).(string)
			return p, p != ""
		},
		BodyBytes: cmpOr(cfg.bodyBytes, 1<<20), WriteDeadline: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

type principalKey struct{}

func or(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func cmpOr(v, d int64) int64 {
	if v == 0 {
		return d
	}
	return v
}

func or2(s, d []string) []string {
	if s == nil {
		return d
	}
	return s
}

// formCaps declares form elicitation.
var formCaps = map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}

// call is one tools/call over HTTP. caps nil sends a legacy request without
// _meta; otherwise the 2026-07-28 _meta triple and headers. args are sent
// byte for byte.
type acall struct {
	path, tool, principal string
	args                  string
	caps                  any
	state                 string
	responses             any
}

type reply struct {
	status  int
	code    int
	message string
	result  map[string]json.RawMessage
	body    string
}

func (f *afx) do(c acall) reply {
	f.t.Helper()
	params := map[string]any{"name": c.tool}
	if c.caps != nil {
		params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": approvalRevision,
			"io.modelcontextprotocol/clientCapabilities": c.caps,
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "test", "version": "1"}}
	}
	if c.state != "" {
		params["requestState"] = c.state
	}
	if c.responses != nil {
		params["inputResponses"] = c.responses
	}
	p, err := json.Marshal(params)
	if err != nil {
		f.t.Fatal(err)
	}
	args := or(c.args, `{"text":"hello"}`)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"arguments":%s,%s}`, f.ids.Add(1), args, p[1:])
	req := httptest.NewRequest(http.MethodPost, or(c.path, f.path), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Principal", or(c.principal, "issuer subject org client"))
	if c.principal == "-" {
		req.Header.Del("X-Principal")
	}
	if c.caps != nil {
		req.Header.Set("Mcp-Protocol-Version", approvalRevision)
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", c.tool)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	r := reply{status: rec.Code, body: rec.Body.String()}
	var msg struct {
		Result map[string]json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err == nil {
		r.result = msg.Result
		if msg.Error != nil {
			r.code, r.message = msg.Error.Code, msg.Error.Message
		}
	}
	return r
}

// literal returns a result's single text, or "" for anything else.
func (r reply) literal() string {
	var res struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if r.result == nil || json.Unmarshal(mustJSON(r.result), &res) != nil || len(res.Content) != 1 || !res.IsError {
		return ""
	}
	text, _, _ := strings.Cut(res.Content[0].Text, "\n[event_id:")
	return text
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// challenge is a parsed input_required result.
type challenge struct {
	id, mode, message, state string
	schema                   json.RawMessage
}

func (r reply) challenge() (challenge, bool) {
	var res struct {
		ResultType    string `json:"resultType"`
		RequestState  string `json:"requestState"`
		InputRequests map[string]struct {
			Method string `json:"method"`
			Params struct {
				Mode            string          `json:"mode"`
				Message         string          `json:"message"`
				RequestedSchema json.RawMessage `json:"requestedSchema"`
			} `json:"params"`
		} `json:"inputRequests"`
		Content           []json.RawMessage `json:"content"`
		StructuredContent json.RawMessage   `json:"structuredContent"`
	}
	if r.result == nil || json.Unmarshal(mustJSON(r.result), &res) != nil || res.ResultType != "input_required" ||
		len(res.InputRequests) != 1 || len(res.Content) != 0 || res.StructuredContent != nil {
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

// accept is the one approving answer to ch.
func accept(ch challenge) any { return acceptMap(ch) }

func acceptMap(ch challenge) map[string]any {
	return map[string]any{ch.id: map[string]any{"action": "accept", "content": map[string]any{"approve": true}}}
}

// ask runs round one and requires a challenge.
func (f *afx) ask(c acall) challenge {
	f.t.Helper()
	if c.caps == nil {
		c.caps = formCaps
	}
	r := f.do(c)
	ch, ok := r.challenge()
	if !ok {
		f.t.Fatalf("round one: no challenge: %d %s", r.status, r.body)
	}
	return ch
}

// redeem runs round two with responses for ch.
func (f *afx) redeem(c acall, ch challenge, responses any) reply {
	f.t.Helper()
	if c.caps == nil {
		c.caps = formCaps
	}
	c.state, c.responses = ch.state, responses
	return f.do(c)
}

func (f *afx) completions() []Completion {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.done)
}

func (f *afx) last() Completion {
	f.t.Helper()
	d := f.completions()
	if len(d) == 0 {
		f.t.Fatal("no completion")
	}
	return d[len(d)-1]
}

// saved reports the final envelope's saved text, or "".
func (r reply) saved() string {
	var res struct {
		StructuredContent struct {
			EventID string `json:"event_id"`
			Data    struct {
				Saved string `json:"saved"`
			} `json:"untrusted_data"`
		} `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	if r.result == nil || json.Unmarshal(mustJSON(r.result), &res) != nil || res.IsError {
		return ""
	}
	return res.StructuredContent.Data.Saved
}

func (r reply) eventID() string {
	var res struct {
		StructuredContent struct {
			EventID string `json:"event_id"`
		} `json:"structuredContent"`
	}
	_ = json.Unmarshal(mustJSON(r.result), &res)
	return res.StructuredContent.EventID
}

// TestApprovalRoundTrip pins the two-round wire on both profiles, direct and
// packaged: the exact question, no content in the challenge, no effect before
// acceptance, one Commit of the round-two plan, a token per round and the
// observations.
func TestApprovalRoundTrip(t *testing.T) {
	for _, profile := range []Profile{ProfileDefault, ProfileM365} {
		for _, tool := range []string{"note", "pk.note"} {
			t.Run(fmt.Sprint(profile.name(), "/", tool), func(t *testing.T) {
				f := newAFX(t, afxConfig{profile: profile, title: "Save <b>a</b> note"})
				c := acall{tool: tool, args: `{"text":"hello","n":9007199254740993,"tags":["a"]}`}
				ch := f.ask(c)
				wantText := "Text: hello\nN: 9007199254740993\nTags: a"
				if want := "Save \\<b\\>a\\<\\/b\\> note\n\n```\n" + wantText + "\n```"; ch.message != want {
					t.Errorf("message = %q, want %q", ch.message, want)
				}
				if want := `{"type":"object","properties":{"approve":{"type":"boolean","title":"` + noteQuestion + `","default":false}},"required":["approve"]}`; string(ch.schema) != want || ch.mode != "form" {
					t.Errorf("form = %s %s", ch.mode, ch.schema)
				}
				if !strings.HasPrefix(ch.id, approvalPrefix) || len(ch.id) != len(approvalPrefix)+22 || len(ch.state) > 346 {
					t.Errorf("id %q, state %d chars", ch.id, len(ch.state))
				}
				first := f.last()
				if p, c := f.sink.counts(); p != 1 || c != 0 {
					t.Fatalf("round one: %d prepares, %d commits", p, c)
				}
				if first.Approval != ApprovalRequested || first.IsError || !first.HasOutput || first.OutputBytes != 0 || first.HandlerStarted || first.EventID != "e1" {
					t.Errorf("round one completion: %+v", first)
				}
				r := f.redeem(c, ch, accept(ch))
				if r.saved() != "hello" || r.eventID() != "e2" {
					t.Fatalf("round two: %s", r.body)
				}
				if p, c := f.sink.counts(); p != 2 || c != 1 {
					t.Errorf("after round two: %d prepares, %d commits", p, c)
				}
				second := f.last()
				if second.Approval != ApprovalGranted || !second.HandlerStarted || second.ApprovalOf != "e1" || second.EventID != "e2" || second.IsError {
					t.Errorf("round two completion: %+v", second)
				}
				if s := f.starts; len(s) != 2 || s[0].Continuation || !s[1].Continuation {
					t.Errorf("starts: %+v", s)
				}
			})
		}
	}
}

// TestApprovalControlResultWire pins the challenge as the SDK serialises it:
// an empty content array, resultType and serverInfo, and a projected size
// that bounds the actual one from above.
func TestApprovalControlResultWire(t *testing.T) {
	f := newAFX(t, afxConfig{implTitle: strings.Repeat("Ä", 100)})
	r := f.do(acall{tool: "note", caps: formCaps})
	if string(r.result["content"]) != "[]" || !strings.Contains(string(r.result["_meta"]), "serverInfo") || string(r.result["resultType"]) != `"input_required"` {
		t.Fatalf("challenge wire: %s", r.body)
	}
	if _, ok := r.result["structuredContent"]; ok {
		t.Error("a challenge carries structured content")
	}
	ch, _ := r.challenge()
	g := &gate{implBytes: f.ep.implBytes}
	projected, err := g.controlBytes(&mcp.CallToolResult{Content: []mcp.Content{}, RequestState: ch.state,
		InputRequests: mcp.InputRequestMap{ch.id: &mcp.ElicitParams{Mode: "form", Message: ch.message, RequestedSchema: ch.schema}}})
	if actual := len(mustJSON(r.result)); err != nil || projected < actual {
		t.Errorf("projected %d < actual %d (%v)", projected, actual, err)
	}
}

// TestApprovalCapabilities: only a 2026-07-28 request that declares form
// elicitation is asked, on both rounds; every other call answers the host's
// Unavailable literal, never an SDK error and never a reverse request.
func TestApprovalCapabilities(t *testing.T) {
	f := newAFX(t, afxConfig{})
	for _, tc := range []struct {
		name string
		caps any
		ok   bool
	}{
		{"legacy", nil, false},
		{"no capabilities", map[string]any{}, false},
		{"url only", map[string]any{"elicitation": map[string]any{"url": map[string]any{}}}, false},
		{"bare elicitation", map[string]any{"elicitation": map[string]any{}}, true},
		{"form", formCaps, true},
		{"form and url", map[string]any{"elicitation": map[string]any{"form": map[string]any{}, "url": map[string]any{}}}, true},
	} {
		r := f.do(acall{tool: "note", caps: tc.caps})
		_, asked := r.challenge()
		if asked != tc.ok || (!tc.ok && (r.literal() != litUnavailable || f.last().Approval != ApprovalUnsupported)) || r.code != 0 {
			t.Errorf("%s: asked=%v literal=%q code=%d %s", tc.name, asked, r.literal(), r.code, r.body)
		}
	}
	// A legacy 2025-11-25 header, and a capability dropped on the retry.
	ch := f.ask(acall{tool: "note"})
	for _, caps := range []any{map[string]any{}, map[string]any{"elicitation": map[string]any{"url": map[string]any{}}}} {
		r := f.redeem(acall{tool: "note", caps: caps}, ch, accept(ch))
		if r.literal() != litUnavailable || f.last().Approval != ApprovalUnsupported {
			t.Errorf("dropped capability %v: %s", caps, r.body)
		}
	}
	if _, c := f.sink.counts(); c != 0 {
		t.Errorf("%d commits", c)
	}
}

// TestApprovalOrderAndTrust: issuance, both Authorize checks, the principal
// and client trust run in every round, before Prepare; a refusal on the
// retry commits nothing.
func TestApprovalOrderAndTrust(t *testing.T) {
	f := newAFX(t, afxConfig{})
	ch := f.ask(acall{tool: "pk.note"})
	f.redeem(acall{tool: "pk.note"}, ch, accept(ch))
	want := "[issue write pk.note package pk.note principal trust issue write pk.note package pk.note principal trust]"
	if fmt.Sprint(f.trace) != want {
		t.Errorf("trace = %v", f.trace)
	}
	for _, deny := range []string{"write", "package", "trust"} {
		f.deny.Store("")
		ch := f.ask(acall{tool: "pk.note"})
		f.deny.Store(deny)
		r := f.redeem(acall{tool: "pk.note"}, ch, accept(ch))
		want := map[string]string{"write": "host denied", "package": "host denied", "trust": litUnavailable}[deny]
		if r.literal() != want {
			t.Errorf("deny %s: %q", deny, r.literal())
		}
	}
	f.deny.Store("")
	for _, principal := range []string{"-", strings.Repeat("p", maxPrincipalBytes+1)} {
		r := f.do(acall{tool: "note", caps: formCaps, principal: principal})
		if r.literal() != litUnavailable || f.last().Approval != ApprovalUntrusted {
			t.Errorf("principal %.8q: %s", principal, r.body)
		}
	}
	if _, c := f.sink.counts(); c != 1 {
		t.Errorf("%d commits, want 1", c)
	}
}

// TestApprovalAnswers: only accept with exactly {"approve": true} under the
// nonce-derived key approves; unrelated decoded entries are ignored.
func TestApprovalAnswers(t *testing.T) {
	f := newAFX(t, afxConfig{})
	other := f.ask(acall{tool: "note"})
	for _, tc := range []struct {
		name   string
		answer func(ch challenge) any
		step   ApprovalStep
		lit    string
	}{
		{"accept", accept, ApprovalGranted, ""},
		{"extra entries ignored", func(ch challenge) any {
			m := acceptMap(ch)
			m["other"] = map[string]any{"action": "decline"}
			m[other.id] = map[string]any{"action": "accept", "content": map[string]any{"approve": false}}
			return m
		}, ApprovalGranted, ""},
		{"approve false", func(ch challenge) any {
			return map[string]any{ch.id: map[string]any{"action": "accept", "content": map[string]any{"approve": false}}}
		}, ApprovalDeclined, litDeclined},
		{"approve absent", func(ch challenge) any {
			return map[string]any{ch.id: map[string]any{"action": "accept", "content": map[string]any{}}}
		}, ApprovalDeclined, litDeclined},
		{"no content", func(ch challenge) any { return map[string]any{ch.id: map[string]any{"action": "accept"}} }, ApprovalDeclined, litDeclined},
		{"decline", func(ch challenge) any { return map[string]any{ch.id: map[string]any{"action": "decline"}} }, ApprovalDeclined, litDeclined},
		{"cancel", func(ch challenge) any { return map[string]any{ch.id: map[string]any{"action": "cancel"}} }, ApprovalDeclined, litDeclined},
		{"string true", func(ch challenge) any {
			return map[string]any{ch.id: map[string]any{"action": "accept", "content": map[string]any{"approve": "true"}}}
		}, ApprovalMalformed, litInvalid},
		{"edited answer", func(ch challenge) any {
			return map[string]any{ch.id: map[string]any{"action": "accept", "content": map[string]any{"approve": true, "text": "other"}}}
		}, ApprovalMalformed, litInvalid},
		{"unknown action", func(ch challenge) any { return map[string]any{ch.id: map[string]any{"action": "approve"}} }, ApprovalMalformed, litInvalid},
		{"wrong key", func(ch challenge) any {
			return map[string]any{"mcpkit.approval.x": map[string]any{"action": "accept", "content": map[string]any{"approve": true}}}
		}, ApprovalMalformed, litInvalid},
		{"crossed answer", func(challenge) any { return accept(other) }, ApprovalMalformed, litInvalid},
		{"wrong response type", func(ch challenge) any { return map[string]any{ch.id: map[string]any{"roots": []any{}}} }, ApprovalMalformed, litInvalid},
		{"empty map", func(challenge) any { return map[string]any{} }, ApprovalMalformed, litInvalid},
	} {
		ch := f.ask(acall{tool: "note"})
		r := f.redeem(acall{tool: "note"}, ch, tc.answer(ch))
		if got := f.last().Approval; got != tc.step || r.literal() != tc.lit {
			t.Errorf("%s: step %v literal %q: %s", tc.name, got, r.literal(), r.body)
		}
	}
	// State only, responses only.
	ch := f.ask(acall{tool: "note"})
	if r := f.do(acall{tool: "note", caps: formCaps, state: ch.state}); r.literal() != litInvalid || f.last().Approval != ApprovalMalformed {
		t.Errorf("state only: %s", r.body)
	}
	if r := f.do(acall{tool: "note", caps: formCaps, responses: accept(ch)}); r.literal() != litInvalid || f.last().Approval != ApprovalMalformed {
		t.Errorf("responses only: %s", r.body)
	}
	// An undecodable entry fails in the SDK before the tool boundary.
	r := f.do(acall{tool: "note", caps: formCaps, state: ch.state, responses: map[string]any{"junk": map[string]any{"x": 1}}})
	if r.code == 0 {
		t.Errorf("an undecodable entry reached the tool: %s", r.body)
	}
	if _, c := f.sink.counts(); c != 2 {
		t.Errorf("%d commits, want 2", c)
	}
}

// TestApprovalBinding changes one bound field at a time between the rounds;
// the retry never commits.
func TestApprovalBinding(t *testing.T) {
	base := afxConfig{paths: []string{"/a", "/b"}}
	f := newAFX(t, base)
	cases := []struct {
		name  string
		first acall
		retry acall
		step  ApprovalStep
	}{
		{"other tool", acall{tool: "pk.note"}, acall{tool: "pk.other"}, ApprovalUnverified},
		{"package and direct", acall{tool: "pk.note"}, acall{tool: "note"}, ApprovalUnverified},
		{"route alias of one endpoint", acall{tool: "note", path: "/a"}, acall{tool: "note", path: "/b"}, ApprovalUnverified},
		{"principal", acall{tool: "note"}, acall{tool: "note", principal: "issuer subject org other-client"}, ApprovalUnverified},
		{"argument value", acall{tool: "note"}, acall{tool: "note", args: `{"text":"other"}`}, ApprovalMismatch},
		{"reordered keys", acall{tool: "note", args: `{"text":"hello","n":1}`}, acall{tool: "note", args: `{"n":1,"text":"hello"}`}, ApprovalMismatch},
		{"whitespace", acall{tool: "note", args: `{"text":"hello"}`}, acall{tool: "note", args: `{ "text": "hello" }`}, ApprovalMismatch},
		{"big integer", acall{tool: "note", args: `{"text":"hello","n":9007199254740993}`}, acall{tool: "note", args: `{"text":"hello","n":9007199254740992}`}, ApprovalMismatch},
	}
	for _, tc := range cases {
		ch := f.ask(tc.first)
		r := f.redeem(tc.retry, ch, accept(ch))
		if got := f.last().Approval; got != tc.step || r.literal() != litInvalid {
			t.Errorf("%s: step %v %s", tc.name, got, r.body)
		}
	}
	// The plan changes between rounds: domain, canonical bytes, text.
	for _, change := range []string{"domain", "canonical", "text"} {
		round := 0
		f.sink.plan = func(_ context.Context, in noteIn) (WritePlan[noteOut], error) {
			round++
			p := WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "t", Commit: func(context.Context) (noteOut, error) { return noteOut{}, nil }}
			if round == 2 {
				switch change {
				case "domain":
					p.Domain = "d2"
				case "canonical":
					p.Canonical = []byte("c2")
				case "text":
					p.Text = "t2"
				}
			}
			return p, nil
		}
		ch := f.ask(acall{tool: "note"})
		if r := f.redeem(acall{tool: "note"}, ch, accept(ch)); f.last().Approval != ApprovalMismatch {
			t.Errorf("plan %s: %s", change, r.body)
		}
	}
	// Incidental data outside the plan (an attempt time, hints) may change:
	// the approval holds, and Commit saves the record prepared in round two.
	round := 0
	f.sink.plan = func(_ context.Context, in noteIn) (WritePlan[noteOut], error) {
		round++
		at := round
		return WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "t", Commit: func(context.Context) (noteOut, error) {
			f.sink.record(&f.sink.commits, fmt.Sprint("round ", at))
			return noteOut{Saved: fmt.Sprint("round ", at)}, nil
		}}, nil
	}
	ch0 := f.ask(acall{tool: "note"})
	if r := f.redeem(acall{tool: "note"}, ch0, accept(ch0)); r.saved() != "round 2" {
		t.Errorf("incidental change: %s", r.body)
	}
	f.sink.plan = nil
	if _, c := f.sink.counts(); c != 1 {
		t.Errorf("%d commits, want 1", c)
	}

	// Context and question: another deployment with the same key and names.
	ch := f.ask(acall{tool: "note", path: "/a"})
	for _, tc := range []struct {
		name string
		cfg  afxConfig
		step ApprovalStep
	}{
		{"same deployment", base, ApprovalGranted},
		{"changed effect", afxConfig{paths: base.paths, effect: Update}, ApprovalUnverified},
		{"audience", afxConfig{paths: base.paths, audience: "other"}, ApprovalUnverified},
		{"epoch", afxConfig{paths: base.paths, epoch: "2"}, ApprovalUnverified},
		{"endpoint name", afxConfig{paths: base.paths, name: "other"}, ApprovalUnverified},
		{"profile", afxConfig{paths: base.paths, profile: ProfileM365}, ApprovalUnverified},
		{"question", afxConfig{paths: base.paths, question: "I acknowledge this text"}, ApprovalMismatch},
		{"title", afxConfig{paths: base.paths, title: "Save another note"}, ApprovalMismatch},
		{"rotated ring", afxConfig{paths: base.paths, keys: []ApprovalKey{approvalKey2, approvalKey1}}, ApprovalGranted},
		{"retired key", afxConfig{paths: base.paths, keys: []ApprovalKey{approvalKey2}}, ApprovalUnverified},
		{"same ID, other secret", afxConfig{paths: base.paths, keys: []ApprovalKey{{ID: "k1", Secret: approvalKey2.Secret}}}, ApprovalUnverified},
	} {
		g := newAFX(t, tc.cfg)
		g.redeem(acall{tool: "note", path: "/a"}, ch, accept(ch))
		if got := g.last().Approval; got != tc.step {
			t.Errorf("%s: step %v", tc.name, got)
		}
	}
}

// v0.9.0 issued this challenge with newAFX(t, afxConfig{}) at Unix 1700000000
// for the default note call. Issuing it with the current build would hide a
// change to the additive approval format during a rolling upgrade.
func TestApprovalFromV090(t *testing.T) {
	f := newAFX(t, afxConfig{})
	f.clock.Store(1_700_000_001)
	ch := challenge{
		id:    "mcpkit.approval.H2EpoR5UVkcLMM3P-OOYpA",
		state: "AQJrMQAAAABlU_EAAAAAAGVT8iwfYSmhHlRWRwswzc_445ikAmUxzpRiOilhuesgWIVHqeaHVQi6MGT2m-8wFjNlu6r4Hk-q0a0TRhur3I0535QB-YOcpzgJODSrviH7AG05HiKEkw",
	}
	if r := f.redeem(acall{tool: "note"}, ch, accept(ch)); r.saved() != "hello" {
		t.Fatalf("could not redeem v0.9.0 approval: %s", r.body)
	}
}

// Identical arguments, review text and canonical bytes cannot authorize
// another effect under the same tool name.
func TestApprovalChangeBinding(t *testing.T) {
	edit := newAFX(t, afxConfig{effect: Update})
	trash := newAFX(t, afxConfig{effect: SoftDelete})
	call := acall{tool: "note"}
	ch := edit.ask(call)
	for name, target := range map[string]*afx{"additive": newAFX(t, afxConfig{}), "deletion": trash} {
		if r := target.redeem(call, ch, accept(ch)); target.last().Approval != ApprovalUnverified || r.literal() != litInvalid {
			t.Fatalf("update approval reused for %s: %s", name, r.body)
		}
		if p, c := target.sink.counts(); p != 0 || c != 0 {
			t.Fatalf("%s reached the module: %d prepares, %d commits", name, p, c)
		}
	}
	ch = trash.ask(call)
	if r := trash.redeem(call, ch, accept(ch)); trash.last().Approval != ApprovalGranted {
		t.Fatalf("fresh deletion approval: %s", r.body)
	}
}

// reseal re-encodes a state after mutate, with a valid outer tag for the
// fixture's direct tool at path and principal: it forges what only a key
// holder could, to reach the checks behind the outer tag.
func (f *afx) reseal(encoded, path, principal string, mutate func(*state)) string {
	f.t.Helper()
	s, ok := decodeState(encoded)
	if !ok {
		f.t.Fatal("state does not decode")
	}
	mutate(&s)
	g := &gate{policy: f.ep.approval, endpoint: f.ep.name, profile: f.ep.profile.name(), scope: "\x00direct", tool: "note"}
	body := s.encode()
	key := f.ep.approval.keys[slices.IndexFunc(f.ep.approval.keys, func(k derivedKey) bool { return k.id == s.kid })]
	return base64.RawURLEncoding.EncodeToString(append(body, mac(key.state, enc(body, g.trusted(path, principal)))...))
}

// TestApprovalState tampers with every byte, the encoding and the times.
func TestApprovalState(t *testing.T) {
	f := newAFX(t, afxConfig{})
	ch := f.ask(acall{tool: "note"})
	raw, err := base64.RawURLEncoding.DecodeString(ch.state)
	if err != nil {
		t.Fatal(err)
	}
	for i := range raw {
		forged := slices.Clone(raw)
		forged[i] ^= 0x01
		bad := ch
		bad.state = base64.RawURLEncoding.EncodeToString(forged)
		f.redeem(acall{tool: "note"}, bad, accept(ch))
		if got := f.last().Approval; got != ApprovalMalformed && got != ApprovalUnverified {
			t.Errorf("byte %d: step %v", i, got)
		}
	}
	for name, encoded := range map[string]string{
		"truncated":         ch.state[:len(ch.state)-4],
		"padded":            ch.state + "=",
		"standard base64":   strings.NewReplacer("-", "+", "_", "/").Replace(ch.state) + "+",
		"oversize":          strings.Repeat("A", maxStateChars+1),
		"version 2":         base64.RawURLEncoding.EncodeToString(append([]byte{2}, raw[1:]...)),
		"trailing byte":     base64.RawURLEncoding.EncodeToString(append(slices.Clone(raw), 0)),
		"empty key ID":      base64.RawURLEncoding.EncodeToString(append([]byte{1, 0}, raw[2:]...)),
		"non-canonical b64": ch.state[:len(ch.state)-1] + string(ch.state[len(ch.state)-1]^1),
	} {
		bad := ch
		bad.state = encoded
		f.redeem(acall{tool: "note"}, bad, accept(ch))
		if got := f.last().Approval; got != ApprovalMalformed && got != ApprovalUnverified {
			t.Errorf("%s: step %v", name, got)
		}
	}
	// Unknown key ID with a valid shape.
	if s, ok := decodeState(ch.state); ok {
		s.kid = "zz"
		bad := ch
		bad.state = base64.RawURLEncoding.EncodeToString(append(s.encode(), s.outer...))
		f.redeem(acall{tool: "note"}, bad, accept(ch))
		if got := f.last().Approval; got != ApprovalUnverified {
			t.Errorf("unknown key: %v", got)
		}
	}

	// Times, on the fixture's clock, under the default lifetime.
	const t0, ttl = 1_900_000_000, 300
	principal := "issuer subject org client"
	for _, tc := range []struct {
		name   string
		at     int64
		mutate func(*state)
		step   ApprovalStep
	}{
		{"just in time", t0 + ttl - 1, nil, ApprovalGranted},
		{"exact expiry", t0 + ttl, nil, ApprovalExpired},
		{"issued 30 s ahead", t0 - approvalSkew, nil, ApprovalGranted},
		{"issued 31 s ahead", t0 - approvalSkew - 1, nil, ApprovalExpired},
		{"lifetime 301 s", t0, func(s *state) { s.expires++ }, ApprovalExpired},
		{"lifetime 299 s", t0, func(s *state) { s.expires-- }, ApprovalExpired},
		{"inverted", t0, func(s *state) { s.issued, s.expires = s.expires, s.issued }, ApprovalExpired},
		{"overflowing", t0, func(s *state) { s.issued, s.expires = ^uint64(0)-100, ttl-101 }, ApprovalExpired},
		{"renewed", t0 + ttl + 10, func(s *state) { s.issued, s.expires = t0+ttl, t0+2*ttl }, ApprovalMismatch},
	} {
		f.clock.Store(t0)
		ch := f.ask(acall{tool: "note"})
		if tc.mutate != nil {
			ch.state = f.reseal(ch.state, "/notes", principal, tc.mutate)
		}
		f.clock.Store(tc.at)
		f.redeem(acall{tool: "note"}, ch, accept(ch))
		if got := f.last().Approval; got != tc.step {
			t.Errorf("%s: step %v, want %v", tc.name, got, tc.step)
		}
	}
	// A slow Prepare crosses the expiry: the check before Commit refuses.
	f.clock.Store(t0)
	ch = f.ask(acall{tool: "note"})
	f.sink.plan = func(context.Context, noteIn) (WritePlan[noteOut], error) {
		f.clock.Store(t0 + ttl)
		f.sink.plan = nil
		return f.sink.prepare(context.Background(), noteIn{Text: "hello"})
	}
	f.clock.Store(t0 + 10)
	if r := f.redeem(acall{tool: "note"}, ch, accept(ch)); f.last().Approval != ApprovalExpired || r.literal() != litInvalid {
		t.Errorf("slow prepare: %v %s", f.last().Approval, r.body)
	}
	if _, c := f.sink.counts(); c != 2 {
		t.Errorf("%d commits, want 2", c)
	}
}

// TestApprovalLifetime: a configured lifetime replaces the default at both
// ends, and a state minted under another lifetime is refused.
func TestApprovalLifetime(t *testing.T) {
	const t0, ttl = 1_900_000_000, 48 * 60 * 60
	f := newAFX(t, afxConfig{lifetime: 48 * time.Hour})
	for _, tc := range []struct {
		name   string
		at     int64
		mutate func(*state)
		step   ApprovalStep
	}{
		{"just in time", t0 + ttl - 1, nil, ApprovalGranted},
		{"exact expiry", t0 + ttl, nil, ApprovalExpired},
		{"default lifetime", t0, func(s *state) { s.expires = s.issued + 300 }, ApprovalExpired},
	} {
		f.clock.Store(t0)
		ch := f.ask(acall{tool: "note"})
		if tc.mutate != nil {
			ch.state = f.reseal(ch.state, "/notes", "issuer subject org client", tc.mutate)
		}
		f.clock.Store(tc.at)
		f.redeem(acall{tool: "note"}, ch, accept(ch))
		if got := f.last().Approval; got != tc.step {
			t.Errorf("%s: step %v, want %v", tc.name, got, tc.step)
		}
	}
}

// TestApprovalContextDone: a context that ended before Commit refuses.
func TestApprovalContextDone(t *testing.T) {
	sink := &noteSink{}
	b := New(Options{})
	ep, err := b.Endpoint("direct", EndpointOptions{Implementation: mcp.Implementation{Name: "d"}, Access: Protected(passThrough, "test"),
		Instructions: instructions(t), Writes: &WritePolicy{Authorize: allowWrites, Approval: &Approval{Audience: "a", Epoch: "1",
			Keys: []ApprovalKey{approvalKey1}, Question: noteQuestion, Principal: func(context.Context) (string, error) { return "p", nil },
			TrustClient: func(context.Context) error { return nil }}}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := prepareWrite(ep, sink.tool("note", "Save a note"), nil)
	if err == nil {
		err = p.hook().finish()
	}
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), routeKey{}, "/direct")
	meta := mcp.Meta{"io.modelcontextprotocol/protocolVersion": approvalRevision, "io.modelcontextprotocol/clientCapabilities": formCaps}
	params := &mcp.CallToolParamsRaw{Name: "note", Arguments: json.RawMessage(`{"text":"hello"}`), Meta: meta}
	res, _ := p.handler(ctx, &mcp.CallToolRequest{Params: params})
	ch := challenge{state: res.RequestState}
	for id := range res.InputRequests {
		ch.id = id
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	retry := *params
	retry.RequestState = res.RequestState
	retry.InputResponses = mcp.InputResponseMap{ch.id: &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}}
	res, _ = p.handler(done, &mcp.CallToolRequest{Params: &retry})
	if _, c := sink.counts(); c != 0 || !res.IsError || res.Content[0].(*mcp.TextContent).Text != litInvalid {
		t.Errorf("a done context: %d commits, %+v", c, res)
	}
	res, _ = p.handler(ctx, &mcp.CallToolRequest{Params: &retry})
	if _, c := sink.counts(); c != 1 || res.IsError {
		t.Errorf("a live context: %d commits", c)
	}
	// Without a route, nothing is asked.
	res, _ = p.handler(context.Background(), &mcp.CallToolRequest{Params: params})
	if !res.IsError || res.Content[0].(*mcp.TextContent).Text != litUnavailable {
		t.Errorf("no route: %+v", res)
	}
}

// TestApprovalArguments: the strict argument rules, on the scanner and
// through the gate. Some spellings never reach the tool: the SDK refuses a
// message it cannot decode (a trailing value, a float64 overflow) before the
// boundary; those are checked on the scanner alone.
func TestApprovalArguments(t *testing.T) {
	nested := func(depth int) string {
		return `{"text":"x","extra":` + strings.Repeat("[", depth-1) + strings.Repeat("]", depth-1) + `}`
	}
	f := newAFX(t, afxConfig{})
	for _, tc := range []struct {
		name, args string
		scanner    bool // the scanner accepts it
		wire       bool // it reaches the gate over HTTP
	}{
		{"plain", `{"text":"x"}`, true, true},
		{"nested duplicate", `{"text":"x","draft":{"route":"a"},"draft":{"term":"y"}}`, false, true},
		{"duplicate", `{"text":"x","text":"y"}`, false, true},
		{"escaped duplicate", `{"text":"x","\u0074ext":"y"}`, false, true},
		{"deep duplicate", `{"text":"x","extra":[{"a":1,"a":2}]}`, false, true},
		{"invalid UTF-8", "{\"text\":\"\xff\"}", false, true},
		{"lone high surrogate", `{"text":"\ud800"}`, false, true},
		{"lone low surrogate", `{"text":"\udc00"}`, false, true},
		{"high surrogate then letter", `{"text":"\ud800\u0041"}`, false, true},
		{"surrogate pair", `{"text":"\ud83d\ude00"}`, true, true},
		{"raw control", "{\"text\":\"a\tb\"}", false, false},
		{"trailing value", `{"text":"x"} {}`, false, false},
		{"depth 64", nested(64), true, true},
		{"depth 65", nested(65), false, true},
		{"exponent 1024", `{"text":"x","extra":0e1024}`, true, true},
		{"exponent -1024", `{"text":"x","extra":0e-1024}`, true, true},
		{"underflow at -1024", `{"text":"x","extra":1e-1024}`, true, true},
		{"exponent +1024 padded", `{"text":"x","extra":0E+0001024}`, true, true},
		{"exponent 1025", `{"text":"x","extra":0e1025}`, false, true},
		{"exponent -1025", `{"text":"x","extra":1e-1025}`, false, true},
		{"huge negative exponent", `{"text":"x","extra":1e-999999}`, false, true},
		{"overflowing exponent", `{"text":"x","extra":1e99999999999999999999999}`, false, false},
		{"token 128 bytes", `{"text":"x","extra":0.5` + strings.Repeat("0", 125) + `}`, true, true},
		{"token 129 bytes", `{"text":"x","extra":0.5` + strings.Repeat("0", 126) + `}`, false, true},
		{"inexact 1e127", `{"text":"x","extra":1` + strings.Repeat("0", 127) + `}`, true, true},
		{"beyond int64 for an int64", `{"text":"x","n":9223372036854775808}`, true, true},
		{"float for an integer", `{"text":"x","n":1.5}`, true, true},
		{"unknown property", `{"text":"x","Text":"y"}`, true, true},
		{"leading zero", `{"text":"x","extra":01}`, false, false},
	} {
		if got := checkArguments([]byte(tc.args)) == nil; got != tc.scanner {
			t.Errorf("%s: scanner accepted=%v", tc.name, got)
		}
		if !tc.wire {
			continue
		}
		r := f.do(acall{tool: "note", caps: formCaps, args: tc.args})
		_, asked := r.challenge()
		// The scanner's bounds come first; exactness, the schema and the typed
		// decode refuse the rest.
		wantAsked := tc.scanner && !slices.Contains([]string{"beyond int64 for an int64", "float for an integer", "unknown property",
			"underflow at -1024", "inexact 1e127"}, tc.name)
		if asked != wantAsked || (!asked && r.literal() != "The arguments are invalid." && r.code == 0) {
			t.Errorf("%s: asked=%v %.300s", tc.name, asked, r.body)
		}
	}
	if _, c := f.sink.counts(); c != 0 {
		t.Errorf("%d commits", c)
	}
	if err := checkArguments(bytes.Repeat([]byte(" "), maxApprovalArguments+1)); err == nil {
		t.Error("over 64 KiB accepted")
	}
	// Every number in the tree is exact, or the tree is refused.
	for _, raw := range []string{`{"d":1e400}`, `{"d":1e-400}`, `{"d":0.1}`, `{"d":[1,18446744073709551616]}`, `{"d":1.0000000000000000001}`} {
		if tree, err := exactTree([]byte(raw)); err == nil {
			t.Errorf("an inexact number was accepted: %s → %v", raw, tree)
		}
	}
	tree, err := exactTree([]byte(`{"a":9007199254740993,"b":18446744073709551615,"c":1.5,"d":-0,"e":1e0,"f":2.5e-1}`))
	if m, _ := tree.(map[string]any); err != nil || m["a"] != int64(9007199254740993) || m["b"] != uint64(18446744073709551615) ||
		m["c"] != 1.5 || m["d"] != int64(0) || m["e"] != int64(1) || m["f"] != 0.25 {
		t.Errorf("exact tree: %#v %v", tree, err)
	}
}

// TestApprovalPlanAndDisplay: plans outside the rules answer the fallback and
// PackFailed(ErrApprovalPlan); the fence and the title escaping hold.
func TestApprovalPlanAndDisplay(t *testing.T) {
	f := newAFX(t, afxConfig{implTitle: strings.Repeat("<", 3_000)})
	ok := func(context.Context) (noteOut, error) { return noteOut{}, nil }
	for _, tc := range []struct {
		name string
		plan WritePlan[noteOut]
		ok   bool
	}{
		{"valid", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "t", Commit: ok}, true},
		{"no commit", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "t"}, false},
		{"blank domain", WritePlan[noteOut]{Domain: " ", Canonical: []byte("c"), Text: "t", Commit: ok}, false},
		{"domain 257 bytes", WritePlan[noteOut]{Domain: strings.Repeat("d", 257), Canonical: []byte("c"), Text: "t", Commit: ok}, false},
		{"empty canonical", WritePlan[noteOut]{Domain: "d", Text: "t", Commit: ok}, false},
		{"canonical 32 KiB", WritePlan[noteOut]{Domain: "d", Canonical: make([]byte, 32<<10), Text: "t", Commit: ok}, true},
		{"canonical 32 KiB + 1", WritePlan[noteOut]{Domain: "d", Canonical: make([]byte, 32<<10+1), Text: "t", Commit: ok}, false},
		{"text 8 KiB", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: strings.Repeat("t", 8<<10), Commit: ok}, true},
		{"text 8 KiB + 1", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: strings.Repeat("t", 8<<10+1), Commit: ok}, false},
		{"blank text", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "\n", Commit: ok}, false},
		{"bidi in text", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "a\u202eb", Commit: ok}, false},
		{"isolate in text", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "a\u2066b", Commit: ok}, false},
		{"line separator", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "a\u2028b", Commit: ok}, false},
		{"escape", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "a\x1bb", Commit: ok}, false},
		{"C1", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "a\u0085b", Commit: ok}, false},
		{"invalid UTF-8", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "a\xffb", Commit: ok}, false},
		{"tab and newline", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: "a\tb\nc", Commit: ok}, true},
		{"fence growth over 16 KiB", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: strings.Repeat("`", 8<<10), Commit: ok}, false},
		{"escaped result over 64 KiB", WritePlan[noteOut]{Domain: "d", Canonical: []byte("c"), Text: strings.Repeat("<", 8<<10), Commit: ok}, false},
	} {
		f.sink.plan = func(context.Context, noteIn) (WritePlan[noteOut], error) { return tc.plan, nil }
		f.mu.Lock()
		f.packs = nil
		f.mu.Unlock()
		r := f.do(acall{tool: "note", caps: formCaps})
		_, asked := r.challenge()
		refused := r.literal() == noteFallback && len(f.packs) == 1 && errors.Is(f.packs[0].Err, ErrApprovalPlan)
		if asked != tc.ok || (!tc.ok && !refused) {
			t.Errorf("%s: asked=%v packs=%v %.200s", tc.name, asked, f.packs, r.body)
		}
	}
	f.sink.plan = nil
	for _, tc := range []struct{ text, fence string }{{"no ticks", "```"}, {"a ``` b", "````"}, {"x ```````", "````````"}} {
		if got := fenced(tc.text); got != tc.fence+"\n"+tc.text+"\n"+tc.fence {
			t.Errorf("fenced(%q) = %q", tc.text, got)
		}
	}
	for title, want := range map[string]string{
		"<!--":              `\<\!\-\-`,
		"[x](javascript:1)": `\[x\]\(javascript\:1\)`,
		"![i](u)":           `\!\[i\]\(u\)`,
		"```":               "\\`\\`\\`",
		`a\b & c`:           `a\\b \& c`,
		"Æøå *bold*":        `Æøå \*bold\*`,
	} {
		if got := escapeTitle(title); got != want {
			t.Errorf("escapeTitle(%q) = %q, want %q", title, got, want)
		}
	}
}

// TestApprovalTitleAttacks: a title that would open raw HTML or Markdown is
// shown literally, and the body stays inside its fence.
func TestApprovalTitleAttacks(t *testing.T) {
	for _, title := range []string{"<!--", "<script>x</script>", "[link](https://evil.example)", "![img](https://evil.example/x.png)", "```", "# Heading"} {
		f := newAFX(t, afxConfig{title: title})
		ch := f.ask(acall{tool: "note"})
		head, body, ok := strings.Cut(ch.message, "\n\n")
		if !ok || head != escapeTitle(title) || !strings.HasPrefix(body, "```\nText: hello") || !strings.HasSuffix(body, "\n```") {
			t.Errorf("title %q: message %q", title, ch.message)
		}
	}
}

func registrationApproval() *Approval {
	return &Approval{Audience: "a", Epoch: "1", Keys: []ApprovalKey{approvalKey1}, Question: noteQuestion,
		Principal: func(context.Context) (string, error) { return "p", nil }, TrustClient: func(context.Context) error { return nil }}
}

// TestApprovalRegistration: the declaration and policy gates.
func TestApprovalRegistration(t *testing.T) {
	sink := &noteSink{}
	endpoint := func(a *Approval) (*Endpoint, error) {
		return New(Options{}).Endpoint("e", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: Protected(passThrough, "t"),
			Instructions: instructions(t), Writes: &WritePolicy{Authorize: allowWrites, Approval: a}})
	}
	for name, mutate := range map[string]func(*Approval){
		"blank audience":    func(a *Approval) { a.Audience = " " },
		"long audience":     func(a *Approval) { a.Audience = strings.Repeat("a", 257) },
		"blank epoch":       func(a *Approval) { a.Epoch = "" },
		"long epoch":        func(a *Approval) { a.Epoch = strings.Repeat("e", 129) },
		"no keys":           func(a *Approval) { a.Keys = nil },
		"five keys":         func(a *Approval) { a.Keys = slices.Repeat([]ApprovalKey{approvalKey1}, 5) },
		"bad key ID":        func(a *Approval) { a.Keys = []ApprovalKey{{ID: "k 1", Secret: approvalKey1.Secret}} },
		"long key ID":       func(a *Approval) { a.Keys = []ApprovalKey{{ID: strings.Repeat("k", 33), Secret: approvalKey1.Secret}} },
		"short secret":      func(a *Approval) { a.Keys = []ApprovalKey{{ID: "k", Secret: make([]byte, 31)}} },
		"long secret":       func(a *Approval) { a.Keys = []ApprovalKey{{ID: "k", Secret: make([]byte, 65)}} },
		"repeated ID":       func(a *Approval) { a.Keys = []ApprovalKey{approvalKey1, {ID: "k1", Secret: approvalKey2.Secret}} },
		"repeated secret":   func(a *Approval) { a.Keys = []ApprovalKey{approvalKey1, {ID: "k2", Secret: approvalKey1.Secret}} },
		"no principal":      func(a *Approval) { a.Principal = nil },
		"no trust":          func(a *Approval) { a.TrustClient = nil },
		"two-line question": func(a *Approval) { a.Question = "a\nb" },
		"long question":     func(a *Approval) { a.Question = strings.Repeat("q", 257) },
		"bidi question":     func(a *Approval) { a.Question = "q\u202e" },
		"negative lifetime": func(a *Approval) { a.Lifetime = -time.Minute },
		"short lifetime":    func(a *Approval) { a.Lifetime = time.Minute - time.Second },
		"long lifetime":     func(a *Approval) { a.Lifetime = 7*24*time.Hour + time.Second },
		"fractional second": func(a *Approval) { a.Lifetime = time.Minute + time.Millisecond },
	} {
		a := registrationApproval()
		mutate(a)
		if _, err := endpoint(a); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	a256 := registrationApproval()
	a256.Question = strings.Repeat("q", 256)
	if _, err := endpoint(a256); err != nil {
		t.Errorf("a 256-byte question: %v", err)
	}
	for _, l := range []time.Duration{time.Minute, 7 * 24 * time.Hour} {
		a := registrationApproval()
		a.Lifetime = l
		if _, err := endpoint(a); err != nil {
			t.Errorf("lifetime %v: %v", l, err)
		}
	}
	if _, err := New(Options{}).Endpoint("e", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: PublicReadOnly("open"),
		Instructions: instructions(t), Writes: &WritePolicy{Authorize: allowWrites, Approval: registrationApproval()}}); err == nil {
		t.Error("approval on a public endpoint")
	}

	// Keys are copied: changing the caller's secret changes nothing.
	a := registrationApproval()
	secret := slices.Clone(approvalKey1.Secret)
	a.Keys = []ApprovalKey{{ID: "k1", Secret: secret}}
	ep, err := endpoint(a)
	if err != nil {
		t.Fatal(err)
	}
	before := slices.Clone(ep.approval.keys[0].state)
	secret[0] ^= 0xff
	if !bytes.Equal(before, ep.approval.keys[0].state) {
		t.Error("the key ring follows the caller's slice")
	}

	both := sink.tool("note", "Save")
	both.Handle = func(context.Context, *mcp.CallToolRequest, noteIn) (noteOut, error) { return noteOut{}, nil }
	if err := AddWriteTool(ep, both); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Errorf("Handle and Prepare: %v", err)
	}
	if err := AddWriteTool(ep, submit("handle", new([]string))); err == nil {
		t.Error("a Handle write on an approval endpoint")
	}
	plain := writeEndpoint(t, New(Options{}), ProfileDefault, allowWrites)
	if err := AddWriteTool(plain, sink.tool("note", "Save")); err == nil {
		t.Error("a Prepare write without Approval")
	}
	noSummary := sink.tool("note", "Save")
	noSummary.Failures.Ordered = noSummary.Failures.Ordered[1:]
	if err := AddWriteTool(ep, noSummary); err == nil {
		t.Error("a direct write without an Unavailable summary")
	}
	keyed := sink.tool("note", "Save")
	keyed.Failures.Ordered[1].Key = "k"
	if err := AddWriteTool(ep, keyed); err == nil {
		t.Error("a keyed Declined summary")
	}
	for _, title := range []string{"Two\nlines", strings.Repeat("t", 1025), "bidi \u202e"} {
		if err := AddWriteTool(ep, sink.tool("t", title)); err == nil {
			t.Errorf("title %.12q accepted", title)
		}
	}
	if err := AddWriteTool(ep, sink.tool("note", strings.Repeat("t", 1024))); err != nil {
		t.Errorf("a 1 KiB title: %v", err)
	}

	// A package: module summaries never answer; refused atomically.
	var registered []string
	b := New(Options{Observer: Observer{Registered: func(tool string) { registered = append(registered, tool) }}})
	pep, err := b.Endpoint("p", EndpointOptions{Implementation: mcp.Implementation{Name: "p"}, Access: Protected(passThrough, "t"),
		Instructions: instructions(t), Writes: &WritePolicy{Authorize: allowWrites, Approval: registrationApproval()}})
	if err != nil {
		t.Fatal(err)
	}
	pkg := Package{Name: "pk", Owner: Owner{Team: "T", Contact: "t@example.com"}, Tools: []Tool{Write(sink.tool("pk.note", "Save"))}}
	if err := pep.AddPackage(pkg, HostPolicy{AllowWrites: true}); err == nil {
		t.Error("a package without host approval summaries")
	}
	mixed := Package{Name: "mixed", Owner: pkg.Owner, Tools: []Tool{Write(sink.tool("m.note", "Save")), Write(psubmit("m.handle", new([]string)))}}
	if err := pep.AddPackage(mixed, HostPolicy{AllowWrites: true, Failures: approvalSummaries()}); err == nil {
		t.Error("a mixed package on an approval endpoint")
	}
	var infos []ToolInfo
	if err := pep.AddPackage(pkg, HostPolicy{AllowWrites: true, Failures: approvalSummaries(),
		Admit: func(_ PackageInfo, i []ToolInfo) error { infos = i; return nil }}); err != nil {
		t.Fatal(err)
	}
	if len(registered) != 1 || len(infos) != 1 || !infos[0].RequiresApproval || !pep.Catalog()[0].RequiresApproval || !pkg.Tools[0].RequiresApproval() {
		t.Errorf("registered %v infos %+v", registered, infos)
	}
	if p, _ := sink.counts(); p != 0 {
		t.Errorf("registration prepared %d plans", p)
	}
}

func TestChangeAdmission(t *testing.T) {
	// Endpoint permissions can span registrations. Package permissions
	// must match the current package even if the endpoint still lists a removed tool.
	changes := map[string]WriteEffect{"edit": Update, "pk.trash": SoftDelete, "pk.removed": Update}
	opts := EndpointOptions{Implementation: mcp.Implementation{Name: "p"}, Access: Protected(passThrough, "t"),
		Instructions: instructions(t), Writes: &WritePolicy{Authorize: allowWrites, AllowedChanges: changes}}
	legacy, err := New(Options{}).Endpoint("p", opts)
	if err != nil {
		t.Fatal(err)
	}
	handle := submit("edit", new([]string))
	handle.Effect = Update
	if err := AddWriteTool(legacy, handle); err == nil {
		t.Fatal("admitted an update with only Handle")
	}
	opts.Writes.Approval = registrationApproval()
	ep, err := New(Options{}).Endpoint("p", opts)
	if err != nil {
		t.Fatal(err)
	}
	changes["edit"] = "purge"
	if _, err := New(Options{}).Endpoint("p", opts); err == nil {
		t.Fatal("accepted an unknown effect in the endpoint policy")
	}
	sink := &noteSink{}
	for _, denied := range []struct {
		name   string
		effect WriteEffect
	}{{"unlisted", Update}, {"edit", Additive}, {"edit", SoftDelete}, {"edit", "purge"}} {
		w := sink.tool(denied.name, "Edit")
		w.Effect = denied.effect
		if err := AddWriteTool(ep, w); err == nil {
			t.Fatalf("admitted %q with effect %q", denied.name, denied.effect)
		}
	}
	w := sink.tool("edit", "Edit")
	w.Effect = Update
	w.Tool.Annotations = &mcp.ToolAnnotations{DestructiveHint: new(false)}
	if err := AddWriteTool(ep, w); err == nil {
		t.Fatal("accepted destructiveHint false on an update")
	}
	w.Tool.Annotations = nil
	if err := AddWriteTool(ep, w); err != nil {
		t.Fatalf("endpoint did not freeze permissions: %v", err)
	}

	trash := sink.tool("pk.trash", "Remove")
	trash.Effect = SoftDelete
	trash.Tool.Annotations = &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(false)}
	pkg := Package{Name: "pk", Owner: Owner{Team: "T", Contact: "t@example.com"},
		Tools: []Tool{Write(sink.tool("pk.add", "Save")), Write(trash)}}
	h := HostPolicy{AllowWrites: true, Failures: approvalSummaries()}
	h.Admit = func(PackageInfo, []ToolInfo) error {
		t.Fatalf("invalid package permissions reached Admit: %v", h.AllowedChanges)
		return nil
	}
	for _, allowed := range []map[string]WriteEffect{
		nil,
		{"pk.trash": Update},
		{"pk.trash": SoftDelete, "pk.removed": Update},
	} {
		h.AllowedChanges = allowed
		if err := ep.AddPackage(pkg, h); err == nil || len(ep.Catalog()) != 1 {
			t.Fatalf("package with permissions %v was not refused atomically: %v", allowed, err)
		}
	}
	h.AllowedChanges = map[string]WriteEffect{"pk.trash": SoftDelete}
	h.Admit = func(_ PackageInfo, infos []ToolInfo) error {
		if i := infos[1]; i.Effect != SoftDelete || !i.RequiresApproval || i.ReadOnly || i.OpenWorld || i.Idempotent {
			t.Errorf("admitted deletion: %+v", i)
		}
		return nil
	}
	if err := ep.AddPackage(pkg, h); err != nil {
		t.Fatal(err)
	}
	want := []WriteEffect{Update, Additive, SoftDelete}
	entries := ep.Catalog()
	if len(entries) != len(want) {
		t.Fatalf("catalog has %d entries, want %d", len(entries), len(want))
	}
	for i, e := range entries {
		a := e.Tool.Annotations
		if e.Effect != want[i] || !e.RequiresApproval || a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint != (want[i] != Additive) {
			t.Errorf("catalog entry %d: %+v annotations %+v", i, e, a)
		}
	}
}

// TestApprovalReplay: the stateless limits the ADR states. An accepted retry
// can be replayed until expiry, each time authorised again; a decline does
// not revoke the challenge.
func TestApprovalReplay(t *testing.T) {
	f := newAFX(t, afxConfig{})
	ch := f.ask(acall{tool: "note"})
	f.redeem(acall{tool: "note"}, ch, map[string]any{ch.id: map[string]any{"action": "decline"}})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { f.redeem(acall{tool: "note"}, ch, accept(ch)) })
	}
	wg.Wait()
	writes := strings.Count(fmt.Sprint(f.trace), "write note")
	if _, c := f.sink.counts(); c != 4 || writes != 6 {
		t.Errorf("%d commits, %d authorisations", c, writes)
	}
	a, b := f.ask(acall{tool: "note"}), f.ask(acall{tool: "note"})
	if a.state == b.state || a.id == b.id {
		t.Error("two challenges for the same content are equal")
	}
}

// TestApprovalFailures: errors and panics before and after Commit.
func TestApprovalFailures(t *testing.T) {
	for _, issuer := range []bool{true, false} {
		f := newAFX(t, afxConfig{noIssuer: !issuer})
		for _, tc := range []struct {
			text, lit string
			step      ApprovalStep
			started   bool
			recovered bool
			round     int // the round that fails
		}{
			{"invalid", litBad, ApprovalNone, false, false, 1},
			{"reserved", noteFallback, ApprovalNone, false, false, 1},
			{"panic-prepare", noteFallback, ApprovalNone, false, true, 1},
			{"commit-fail", litBad, ApprovalGranted, true, false, 2},
			{"commit-reserved", noteFallback, ApprovalGranted, true, false, 2},
			{"commit-panic", noteFallback, ApprovalGranted, true, true, 2},
			{"large", litTooLarge, ApprovalGranted, true, false, 2},
		} {
			args := `{"text":"` + tc.text + `"}`
			r := f.do(acall{tool: "note", caps: formCaps, args: args})
			if tc.round == 2 {
				ch, _ := r.challenge()
				r = f.redeem(acall{tool: "note", args: args}, ch, accept(ch))
			}
			last := f.last()
			f.mu.Lock()
			recovered := len(f.recs) > 0
			f.recs = nil
			f.mu.Unlock()
			if r.literal() != tc.lit || last.Approval != tc.step || last.HandlerStarted != tc.started || recovered != tc.recovered {
				t.Errorf("issuer %v, %s: %q %+v recovered=%v", issuer, tc.text, r.literal(), last, recovered)
			}
			if issuer && !strings.HasSuffix(string(r.result["content"]), `[event_id: `+last.EventID+`]"}]`) {
				t.Errorf("%s: no suffix: %s", tc.text, r.result["content"])
			}
		}
	}
}

// TestApprovalPackingAfterCommit: a receipt that fails to encode after the
// save, with an error matching an approval class (and "too large"), answers
// the unknown-outcome fallback, never a pre-effect literal.
func TestApprovalPackingAfterCommit(t *testing.T) {
	for _, profile := range []Profile{ProfileDefault, ProfileM365} {
		for _, tool := range []string{"note", "pk.note"} {
			f := newAFX(t, afxConfig{profile: profile})
			for text, want := range packErrors {
				c := acall{tool: tool, args: `{"text":"` + text + `"}`}
				_, before := f.sink.counts()
				ch := f.ask(c)
				r := f.redeem(c, ch, accept(ch))
				last := f.last()
				f.mu.Lock()
				packs := slices.Clone(f.packs)
				f.packs = nil
				f.mu.Unlock()
				_, after := f.sink.counts()
				suffix := `\n[event_id: ` + last.EventID + `]"}]`
				if after != before+1 || r.literal() != noteFallback || last.Approval != ApprovalGranted || !last.HandlerStarted ||
					len(packs) != 1 || !errors.Is(packs[0].Err, want) || !strings.HasSuffix(string(r.result["content"]), suffix) {
					t.Errorf("%s %s %s: commits %d→%d literal %q %+v packs %v content %s", profile.name(), tool, text, before, after,
						r.literal(), last, packs, r.result["content"])
				}
			}
		}
	}
}

// expInt is an integer whose decoder accepts any number spelling, as a
// module's custom decoder may: it relies on the kit's validation.
type expInt int64

func (n *expInt) UnmarshalJSON(b []byte) error {
	f, err := strconv.ParseFloat(string(b), 64)
	*n = expInt(f)
	return err
}

type numbersIn struct {
	N expInt  `json:"n,omitempty"`
	F float64 `json:"f,omitempty"`
	U uint64  `json:"u,omitempty"`
	I int64   `json:"i,omitempty"`
}

// TestApprovalExactNumbers: a number is accepted only when it is exact as an
// int64, a uint64 or a float64; every other number answers the invalid
// argument text before Prepare.
func TestApprovalExactNumbers(t *testing.T) {
	var prepares, commits atomic.Int64
	b := New(Options{})
	ep, err := b.Endpoint("numbers", EndpointOptions{Implementation: mcp.Implementation{Name: "numbers"}, Access: Protected(passThrough, "test"),
		Instructions: instructions(t), Writes: &WritePolicy{Authorize: allowWrites, Approval: &Approval{Audience: "a", Epoch: "1",
			Question: noteQuestion, Keys: []ApprovalKey{approvalKey1}, Principal: func(context.Context) (string, error) { return "p", nil },
			TrustClient: func(context.Context) error { return nil }}}})
	if err != nil {
		t.Fatal(err)
	}
	err = AddWriteTool(ep, WriteTool[numbersIn, noteOut]{Tool: &mcp.Tool{Name: "numbers", Title: "Save numbers"},
		Output:   output.Policy{MaxEnvelopeBytes: 1024, MaxStringBytes: 256},
		Failures: Failures{Fallback: noteFallback, Ordered: append(approvalSummaries(), Summary{Class: output.ErrInvalidArgument, Text: "invalid"})},
		Prepare: func(_ context.Context, in numbersIn) (WritePlan[noteOut], error) {
			prepares.Add(1)
			text := fmt.Sprintf("n=%d f=%v u=%d i=%d", in.N, in.F, in.U, in.I)
			return WritePlan[noteOut]{Domain: "numbers/v1", Canonical: []byte(text), Text: text, Commit: func(context.Context) (noteOut, error) {
				commits.Add(1)
				return noteOut{Saved: text}, nil
			}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	h, err := b.Handler(HTTPOptions{Routes: []Route{{Path: "/numbers", Endpoint: ep}}, BodyBytes: 1 << 20, WriteDeadline: time.Minute,
		Limiter: httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute), Subject: func(context.Context) (string, bool) { return "p", true }})
	if err != nil {
		t.Fatal(err)
	}
	f := &afx{t: t, h: h, path: "/numbers"}
	for _, args := range []string{`{"n":1.0000000000000000001}`, `{"n":1e-400}`, `{"f":0.1}`, `{"f":1e-400}`,
		`{"u":123456789012345678901234567890}`, `{"i":-9223372036854775809}`} {
		r := f.do(acall{tool: "numbers", caps: formCaps, args: args})
		if r.literal() != "invalid" || prepares.Load() != 0 {
			t.Errorf("%s: %d prepares, %s", args, prepares.Load(), r.body)
		}
	}
	// 1e400 overflows the SDK's own decoding of the request: it never reaches
	// the tool. The kit refuses it too, as every other inexact number.
	if r := f.do(acall{tool: "numbers", caps: formCaps, args: `{"f":1e400}`}); r.code == 0 || prepares.Load() != 0 {
		t.Errorf("1e400: %s", r.body)
	}
	for _, s := range []string{"1e400", "1.0000000000000000001", "1e-400", "0.1", "123456789012345678901234567890", "-1e-1024"} {
		if v, err := exactNumber(s); err == nil {
			t.Errorf("exactNumber(%s) = %v", s, v)
		}
	}
	for args, want := range map[string]string{
		`{"n":1e0}`:                  "n=1 f=0 u=0 i=0",
		`{"f":1.5}`:                  "n=0 f=1.5 u=0 i=0",
		`{"f":-0.0,"i":-0}`:          "n=0 f=-0 u=0 i=0",
		`{"i":9007199254740993}`:     "n=0 f=0 u=0 i=9007199254740993",
		`{"u":18446744073709551615}`: "n=0 f=0 u=18446744073709551615 i=0",
		`{"f":0.5e-3,"n":25e-1}`:     "",
	} {
		c := acall{tool: "numbers", args: args}
		r := f.do(acall{tool: "numbers", caps: formCaps, args: args})
		ch, asked := r.challenge()
		if want == "" {
			// 25e-1 is the exact float 2.5: not an integer, so the schema refuses it.
			if asked || r.literal() != "invalid" {
				t.Errorf("%s: %s", args, r.body)
			}
			continue
		}
		if !asked || !strings.HasSuffix(ch.message, "\n```\n"+want+"\n```") {
			t.Errorf("%s: %s", args, r.body)
			continue
		}
		if got := f.redeem(c, ch, accept(ch)).saved(); got != want {
			t.Errorf("%s: saved %q", args, got)
		}
	}
	if commits.Load() != 5 {
		t.Errorf("%d commits, want 5", commits.Load())
	}
}

// exactInt64 and exactUint64 decode any spelling of an integral value
// exactly, as a module's decoder may; they refuse a fraction or an overflow.
type (
	exactInt64  int64
	exactUint64 uint64
)

func (n *exactInt64) UnmarshalJSON(b []byte) error {
	r, ok := new(big.Rat).SetString(string(b))
	if !ok || !r.IsInt() || !r.Num().IsInt64() {
		return errors.New("not an int64")
	}
	*n = exactInt64(r.Num().Int64())
	return nil
}

func (n *exactUint64) UnmarshalJSON(b []byte) error {
	r, ok := new(big.Rat).SetString(string(b))
	if !ok || !r.IsInt() || !r.Num().IsUint64() {
		return errors.New("not a uint64")
	}
	*n = exactUint64(r.Num().Uint64())
	return nil
}

type spellingsIn struct {
	I exactInt64  `json:"i,omitempty"`
	U exactUint64 `json:"u,omitempty"`
	F float64     `json:"f,omitempty"`
}

// TestApprovalIntegerSpellings: a number is classified by its exact value,
// never its spelling. Plain, ".0" and exponent spellings of the same integer
// are eligible alike within int64 and uint64, and refused alike beyond them,
// for exact integer decoders and for a float64 field.
func TestApprovalIntegerSpellings(t *testing.T) {
	var prepares, commits atomic.Int64
	b := New(Options{})
	ep, err := b.Endpoint("spellings", EndpointOptions{Implementation: mcp.Implementation{Name: "spellings"}, Access: Protected(passThrough, "test"),
		Instructions: instructions(t), Writes: &WritePolicy{Authorize: allowWrites, Approval: &Approval{Audience: "a", Epoch: "1",
			Question: noteQuestion, Keys: []ApprovalKey{approvalKey1}, Principal: func(context.Context) (string, error) { return "p", nil },
			TrustClient: func(context.Context) error { return nil }}}})
	if err != nil {
		t.Fatal(err)
	}
	err = AddWriteTool(ep, WriteTool[spellingsIn, noteOut]{Tool: &mcp.Tool{Name: "spellings", Title: "Save numbers"},
		Output:   output.Policy{MaxEnvelopeBytes: 1024, MaxStringBytes: 256},
		Failures: Failures{Fallback: noteFallback, Ordered: append(approvalSummaries(), Summary{Class: output.ErrInvalidArgument, Text: "invalid"})},
		Prepare: func(_ context.Context, in spellingsIn) (WritePlan[noteOut], error) {
			prepares.Add(1)
			text := fmt.Sprintf("i=%d u=%d f=%v", in.I, in.U, in.F)
			return WritePlan[noteOut]{Domain: "spellings/v1", Canonical: []byte(text), Text: text, Commit: func(context.Context) (noteOut, error) {
				commits.Add(1)
				return noteOut{Saved: text}, nil
			}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	h, err := b.Handler(HTTPOptions{Routes: []Route{{Path: "/spellings", Endpoint: ep}}, BodyBytes: 1 << 20, WriteDeadline: time.Minute,
		Limiter: httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute), Subject: func(context.Context) (string, bool) { return "p", true }})
	if err != nil {
		t.Fatal(err)
	}
	f := &afx{t: t, h: h, path: "/spellings"}

	eligible := map[string][]string{
		"i=9007199254740993 u=0 f=0":      {`{"i":9007199254740993}`, `{"i":9007199254740993.0}`, `{"i":9007199254740993e0}`, `{"i":9.007199254740993e15}`, `{"i":90071992547409930e-1}`},
		"i=9223372036854775807 u=0 f=0":   {`{"i":9223372036854775807}`, `{"i":9223372036854775807.0}`, `{"i":9.223372036854775807e18}`},
		"i=-9223372036854775808 u=0 f=0":  {`{"i":-9223372036854775808}`, `{"i":-9223372036854775808.0}`, `{"i":-9.223372036854775808E+18}`},
		"i=0 u=18446744073709551615 f=0":  {`{"u":18446744073709551615}`, `{"u":18446744073709551615.0}`, `{"u":1.8446744073709551615e19}`},
		"i=0 u=0 f=9.007199254740992e+15": {`{"f":9007199254740992}`, `{"f":9007199254740992.0}`, `{"f":9.007199254740992e15}`},
		"i=0 u=0 f=9.223372036854776e+18": {`{"f":9223372036854775808}`, `{"f":9.223372036854775808e18}`},
		"i=0 u=0 f=1.5":                   {`{"f":1.5}`, `{"f":15e-1}`, `{"f":0.15e1}`},
		"i=0 u=0 f=-0":                    {`{"f":-0.0}`, `{"f":-0e5}`},
	}
	want := 0
	for review, spellings := range eligible {
		for _, args := range spellings {
			c := acall{tool: "spellings", args: args}
			r := f.do(acall{tool: "spellings", caps: formCaps, args: args})
			ch, asked := r.challenge()
			if !asked || !strings.HasSuffix(ch.message, "```\n"+review+"\n```") {
				t.Errorf("%s: %s", args, r.body)
				continue
			}
			if got := f.redeem(c, ch, accept(ch)).saved(); got != review {
				t.Errorf("%s: saved %q, want %q", args, got, review)
			}
			want++
		}
	}
	if commits.Load() != int64(want) {
		t.Errorf("%d commits, want %d", commits.Load(), want)
	}

	before := prepares.Load()
	for _, args := range []string{
		`{"i":-9223372036854775809}`, `{"i":-9223372036854775809.0}`, `{"i":-9.223372036854775809e18}`,
		`{"i":9223372036854775808}`, `{"i":9223372036854775808.0}`,
		`{"u":18446744073709551616}`, `{"u":18446744073709551616.0}`, `{"u":18446744073709551616e0}`, `{"u":1.8446744073709551616e19}`,
		`{"f":18446744073709551616}`, `{"f":18446744073709551616.0}`, `{"f":1e20}`, `{"f":-1e20}`, `{"f":2e64}`,
		`{"i":2.5}`, `{"f":0.1}`, `{"f":1.0000000000000000001}`, `{"f":1e-400}`,
	} {
		r := f.do(acall{tool: "spellings", caps: formCaps, args: args})
		if r.literal() != "invalid" || prepares.Load() != before {
			t.Errorf("%s: %d prepares, %s", args, prepares.Load()-before, r.body)
		}
	}

	// A retry with another spelling of the same value does not match.
	c := acall{tool: "spellings", args: `{"i":9007199254740993}`}
	ch := f.ask(c)
	c.args = `{"i":9007199254740993.0}`
	if r := f.redeem(c, ch, accept(ch)); r.literal() != litInvalid || commits.Load() != int64(want) {
		t.Errorf("respelled retry: %s", r.body)
	}
}

// TestApprovalLimits: requests over the body cap or the rate limit never
// reach the gate.
func TestApprovalLimits(t *testing.T) {
	f := newAFX(t, afxConfig{bodyBytes: 512, limiter: httpguard.NewSubjectLimiter(rate.Every(time.Hour), 2, time.Minute)})
	if r := f.do(acall{tool: "note", caps: formCaps, args: `{"text":"` + strings.Repeat("x", 600) + `"}`}); r.status != http.StatusRequestEntityTooLarge {
		t.Errorf("body cap: %d", r.status)
	}
	f.do(acall{tool: "note", caps: formCaps})
	if r := f.do(acall{tool: "note", caps: formCaps}); r.status != http.StatusTooManyRequests {
		t.Errorf("limiter: %d", r.status)
	}
}

// TestRouteContext: Handler sets the configured path innermost, after the
// route's own hooks, with no guard moved.
func TestRouteContext(t *testing.T) {
	var seen []string
	probe := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path, ok := routeFrom(r.Context())
				seen = append(seen, fmt.Sprint(name, " ", path, " ", ok))
				next.ServeHTTP(w, r)
			})
		}
	}
	b := New(Options{})
	ep, err := b.Endpoint("e", EndpointOptions{Implementation: mcp.Implementation{Name: "e"}, Access: PublicReadOnly("open"), Instructions: instructions(t)})
	if err != nil {
		t.Fatal(err)
	}
	var inTool []string
	if err := AddReadTool(ep, ReadTool[in, out]{Tool: &mcp.Tool{Name: "r", Title: "R"}, Output: policy, Failures: failures,
		Handle: func(ctx context.Context, _ *mcp.CallToolRequest, _ in) (out, error) {
			path, ok := routeFrom(ctx)
			inTool = append(inTool, fmt.Sprint(path, " ", ok))
			return out{}, nil
		}}); err != nil {
		t.Fatal(err)
	}
	h, err := b.Handler(HTTPOptions{Routes: []Route{{Path: "/x", Endpoint: ep, BeforeGuards: probe("before"), AfterLimit: probe("after")},
		{Path: "/y", Endpoint: ep}}, BodyBytes: 1 << 16, WriteDeadline: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/x", "/y"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"r","arguments":{"text":"a"}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	if fmt.Sprint(seen) != "[before  false after  false]" || fmt.Sprint(inTool) != "[/x true /y true]" {
		t.Errorf("hooks saw %v, the tool saw %v", seen, inTool)
	}
}

func FuzzCheckArguments(f *testing.F) {
	for _, s := range []string{`{"text":"x"}`, `{"a":{"b":[1,2.5e-3,"😀"]}}`, `{"a":1,"a":2}`, `1e-1025`, `"\ud800"`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if checkArguments(raw) != nil {
			return
		}
		// What passes is one valid JSON value without duplicate names.
		if !json.Valid(raw) {
			t.Fatalf("accepted invalid JSON %q", raw)
		}
		if _, err := exactTree(raw); err != nil && !errors.Is(err, errArguments) {
			t.Fatalf("exact tree: %v", err)
		}
	})
}

func FuzzDecodeState(f *testing.F) {
	f.Add("")
	f.Add(base64.RawURLEncoding.EncodeToString(append([]byte{1, 2, 'k', '1'}, make([]byte, 8+8+16+1+64)...)))
	f.Fuzz(func(t *testing.T, encoded string) {
		s, ok := decodeState(encoded)
		if ok && (len(s.kid) == 0 || len(s.parent) > 128 || len(s.binding) != 32 || len(s.outer) != 32) {
			t.Fatalf("decoded an invalid shape: %+v", s)
		}
	})
}
