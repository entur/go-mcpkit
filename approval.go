package mcpkit

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit/internal/pack"
	"github.com/entur/go-mcpkit/output"
)

// WritePlan is one prepared effect of an approval-required write and the
// content a person approves before it (ADR 0005).
type WritePlan[O any] struct {
	// Domain names the semantic and canonicalisation version and the target
	// (an edition or queue): non-blank, at most 256 bytes.
	Domain string
	// Canonical is a deterministic, complete encoding of the approved
	// proposal: non-empty, at most 32 KiB. It leaves out only incidental
	// metadata the module's contract declares outside the proposal, such as
	// the attempt time or hints. For Update and SoftDelete include identity,
	// expected revision, affected scope and version, operation ID and exact
	// change. For SoftDelete include the trash destination and retention.
	Canonical []byte
	// Text is the review body: a complete, faithful rendering of Canonical
	// and its target, at most 8 KiB of valid UTF-8 with no control character
	// other than LF and TAB, no U+2028/U+2029 and no bidirectional control.
	Text string
	// Commit applies exactly this proposal. It is the only effect, takes
	// no client input and is entered at most once per admitted call. For
	// Update and SoftDelete the store must atomically recheck authority and
	// preconditions, advance the revision and record a unique receipt (ADR 0008).
	Commit func(context.Context) (O, error)
}

// ApprovalKey is one key of an approval key ring.
type ApprovalKey struct {
	// ID matches [A-Za-z0-9._-]{1,32} and is unique in the ring.
	ID string
	// Secret holds 32 to 64 random bytes, used for nothing else.
	Secret []byte
}

// Approval is an endpoint's requirement that every write be approved, in the
// client, for its exact content, before its effect (ADR 0005). The endpoint
// keeps copies of the strings and key bytes; the functions are trusted
// dependencies.
type Approval struct {
	// Audience names the deployment and environment: non-blank, at most 256
	// bytes. Never taken from a request.
	Audience string
	// Epoch is the host's approval-policy version: non-blank, at most 128
	// bytes. Changing it on every replica revokes every challenge issued
	// under the previous epoch.
	Epoch string
	// Keys holds 1 to 4 keys with distinct IDs and secrets. Keys[0] signs;
	// every key verifies. Removing a key revokes only the challenges it
	// signed.
	Keys []ApprovalKey
	// Principal returns the verified identity namespace of the caller
	// (issuer, subject, organisation and OAuth client, unambiguously
	// encoded): non-empty, at most 1 KiB. An error refuses the call.
	Principal func(context.Context) (string, error)
	// TrustClient is the host's decision that this authenticated client's
	// answer counts as approval. It must not rely on clientInfo, User-Agent
	// or arguments. It runs in every round; an error refuses the call.
	TrustClient func(context.Context) error
	// Question labels the approval checkbox: one line of at most 256 bytes,
	// under the same character rules as WritePlan.Text.
	Question string
	// Lifetime is how long a challenge stays valid: zero means 5 minutes;
	// otherwise whole seconds from 1 minute to 7 days. A longer lifetime
	// widens the window in which the same principal can replay an accepted
	// answer, and a rotated-out key must keep verifying for at least it.
	// Changing it refuses the challenges issued under the previous value.
	Lifetime time.Duration
}

var (
	// ErrApprovalUnavailable is the refusal class of a call whose client
	// cannot be asked: the protocol revision or form elicitation is missing,
	// or the principal, route or client trust is refused.
	ErrApprovalUnavailable = errors.New("mcpkit: approval unavailable")
	// ErrApprovalDeclined is the refusal class of a declined, cancelled or
	// unticked approval.
	ErrApprovalDeclined = errors.New("mcpkit: approval declined")
	// ErrApprovalInvalid is the refusal class of approval state that is
	// malformed, unverifiable, expired or does not match the call.
	ErrApprovalInvalid = errors.New("mcpkit: approval invalid")
	// ErrApprovalPlan is PackFailure.Err when a plan, title or question
	// cannot be shown within the approval rules; the fallback answers.
	ErrApprovalPlan = errors.New("mcpkit: invalid approval plan")
)

// ApprovalStep is how far a call got through the approval gate. It describes
// the call; it never proves that a person approved or that a write committed.
type ApprovalStep uint8

const (
	// ApprovalNone: the tool needs no approval, or the call ended before the
	// approval step.
	ApprovalNone ApprovalStep = iota
	// ApprovalRequested: the call returned a challenge; nothing ran after
	// Prepare.
	ApprovalRequested
	// ApprovalUnsupported: the request lacks the protocol revision or form
	// elicitation.
	ApprovalUnsupported
	// ApprovalUntrusted: no principal or route, or TrustClient refused.
	ApprovalUntrusted
	// ApprovalDeclined: declined, cancelled, or the box left unticked.
	ApprovalDeclined
	// ApprovalMalformed: a missing half, bad encoding or size, or a bad
	// answer shape.
	ApprovalMalformed
	// ApprovalUnverified: an unknown key or an outer tag mismatch; not proof
	// of an attack.
	ApprovalUnverified
	// ApprovalExpired: authenticated times out of range, or the round's
	// context ended before Commit.
	ApprovalExpired
	// ApprovalMismatch: the arguments, the plan or the question changed.
	ApprovalMismatch
	// ApprovalGranted: verified acceptance; Commit was entered, which is not
	// proof of persistence.
	ApprovalGranted
)

func (s ApprovalStep) String() string {
	names := [...]string{"none", "requested", "unsupported", "untrusted", "declined", "malformed", "unverified",
		"expired", "mismatch", "granted"}
	if int(s) < len(names) {
		return names[s]
	}
	return fmt.Sprintf("ApprovalStep(%d)", uint8(s))
}

// The approval format's fixed values and bounds (ADR 0005).
const (
	approvalRevision = "2026-07-28"
	approvalTag      = "go-mcpkit/write-approval/v1"
	approvalPrefix   = "mcpkit.approval."
	approvalVersion  = 1
	approvalSkew     = 30 // seconds an issue time may lie in the future

	defaultApprovalLifetime = 5 * time.Minute
	minApprovalLifetime     = time.Minute
	maxApprovalLifetime     = 7 * 24 * time.Hour

	maxApprovalKeys      = 4
	maxKeyIDBytes        = 32
	minSecretBytes       = 32
	maxSecretBytes       = 64
	maxAudienceBytes     = 256
	maxEpochBytes        = 128
	maxPrincipalBytes    = 1 << 10
	maxQuestionBytes     = 256
	maxApprovalTitle     = 1 << 10
	maxDomainBytes       = 256
	maxCanonicalBytes    = 32 << 10
	maxReviewTextBytes   = 8 << 10
	maxMessageBytes      = 16 << 10
	maxControlBytes      = 64 << 10
	maxStateChars        = 512
	maxApprovalArguments = 64 << 10
	maxArgumentDepth     = 64
	maxNumberBytes       = 128
	maxExponent          = 1024
)

// Indexes of the three frozen refusal literals.
const (
	textUnavailable = iota
	textDeclined
	textInvalid
)

// Display and scanning constants.
const (
	lineSeparator      = '\u2028'
	paragraphSeparator = '\u2029'
	minFence           = 3
	firstControlByte   = 0x20 // JSON forbids raw bytes below it in a string
	decimal            = 10
)

// approvalClasses are the three refusal classes, in literal-index order.
func approvalClasses() [3]error {
	return [...]error{ErrApprovalUnavailable, ErrApprovalDeclined, ErrApprovalInvalid}
}

// approvalPolicy is an endpoint's frozen Approval.
type approvalPolicy struct {
	audience, epoch string
	keys            []derivedKey // keys[0] signs
	principal       func(context.Context) (string, error)
	trust           func(context.Context) error
	schema          json.RawMessage // the form's requestedSchema
	ttl             uint64          // seconds, exactly expires − issued
	now             func() time.Time
}

// derivedKey holds one ring key's derived MAC keys; the secret is not kept.
type derivedKey struct {
	id          string
	state, bind []byte
}

// freezeApproval validates a and returns the endpoint's copy.
func freezeApproval(a *Approval) (*approvalPolicy, error) {
	switch {
	case !boundedText(a.Audience, maxAudienceBytes):
		return nil, errors.New("approval audience must be non-blank valid UTF-8 of at most 256 bytes")
	case !boundedText(a.Epoch, maxEpochBytes):
		return nil, errors.New("approval epoch must be non-blank valid UTF-8 of at most 128 bytes")
	case len(a.Keys) == 0 || len(a.Keys) > maxApprovalKeys:
		return nil, errors.New("approval needs 1 to 4 keys")
	case a.Principal == nil || a.TrustClient == nil:
		return nil, errors.New("approval needs Principal and TrustClient")
	case len(a.Question) > maxQuestionBytes || !displayable(a.Question, true):
		return nil, errors.New("approval question must be one displayable line of at most 256 bytes")
	case a.Lifetime != 0 && (a.Lifetime < minApprovalLifetime || a.Lifetime > maxApprovalLifetime || a.Lifetime%time.Second != 0):
		return nil, errors.New("approval lifetime must be zero or whole seconds from 1 minute to 7 days")
	}
	lifetime := cmp.Or(a.Lifetime, defaultApprovalLifetime)
	p := &approvalPolicy{audience: a.Audience, epoch: a.Epoch, principal: a.Principal, trust: a.TrustClient,
		ttl: uint64(max(lifetime/time.Second, 0)), now: time.Now}
	for i, k := range a.Keys {
		switch {
		case !keyID(k.ID):
			return nil, fmt.Errorf("approval key %d: ID must match [A-Za-z0-9._-]{1,32}", i)
		case len(k.Secret) < minSecretBytes || len(k.Secret) > maxSecretBytes:
			return nil, fmt.Errorf("approval key %q: the secret must have 32 to 64 bytes", k.ID)
		}
		for _, o := range a.Keys[:i] {
			if o.ID == k.ID || bytes.Equal(o.Secret, k.Secret) {
				return nil, fmt.Errorf("approval key %q repeats an ID or a secret", k.ID)
			}
		}
		p.keys = append(p.keys, derivedKey{id: k.ID, state: mac(k.Secret, []byte(approvalTag+"/state")),
			bind: mac(k.Secret, []byte(approvalTag+"/binding"))})
	}
	schema, err := json.Marshal(formSchema(a.Question))
	if err != nil {
		return nil, err
	}
	p.schema = schema
	return p, nil
}

// formSchema is the one form the kit asks: a required boolean, default false.
func formSchema(question string) any {
	type approve struct {
		Type    string `json:"type"`
		Title   string `json:"title"`
		Default bool   `json:"default"`
	}
	type props struct {
		Approve approve `json:"approve"`
	}
	return struct {
		Type       string   `json:"type"`
		Properties props    `json:"properties"`
		Required   []string `json:"required"`
	}{"object", props{approve{"boolean", question, false}}, []string{"approve"}}
}

func boundedText(s string, max int) bool { return fixedText(s) && len(s) <= max }

func keyID(s string) bool {
	return len(s) > 0 && len(s) <= maxKeyIDBytes &&
		!strings.ContainsFunc(s, func(r rune) bool { return !nameRune(r) && r != '.' && r != '_' && r != '-' })
}

// displayable reports whether s may be shown in an approval: non-blank valid
// UTF-8 with no control character other than LF (multi-line only) and TAB,
// no line or paragraph separator and no bidirectional control (Unicode's
// Bidi_Control: U+061C, U+200E, U+200F, U+202A to U+202E, U+2066 to U+2069).
func displayable(s string, singleLine bool) bool {
	if !fixedText(s) {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool {
		switch {
		case r == '\t':
			return false
		case r == '\n':
			return singleLine
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r), r == lineSeparator, r == paragraphSeparator:
			return true
		}
		return false
	})
}

// escapeTitle renders a title as literal Markdown text: every ASCII
// punctuation character is backslash-escaped.
func escapeTitle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < utf8.RuneSelf && strings.ContainsRune("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// fenced returns text in a backtick fence one longer than its longest
// backtick run, and at least three.
func fenced(text string) string {
	longest, run := 0, 0
	for i := range len(text) {
		if text[i] == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(minFence, longest+1))
	return fence + "\n" + text + "\n" + fence
}

// gate is one approval-required write's part of the call path.
type gate struct {
	policy                   *approvalPolicy
	endpoint, profile, scope string // scope: the package name, or "\x00direct"
	tool, title              string // title: escaped, set when the descriptor is final
	change                   WriteEffect
	implBytes                int // the encoded implementation the SDK adds to every result
	texts                    [3]string
	decode                   func(json.RawMessage) (any, error)
	prepare                  func(context.Context, any) (plan, error)
}

// plan is a typed WritePlan with its result erased.
type plan struct {
	domain    string
	canonical []byte
	text      string
	commit    func(context.Context) (any, error)
}

// message returns the elicitation message for p, or false when the plan
// cannot be shown within the rules.
func (g *gate) message(p plan) (string, bool) {
	switch {
	case p.commit == nil, !boundedText(p.domain, maxDomainBytes), len(p.canonical) == 0,
		len(p.canonical) > maxCanonicalBytes, len(p.text) > maxReviewTextBytes, !displayable(p.text, false):
		return "", false
	}
	msg := g.title + "\n\n" + fenced(p.text)
	return msg, len(msg) <= maxMessageBytes
}

// trusted encodes the trusted context of a call.
func (g *gate) trusted(route, principal string) []byte {
	bound := enc([]byte(approvalTag), []byte("tools/call"), []byte(g.policy.audience), []byte(g.policy.epoch),
		[]byte(g.endpoint), []byte(route), []byte(g.profile), []byte(g.scope), []byte(g.tool), []byte(principal))
	// Preserve ADR 0005's exact encoding for existing approvals.
	if g.change != Additive {
		bound = append(bound, enc([]byte(g.change))...)
	}
	return bound
}

// binding is the binding tag of a challenge.
func (g *gate) binding(k derivedKey, bound []byte, raw json.RawMessage, p plan, message string, s state) []byte {
	args := sha256.Sum256(raw)
	return mac(k.bind, enc(bound, args[:], []byte(p.domain), p.canonical, []byte(message), g.policy.schema,
		[]byte(requestID(s.nonce)), s.nonce[:], u64(s.issued), u64(s.expires), []byte(s.parent)))
}

// state is a decoded approval state.
type state struct {
	kid             string
	issued, expires uint64
	nonce           [16]byte
	parent          string
	binding, outer  []byte
	body            []byte
}

// encode returns the body of s, without the outer tag. The key ID (at most
// 32 bytes) and the parent token (at most 128) each have a one-byte length.
func (s state) encode() []byte {
	b := []byte{approvalVersion}
	b = appendShort(b, s.kid)
	b = binary.BigEndian.AppendUint64(b, s.issued)
	b = binary.BigEndian.AppendUint64(b, s.expires)
	b = append(b, s.nonce[:]...)
	b = appendShort(b, s.parent)
	return append(b, s.binding...)
}

// appendShort appends v with a one-byte length. A key ID and an issued
// token are far shorter than 255 bytes; nothing longer is ever passed.
func appendShort(b []byte, v string) []byte {
	n := min(len(v), math.MaxUint8)
	return append(append(b, uint8(n)), v[:n]...)
}

// decodeState parses an encoded state strictly; false means malformed.
func decodeState(encoded string) (state, bool) {
	if encoded == "" || len(encoded) > maxStateChars {
		return state{}, false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(b) < 2 || b[0] != approvalVersion {
		return state{}, false
	}
	var s state
	n := int(b[1])
	rest := b[2:]
	if n == 0 || n > maxKeyIDBytes || len(rest) < n+8+8+16+1 {
		return state{}, false
	}
	s.kid, rest = string(rest[:n]), rest[n:]
	s.issued, s.expires = binary.BigEndian.Uint64(rest), binary.BigEndian.Uint64(rest[8:])
	copy(s.nonce[:], rest[16:32])
	p := int(rest[32])
	rest = rest[33:]
	if p > pack.MaxEventID || len(rest) != p+2*sha256.Size {
		return state{}, false
	}
	s.parent, s.binding, s.outer = string(rest[:p]), rest[p:p+sha256.Size], rest[p+sha256.Size:]
	s.body = b[:len(b)-sha256.Size]
	return s, true
}

func requestID(nonce [16]byte) string {
	return approvalPrefix + base64.RawURLEncoding.EncodeToString(nonce[:])
}

func mac(key []byte, msg []byte) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write(msg) // a hash never fails to write
	return h.Sum(nil)
}

// enc concatenates fields, each as a 32-bit big-endian length and its bytes.
// Every field is bounded far below 4 GiB (arguments 64 KiB, canonical bytes
// 32 KiB), so the length always fits.
func enc(fields ...[]byte) []byte {
	var b []byte
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(min(uint64(len(f)), math.MaxUint32)))
		b = append(b, f...)
	}
	return b
}

func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// unixNow returns the policy's current Unix time, never negative.
func (p *approvalPolicy) unixNow() uint64 { return uint64(max(p.now().Unix(), 0)) }

// formCapable reports whether the request declares protocol 2026-07-28 and
// form elicitation, read from the request itself.
func formCapable(req *mcp.CallToolRequest) bool {
	if req == nil || req.Params == nil || req.ProtocolVersion() != approvalRevision {
		return false
	}
	caps := req.ClientCapabilities()
	if caps == nil || caps.Elicitation == nil {
		return false
	}
	return caps.Elicitation.Form != nil || caps.Elicitation.URL == nil
}

// approvalTexts resolves the three refusal literals of an approval-required
// write: unkeyed host summaries for a packaged write, unkeyed summaries of
// its own catalog for a direct one. A class that only the fallback answers
// is a registration error.
func approvalTexts(f Failures, pk *packaged) ([3]string, error) {
	var texts [3]string
	for i, class := range approvalClasses() {
		var ok bool
		if pk != nil {
			texts[i], ok = lookup(pk.host, class)
		} else {
			unkeyed := slices.DeleteFunc(slices.Clone(f.Ordered), func(s Summary) bool { return s.Key != "" })
			texts[i], ok = lookup(unkeyed, class)
		}
		if !ok {
			where := "its own catalog"
			if pk != nil {
				where = "the host's failure summaries"
			}
			return texts, fmt.Errorf("an approval-required write needs an unkeyed summary for %q in %s", class.Error(), where)
		}
	}
	return texts, nil
}

// run is the approval gate of one call, after both authorization checks. It
// fills o; a panic leaves the fields set so far for the recovery.
func (g *gate) run(ctx context.Context, c *callee, req *mcp.CallToolRequest, raw json.RawMessage, o *outcome) {
	refuse := func(step ApprovalStep, text int) {
		o.step, o.res = step, failure(g.texts[text], o.token)
	}
	invalid := func() { o.res = failure(c.text(output.ErrInvalidArgument), o.token) }
	if checkArguments(raw) != nil {
		invalid()
		return
	}
	tree, err := exactTree(raw)
	if err != nil || c.schema.Validate(tree) != nil {
		invalid()
		return
	}
	in, err := g.decode(raw)
	if err != nil {
		invalid()
		return
	}
	if !formCapable(req) {
		refuse(ApprovalUnsupported, textUnavailable)
		return
	}
	route, ok := routeFrom(ctx)
	if !ok {
		refuse(ApprovalUntrusted, textUnavailable)
		return
	}
	principal, err := g.policy.principal(ctx)
	if err != nil || principal == "" || len(principal) > maxPrincipalBytes {
		refuse(ApprovalUntrusted, textUnavailable)
		return
	}
	if g.policy.trust(ctx) != nil {
		refuse(ApprovalUntrusted, textUnavailable)
		return
	}
	bound := g.trusted(route, principal)
	if req.Params.RequestState == "" && req.Params.InputResponses == nil {
		g.challenge(ctx, c, raw, in, bound, o)
		return
	}

	s, ok := decodeState(req.Params.RequestState)
	if !ok || len(req.Params.InputResponses) == 0 {
		refuse(ApprovalMalformed, textInvalid)
		return
	}
	i := slices.IndexFunc(g.policy.keys, func(k derivedKey) bool { return k.id == s.kid })
	if i < 0 || !hmac.Equal(s.outer, mac(g.policy.keys[i].state, enc(s.body, bound))) {
		refuse(ApprovalUnverified, textInvalid)
		return
	}
	key := g.policy.keys[i]
	o.approvalOf = s.parent
	now := g.policy.unixNow()
	if s.expires < s.issued || s.expires-s.issued != g.policy.ttl || s.issued > now+approvalSkew || now >= s.expires {
		refuse(ApprovalExpired, textInvalid)
		return
	}
	answer, _ := req.Params.InputResponses[requestID(s.nonce)].(*mcp.ElicitResult)
	switch approved(answer) {
	case answerDeclined:
		refuse(ApprovalDeclined, textDeclined)
		return
	case answerMalformed:
		refuse(ApprovalMalformed, textInvalid)
		return
	}
	p, message, ok := g.plan(ctx, c, in, o)
	if !ok {
		return
	}
	if !hmac.Equal(s.binding, g.binding(key, bound, raw, p, message, s)) {
		refuse(ApprovalMismatch, textInvalid)
		return
	}
	if ctx.Err() != nil || g.policy.unixNow() >= s.expires {
		refuse(ApprovalExpired, textInvalid)
		return
	}
	o.step, o.started = ApprovalGranted, true
	data, err := p.commit(ctx)
	if err != nil {
		o.res = failure(c.effectText(err), o.token)
		return
	}
	o.res, o.pack = c.packed(data, false, o.token)
}

// plan prepares and checks the call's plan. On false, o holds the answer.
func (g *gate) plan(ctx context.Context, c *callee, in any, o *outcome) (plan, string, bool) {
	p, err := g.prepare(ctx, in)
	if err != nil {
		o.res = failure(c.effectText(err), o.token)
		return plan{}, "", false
	}
	message, ok := g.message(p)
	if !ok {
		o.res, o.pack = failure(c.failures.Fallback, o.token), &PackFailure{Tool: c.name, Err: ErrApprovalPlan}
		return plan{}, "", false
	}
	return p, message, true
}

// challenge prepares the plan and answers with one form elicitation and the
// state that binds it.
func (g *gate) challenge(ctx context.Context, c *callee, raw json.RawMessage, in any, bound []byte, o *outcome) {
	p, message, ok := g.plan(ctx, c, in, o)
	if !ok {
		return
	}
	key := g.policy.keys[0]
	s := state{kid: key.id, issued: g.policy.unixNow(), parent: o.token}
	s.expires = s.issued + g.policy.ttl
	_, _ = rand.Read(s.nonce[:])
	s.binding = g.binding(key, bound, raw, p, message, s)
	body := s.encode()
	encoded := base64.RawURLEncoding.EncodeToString(append(body, mac(key.state, enc(body, bound))...))
	res := &mcp.CallToolResult{
		Content:       []mcp.Content{},
		InputRequests: mcp.InputRequestMap{requestID(s.nonce): &mcp.ElicitParams{Mode: "form", Message: message, RequestedSchema: g.policy.schema}},
		RequestState:  encoded,
	}
	if size, err := g.controlBytes(res); err != nil || size > maxControlBytes {
		o.res, o.pack = failure(c.failures.Fallback, o.token), &PackFailure{Tool: c.name, Err: ErrApprovalPlan}
		return
	}
	o.step, o.res = ApprovalRequested, res
}

// controlBytes bounds the serialised control result from above: the result
// as encoded, with the resultType and the server-information metadata the SDK
// adds after the handler.
func (g *gate) controlBytes(res *mcp.CallToolResult) (int, error) {
	b, err := json.Marshal(res)
	if err != nil {
		return 0, err
	}
	const added = len(`,"resultType":"input_required"`) + len(`"_meta":{"io.modelcontextprotocol/serverInfo":},`)
	return len(b) + added + g.implBytes, nil
}

type answer uint8

const (
	answerApproved answer = iota
	answerDeclined
	answerMalformed
)

// approved classifies an elicitation answer: accept with exactly
// {"approve": true} approves; decline, cancel, or accept with approve false
// or absent declines; anything else is malformed.
func approved(r *mcp.ElicitResult) answer {
	if r == nil {
		return answerMalformed
	}
	switch r.Action {
	case "decline", "cancel":
		return answerDeclined
	case "accept":
	default:
		return answerMalformed
	}
	for k := range r.Content {
		if k != "approve" {
			return answerMalformed
		}
	}
	v, present := r.Content["approve"]
	switch b, isBool := v.(bool); {
	case !present, isBool && !b:
		return answerDeclined
	case isBool:
		return answerApproved
	}
	return answerMalformed
}

// The approval path's argument rules (ADR 0005, "Arguments").
var errArguments = errors.New("arguments break the approval rules")

// checkArguments scans raw strictly: at most 64 KiB of valid UTF-8 holding
// one JSON value nested at most 64 deep, with no duplicate member name after
// decoding at any depth, no unpaired surrogate escape, no number token over
// 128 bytes or with an exponent beyond ±1,024, and nothing after the value.
func checkArguments(raw []byte) error {
	if len(raw) > maxApprovalArguments || !utf8.Valid(raw) {
		return errArguments
	}
	s := scanner{b: raw}
	s.space()
	if err := s.value(0); err != nil {
		return err
	}
	if s.space(); s.i != len(s.b) {
		return errArguments
	}
	return nil
}

type scanner struct {
	b []byte
	i int
}

func (s *scanner) space() {
	for s.i < len(s.b) && strings.IndexByte(" \t\r\n", s.b[s.i]) >= 0 {
		s.i++
	}
}

func (s *scanner) next(c byte) bool {
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

func (s *scanner) value(depth int) error {
	if s.i >= len(s.b) {
		return errArguments
	}
	switch c := s.b[s.i]; {
	case c == '{', c == '[':
		if depth >= maxArgumentDepth {
			return errArguments
		}
		if c == '{' {
			return s.object(depth + 1)
		}
		return s.array(depth + 1)
	case c == '"':
		_, err := s.str()
		return err
	case c == '-' || '0' <= c && c <= '9':
		return s.number()
	}
	for _, lit := range []string{"true", "false", "null"} {
		if bytes.HasPrefix(s.b[s.i:], []byte(lit)) {
			s.i += len(lit)
			return nil
		}
	}
	return errArguments
}

func (s *scanner) object(depth int) error {
	s.i++
	s.space()
	if s.next('}') {
		return nil
	}
	seen := map[string]bool{}
	for {
		s.space()
		if s.i >= len(s.b) || s.b[s.i] != '"' {
			return errArguments
		}
		name, err := s.str()
		if err != nil || seen[name] {
			return errArguments
		}
		seen[name] = true
		if s.space(); !s.next(':') {
			return errArguments
		}
		s.space()
		if err := s.value(depth); err != nil {
			return err
		}
		s.space()
		if s.next('}') {
			return nil
		}
		if !s.next(',') {
			return errArguments
		}
	}
}

func (s *scanner) array(depth int) error {
	s.i++
	s.space()
	if s.next(']') {
		return nil
	}
	for {
		s.space()
		if err := s.value(depth); err != nil {
			return err
		}
		s.space()
		if s.next(']') {
			return nil
		}
		if !s.next(',') {
			return errArguments
		}
	}
}

// str scans a string and returns it decoded.
func (s *scanner) str() (string, error) {
	s.i++ // the opening quote
	var out strings.Builder
	for s.i < len(s.b) {
		c := s.b[s.i]
		switch {
		case c == '"':
			s.i++
			return out.String(), nil
		case c < firstControlByte:
			return "", errArguments
		case c != '\\':
			out.WriteByte(c)
			s.i++
			continue
		}
		if s.i+1 >= len(s.b) {
			return "", errArguments
		}
		e := s.b[s.i+1]
		s.i += 2
		if i := strings.IndexByte(`"\/bfnrt`, e); i >= 0 {
			out.WriteByte("\"\\/\b\f\n\r\t"[i])
			continue
		}
		if e != 'u' {
			return "", errArguments
		}
		r, ok := s.hex4()
		if !ok {
			return "", errArguments
		}
		if utf16.IsSurrogate(r) {
			// Only a high surrogate followed by a low one decodes; a lone or
			// reversed surrogate is refused, never replaced.
			if !s.next('\\') || !s.next('u') {
				return "", errArguments
			}
			lo, ok := s.hex4()
			if r = utf16.DecodeRune(r, lo); !ok || r == unicode.ReplacementChar {
				return "", errArguments
			}
		}
		out.WriteRune(r)
	}
	return "", errArguments
}

func (s *scanner) hex4() (rune, bool) {
	if s.i+4 > len(s.b) {
		return 0, false
	}
	var r rune
	for _, c := range s.b[s.i : s.i+4] {
		r <<= 4
		switch {
		case '0' <= c && c <= '9':
			r |= rune(c - '0')
		case 'a' <= c && c <= 'f':
			r |= rune(c - 'a' + decimal)
		case 'A' <= c && c <= 'F':
			r |= rune(c - 'A' + decimal)
		default:
			return 0, false
		}
	}
	s.i += 4
	return r, true
}

// number scans a number token: at most 128 bytes, its exponent bounded to
// ±1,024 on the lexeme, digit by digit, so no huge spelling is converted.
func (s *scanner) number() error {
	start := s.i
	s.next('-')
	digits := func() int {
		n := 0
		for s.i < len(s.b) && '0' <= s.b[s.i] && s.b[s.i] <= '9' {
			s.i++
			n++
		}
		return n
	}
	switch {
	case s.next('0'):
	case digits() == 0:
		return errArguments
	}
	if s.next('.') && digits() == 0 {
		return errArguments
	}
	if s.next('e') || s.next('E') {
		if !s.next('-') {
			s.next('+')
		}
		exp, n := 0, 0
		for s.i < len(s.b) && '0' <= s.b[s.i] && s.b[s.i] <= '9' {
			if exp = exp*decimal + int(s.b[s.i]-'0'); exp > maxExponent {
				return errArguments
			}
			s.i++
			n++
		}
		if n == 0 {
			return errArguments
		}
	}
	if s.i-start > maxNumberBytes {
		return errArguments
	}
	return nil
}

// exactTree decodes arguments that passed checkArguments for schema
// validation, with every number exact or refused (ADR 0005, "Arguments"): a
// number whose exact value is an integer, whatever its spelling (5, 5.0, 5e0,
// 0.5e1), is kept as the int64 or uint64 it is, and refused beyond 64 bits; a
// non-integral number is kept as its float64 only when that float64 equals it
// exactly, and refused otherwise (0.1, 1e-400, 1.0000000000000000001).
// Validation on the tree is then lossless for every accepted number. The
// schema library types a json.Number as a string, so the tree cannot hold the
// lexemes themselves.
func exactTree(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errArguments
	}
	return exactNumbers(v)
}

func exactNumbers(v any) (any, error) {
	var err error
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if x[k], err = exactNumbers(e); err != nil {
				return nil, err
			}
		}
	case []any:
		for i, e := range x {
			if x[i], err = exactNumbers(e); err != nil {
				return nil, err
			}
		}
	case json.Number:
		return exactNumber(string(x))
	}
	return v, nil
}

// exactNumber returns the exact value of a number lexeme that passed the
// token and exponent bounds, or errArguments. It classifies the lexeme's
// exact rational value, never its spelling: an integral value is the int64 or
// uint64 it is, or refused beyond 64 bits; a non-integral value is the
// float64 that equals it exactly, or refused. Big-number parsing is bounded
// by those bounds: at most 128 bytes and an exponent within ±1,024.
func exactNumber(s string) (any, error) {
	exact, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, errArguments
	}
	if exact.IsInt() {
		switch n := exact.Num(); {
		case n.IsInt64():
			return n.Int64(), nil
		case n.IsUint64():
			return n.Uint64(), nil
		}
		return nil, errArguments // an integer beyond 64 bits, however spelled
	}
	f, _ := exact.Float64()
	if math.IsInf(f, 0) || exact.Cmp(new(big.Rat).SetFloat64(f)) != 0 {
		return nil, errArguments // rounded or underflowed
	}
	return f, nil
}
