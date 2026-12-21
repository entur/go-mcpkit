// Package catalogtest supports a host's review of the wording its endpoints
// publish (ADR 0004): the suggestions and pins of a module's package, and a
// stable JSON rendering of an endpoint's committed catalog for a golden
// file. A host builds its endpoints with its normal registration function
// and fake dependencies, renders Endpoint.Catalog for each profile and
// compares the result with a committed golden. No HTTP handler,
// authenticator or client is needed.
// Import it only from _test.go files.
package catalogtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit"
)

// Format names the JSON document Render writes.
const Format = "go-mcpkit-catalog-v1"

// Suggestion is a module's own wording for one tool of its package, and the
// pin a host's mcpkit.Wording entry names when it reviewed that wording.
type Suggestion struct {
	Package mcpkit.PackageInfo
	Name    string
	Wording mcpkit.ToolWording
	Based   string
}

// errProbe ends the probe's registration after admission.
var errProbe = errors.New("catalogtest: probe")

// Suggestions returns the suggested wording and pin of every tool of p,
// sorted by name. It prepares p through the real registration path on a
// throwaway protected endpoint that allows writes for this probe only, and
// stops before anything registers. A package with an approval-required write
// (WriteTool.Prepare) is probed on an endpoint whose approval policy and
// host summaries are the probe's own, never served. It runs no handler,
// authorizer, issuer, Prepare, Commit or approval callback; building p still
// ran the module's factory code. A package that does not prepare, or whose
// suggested title or description is not valid UTF-8, is an error.
func Suggestions(p mcpkit.Package) ([]Suggestion, error) {
	rule, err := mcpkit.UntrustedDataRule(mcpkit.English, "a catalog probe result", "", "")
	if err != nil {
		return nil, err
	}
	writes := &mcpkit.WritePolicy{Authorize: func(context.Context, string) error { return errProbe }}
	host := mcpkit.HostPolicy{AllowWrites: true}
	if slices.ContainsFunc(p.Tools, mcpkit.Tool.RequiresApproval) {
		changes := make(map[string]mcpkit.WriteEffect)
		for _, tool := range p.Tools {
			if name, effect := tool.Change(); effect != mcpkit.Additive {
				changes[name] = effect
			}
		}
		writes.AllowedChanges, host.AllowedChanges = changes, changes
		writes.Approval = &mcpkit.Approval{Audience: "catalogtest probe", Epoch: "probe", Question: "catalog probe",
			Keys:        []mcpkit.ApprovalKey{{ID: "probe", Secret: []byte(rand.Text() + rand.Text())}},
			Principal:   func(context.Context) (string, error) { return "", errProbe },
			TrustClient: func(context.Context) error { return errProbe }}
		host.Failures = []mcpkit.Summary{{Class: mcpkit.ErrApprovalUnavailable, Text: "probe"},
			{Class: mcpkit.ErrApprovalDeclined, Text: "probe"}, {Class: mcpkit.ErrApprovalInvalid, Text: "probe"}}
	}
	ep, err := mcpkit.New(mcpkit.Options{}).Endpoint("probe", mcpkit.EndpointOptions{
		Implementation: mcp.Implementation{Name: "catalogtest", Version: "0"},
		Access:         mcpkit.Protected(func(next http.Handler) http.Handler { return next }, "catalog probe: never served"),
		Instructions:   rule,
		Writes:         writes,
	})
	if err != nil {
		return nil, err
	}
	var out []Suggestion
	host.Admit = func(info mcpkit.PackageInfo, infos []mcpkit.ToolInfo) error {
		for _, i := range infos {
			out = append(out, Suggestion{Package: info, Name: i.Name, Wording: i.Suggested, Based: i.Based})
		}
		return errProbe
	}
	err = ep.AddPackage(p, host)
	switch {
	case err == nil:
		return nil, errors.New("catalogtest: the probe registered the package")
	case !errors.Is(err, errProbe):
		return nil, err
	}
	for _, s := range out {
		if !utf8.ValidString(s.Wording.Title) || !utf8.ValidString(s.Wording.Description) {
			return nil, fmt.Errorf("catalogtest: package %q: tool %q: the suggested title or description is not valid UTF-8", p.Name, s.Name)
		}
	}
	slices.SortFunc(out, func(a, b Suggestion) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Render returns one stable JSON document of an endpoint's catalog on
// profile: the format, the profile and every tool sorted by name, each with
// its complete descriptor as the SDK encodes it and a separate review
// section (the package, the suggested and effective wording and the pin of
// a packaged tool, "direct" for the host's own, requiresApproval only when
// needed, effect only for updates and soft deletes). Object keys are sorted,
// arrays keep their order and numbers are exact. Render uses two-space
// indentation, LF and a final newline. The profile labels the document only.
// Pass a matching catalog. An unknown profile, a nil descriptor, a
// repeated name or a value that does not encode is an error, never a
// partial document. Render changes nothing it is given and writes no files.
func Render(entries []mcpkit.CatalogEntry, profile mcpkit.Profile) ([]byte, error) {
	name, ok := map[mcpkit.Profile]string{mcpkit.ProfileDefault: "default", mcpkit.ProfileM365: "m365"}[profile]
	if !ok {
		return nil, fmt.Errorf("catalogtest: unknown profile %d", profile)
	}
	for i, e := range entries {
		if e.Tool == nil {
			return nil, fmt.Errorf("catalogtest: entry %d has no descriptor", i)
		}
	}
	sorted := slices.Clone(entries)
	slices.SortStableFunc(sorted, func(a, b mcpkit.CatalogEntry) int { return strings.Compare(a.Tool.Name, b.Tool.Name) })
	tools := make([]any, 0, len(sorted))
	for i, e := range sorted {
		if i > 0 && sorted[i-1].Tool.Name == e.Tool.Name {
			return nil, fmt.Errorf("catalogtest: tool %q appears twice", e.Tool.Name)
		}
		raw, err := json.Marshal(e.Tool)
		if err != nil {
			return nil, fmt.Errorf("catalogtest: tool %q: encode descriptor: %w", e.Tool.Name, err)
		}
		descriptor, err := decode(raw)
		if err != nil {
			return nil, fmt.Errorf("catalogtest: tool %q: decode descriptor: %w", e.Tool.Name, err)
		}
		tools = append(tools, map[string]any{"descriptor": descriptor, "review": reviewOf(e)})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"format": Format, "profile": name, "tools": tools}); err != nil {
		return nil, fmt.Errorf("catalogtest: encode: %w", err)
	}
	return buf.Bytes(), nil
}

// reviewOf is an entry's review section.
func reviewOf(e mcpkit.CatalogEntry) map[string]any {
	review := map[string]any{"origin": "direct"}
	if e.Package.Name != "" {
		review = map[string]any{
			"origin":    "package",
			"package":   map[string]any{"name": e.Package.Name, "team": e.Package.Owner.Team, "contact": e.Package.Owner.Contact},
			"suggested": wording(e.Suggested),
			"effective": wording(e.Effective),
			"based":     e.Based,
		}
	}
	if e.RequiresApproval {
		review["requiresApproval"] = true
	}
	if e.Effect != mcpkit.Additive {
		review["effect"] = e.Effect
	}
	return review
}

func wording(w mcpkit.ToolWording) map[string]any {
	var short any
	if w.Short != nil {
		short = *w.Short
	}
	return map[string]any{"title": w.Title, "description": w.Description, "short": short}
}

// decode decodes exactly one JSON value, keeping numbers as json.Number.
func decode(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data")
	}
	return v, nil
}
