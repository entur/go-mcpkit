package mcpkit

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit/output"
)

// Owner is who maintains a package.
type Owner struct{ Team, Contact string }

// PackageInfo is a package's fixed provenance. It is zero for a direct tool.
type PackageInfo struct {
	Name  string
	Owner Owner
}

// Package is the tools a module ships, declared by a factory that takes the
// dependencies the host built. A module never receives an endpoint: the host
// registers its package with AddPackage, once per endpoint.
type Package struct {
	// Name matches [a-z][a-z0-9._-]{0,63} and is unique on an endpoint.
	Name string
	// Owner.Team (at most 128 bytes) and Owner.Contact (at most 256) are
	// non-blank single-line text with no leading or trailing space.
	Owner Owner
	Tools []Tool
}

// Tool is one tool of a package, built only by Read, Projected or Write; the
// zero Tool is refused.
type Tool struct {
	prepare  func(*Endpoint, *packaged) (*prepared, error)
	short    *string
	approval bool
	write    *mcp.Tool
	change   WriteEffect
}

// RequiresApproval reports whether t is a write declared with Prepare, which
// registers only on an endpoint whose WritePolicy has Approval.
func (t Tool) RequiresApproval() bool { return t.approval }

// Change reports a declared update or deletion before registration.
// Reads and additive writes return an empty name and Additive.
// Hosts must choose their own permissions independently of this declaration.
func (t Tool) Change() (string, WriteEffect) {
	if t.write == nil || t.change == Additive {
		return "", Additive
	}
	return t.write.Name, t.change
}

// Read declares a typed tool. Its payload must not declare a top-level
// event_id: the envelope's event_id is the host's. A tool with a task policy
// refuses its whole package, before admission.
func Read[I, O any](t ReadTool[I, O]) Tool {
	return Tool{prepare: func(ep *Endpoint, pk *packaged) (*prepared, error) {
		if t.Task != nil {
			return nil, toolError(t.Tool, errors.New("a packaged tool cannot declare a task policy"))
		}
		return prepareRead(ep, t, pk)
	}}
}

// Projected declares a projected tool. Its DataSchema must not declare a
// top-level event_id: the envelope's event_id is the host's.
func Projected(t ProjectedTool) Tool {
	return Tool{prepare: func(ep *Endpoint, pk *packaged) (*prepared, error) { return prepareProjected(ep, t, pk) }}
}

// Write declares a typed write. Its payload must not declare a
// top-level event_id: the envelope's event_id is the host's. A package with a
// write registers only on an endpoint with a WritePolicy and with
// HostPolicy.AllowWrites. Updates and deletions need both AllowedChanges entries.
func Write[I, O any](t WriteTool[I, O]) Tool {
	return Tool{prepare: func(ep *Endpoint, pk *packaged) (*prepared, error) { return prepareWrite(ep, t, pk) },
		approval: t.Prepare != nil, write: t.Tool, change: t.Effect}
}

// WithShortDescription returns a copy that uses text on a ProfileM365
// endpoint. Text is never truncated: a ProfileM365 endpoint refuses a tool
// whose effective description exceeds 1,024 Unicode code points, and text
// itself is refused on every profile when it is blank or that long.
func (t Tool) WithShortDescription(text string) Tool {
	t.short = &text
	return t
}

// ToolInfo is what the host admits: the final wording for this endpoint, the
// output budget and the declared effect. The effect flags describe the
// declaration; they do not prove what a handler does.
type ToolInfo struct {
	Name, Title, Description string
	Output                   output.Policy
	// ReadOnly is false for a write.
	ReadOnly bool
	// Effect is the declared write effect. Ignore it when ReadOnly is true.
	Effect WriteEffect
	// Idempotent is a write's declared promise; for a read, the descriptor's
	// own idempotentHint.
	Idempotent bool
	// OpenWorld is the effective openWorldHint: true when the descriptor
	// leaves it out.
	OpenWorld bool
	// RequiresApproval is true for a write declared with Prepare: every
	// call is confirmed in the client before its effect (ADR 0005).
	RequiresApproval bool
	// Suggested is the module's own wording, the same on every profile, and
	// Effective the wording after the host's Wording entry, before the
	// ProfileM365 selection; without an entry the two are equal.
	Suggested, Effective ToolWording
	// Based is the pin of Suggested, the value a Wording entry names.
	Based string
}

// HostPolicy is the host's policy for one package on one endpoint. Every
// field is optional.
type HostPolicy struct {
	// Admit sees the package and detached copies of every prepared tool
	// before any registers. An error refuses the whole package. It must not
	// register tools or serve.
	Admit func(PackageInfo, []ToolInfo) error
	// Authorize runs for every call after event issuance (and, for a write,
	// after the endpoint's write policy) and before input validation or
	// module code. An error refuses the call with the text of
	// the first host summary it matches, or the effective fallback; module
	// text never answers it.
	Authorize func(ctx context.Context, tool string) error
	// Failures are searched before the module's catalog. Unkeyed only.
	Failures []Summary
	// Fallback, when non-empty, replaces the module's fallback. For a
	// package with a write, it and every summary must hold for an unknown
	// outcome: a failure is not proof that nothing was written.
	Fallback string
	// AllowWrites admits a package that declares a write; false refuses the
	// whole package. The endpoint must also have a WritePolicy.
	AllowWrites bool
	// AllowedChanges pins each Update or SoftDelete to its exact tool name
	// in this package. Both this policy and WritePolicy must permit it.
	// A name absent from the package rejects the entire package.
	AllowedChanges map[string]WriteEffect
	// Wording holds the host's wording for the package's tools, keyed by
	// exact tool name. A key that names no tool of the package, or an entry
	// whose Based is missing, malformed or not the pin of the tool's current
	// suggestion, refuses the whole package. A tool without an entry
	// publishes the module's wording. The map and its strings are copied.
	Wording map[string]Wording
}

// packaged is a package's host policy, frozen for one AddPackage call.
type packaged struct {
	info      PackageInfo
	authorize func(context.Context, string) error
	host      []Summary
	fallback  string
}

// apply gives c the package's provenance and host policy, and the effective
// fallback: the host's when set, otherwise the module's.
func (pk *packaged) apply(c *callee) {
	c.info, c.authorize, c.host = pk.info, pk.authorize, pk.host
	c.failures.Fallback = cmp.Or(pk.fallback, c.failures.Fallback)
}

const (
	// maxDescription bounds a ProfileM365 tool description, in code points.
	maxDescription = 1024
	// maxTeam and maxContact bound an Owner, in bytes.
	maxTeam, maxContact = 128, 256
)

// AddPackage prepares every tool of p for ep, resolves the wording each
// publishes from the module's suggestion and h.Wording, lets h.Admit refuse
// them, then registers them all or none. A package with a write is refused
// unless ep has a WritePolicy and h.AllowWrites is set; no tool is ever
// omitted or downgraded to make a package fit. An error leaves the endpoint's tools, its
// SDK tool list and the Registered observations unchanged. Registering on
// another endpoint is another call.
func (ep *Endpoint) AddPackage(p Package, h HostPolicy) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("mcpkit: package %q: %s", p.Name, fmt.Sprintf(format, args...))
	}
	tools := slices.Clone(p.Tools)
	switch {
	case !packageName(p.Name):
		return fail("name must match [a-z][a-z0-9._-]{0,63}")
	case !ownerText(p.Owner.Team, maxTeam) || !ownerText(p.Owner.Contact, maxContact):
		return fail("owner team and contact must be non-blank single-line text of at most 128 and 256 bytes, without surrounding space")
	case len(tools) == 0:
		return fail("no tools")
	case h.Fallback != "" && !fixedText(h.Fallback):
		return fail("host fallback is not usable text")
	}
	for i, s := range h.Failures {
		if s.Key != "" {
			return fail("host failure summary %d is keyed", i)
		}
	}
	host, err := frozenSummaries(h.Failures)
	if err != nil {
		return fail("host %v", err)
	}
	if ep.b.eventID != nil && (Failures{Fallback: h.Fallback, Ordered: host}).marked() {
		return fail("host %v", errMarker)
	}
	pk := &packaged{info: PackageInfo{Name: p.Name, Owner: p.Owner}, authorize: h.Authorize, host: host, fallback: h.Fallback}

	changes, err := freezeChanges(h.AllowedChanges)
	if err != nil {
		return fail("host %v", err)
	}
	words := copyWordings(h.Wording)

	batch := make([]*prepared, 0, len(tools))
	infos := make([]ToolInfo, 0, len(tools))
	var wordErrs []error
	for i, t := range tools {
		if t.prepare == nil {
			return fail("tool %d is zero; build it with Read, Projected or Write", i)
		}
		x, err := t.prepare(ep, pk)
		if err != nil {
			return err
		}
		d := x.desc
		if x.effect.write && !h.AllowWrites {
			return toolError(d, errors.New("a write needs HostPolicy.AllowWrites"))
		}
		if t.short != nil && !shortText(*t.short) {
			return toolError(d, errors.New("the short description is blank or longer than 1,024 code points"))
		}
		if err := checkPackagedTool(d); err != nil {
			return toolError(d, err)
		}
		if slices.ContainsFunc(batch, func(o *prepared) bool { return o.desc.Name == d.Name }) {
			return toolError(d, errors.New("declared twice in the package"))
		}
		if changes[d.Name] != x.effect.change {
			return toolError(d, errors.New("declared effect does not match HostPolicy.AllowedChanges"))
		}
		delete(changes, d.Name)
		src := ToolWording{Title: d.Title, Description: d.Description, Short: t.short}.clone()
		based := wordingPin(p.Name, d.Name, src)
		w, reviewed := words[d.Name]
		eff, published, err := word(ep.profile, src, based, w, reviewed)
		if err != nil {
			wordErrs = append(wordErrs, fmt.Errorf("mcpkit: package %q: tool %q: %w", p.Name, d.Name, err))
		}
		d.Title, d.Description = eff.Title, published
		x.review = review{info: pk.info, suggested: src, effective: eff, based: based}
		batch = append(batch, x)
		infos = append(infos, ToolInfo{Name: d.Name, Title: d.Title, Description: d.Description, Output: x.policy,
			ReadOnly: !x.effect.write, Effect: x.effect.change, RequiresApproval: x.effect.approval,
			Idempotent: d.Annotations.IdempotentHint,
			OpenWorld:  d.Annotations.OpenWorldHint == nil || *d.Annotations.OpenWorldHint,
			Suggested:  src.clone(), Effective: eff.clone(), Based: based})
	}
	if len(changes) != 0 {
		return fail("HostPolicy.AllowedChanges names no tool of this package: %q", slices.Sorted(maps.Keys(changes)))
	}
	if keys := words.unknown(batch); keys != nil {
		return fail("wording names no tool of this package: %q", keys)
	}
	if wordErrs != nil {
		// Each starts with the package and tool name: sorted by tool.
		slices.SortFunc(wordErrs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
		return errors.Join(wordErrs...)
	}
	for _, x := range batch {
		x.hook()
	}
	if h.Admit != nil {
		if err := h.Admit(pk.info, infos); err != nil {
			return fmt.Errorf("mcpkit: package %q: not admitted: %w", p.Name, err)
		}
	}
	for _, x := range batch {
		if err := x.finish(); err != nil {
			return err
		}
	}
	return ep.commit(p.Name, batch...)
}

// checkPackagedTool applies the rules a packaged tool adds to a direct one:
// a name of [A-Za-z0-9_.-]{1,128} and no x-mcp-header key anywhere in its
// frozen input schema, since the SDK panics on header annotations it
// rejects.
func checkPackagedTool(d *mcp.Tool) error {
	if len(d.Name) > 128 || strings.ContainsFunc(d.Name, func(r rune) bool { return !nameRune(r) && r != '_' && r != '.' && r != '-' }) {
		return errors.New("a packaged tool name must match [A-Za-z0-9_.-]{1,128}")
	}
	raw, err := json.Marshal(d.InputSchema)
	if err != nil {
		return err
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return err
	}
	if hasKey(tree, "x-mcp-header") {
		return errors.New("x-mcp-header is not supported in a packaged input schema")
	}
	return nil
}

func hasKey(v any, key string) bool {
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			if k == key || hasKey(child, key) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, func(child any) bool { return hasKey(child, key) })
	}
	return false
}

func nameRune(r rune) bool {
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9'
}

// packageName reports whether s matches [a-z][a-z0-9._-]{0,63}.
func packageName(s string) bool {
	return len(s) > 0 && len(s) <= 64 && 'a' <= s[0] && s[0] <= 'z' &&
		!strings.ContainsFunc(s, func(r rune) bool {
			return !('a' <= r && r <= 'z' || '0' <= r && r <= '9' || strings.ContainsRune("._-", r))
		})
}

// ownerText reports whether s is non-blank valid UTF-8 of at most max bytes,
// with no control or format character and no surrounding space.
func ownerText(s string, max int) bool {
	return fixedText(s) && len(s) <= max && strings.TrimSpace(s) == s &&
		!strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}
