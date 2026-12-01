package mcpkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit/internal/kittest"
	"github.com/entur/go-mcpkit/output"
)

// legacyInfo is ToolInfo's v0.4.0 fields.
type legacyInfo struct {
	Name, Title, Description string
	Output                   output.Policy
	ReadOnly                 bool
	Idempotent               bool
	OpenWorld                bool
}

// legacy returns infos without the wording fields ADR 0004 added, for tests
// that print the v0.4.0 fields.
func legacy(infos []ToolInfo) []legacyInfo {
	out := make([]legacyInfo, 0, len(infos))
	for _, i := range infos {
		out = append(out, legacyInfo{i.Name, i.Title, i.Description, i.Output, i.ReadOnly, i.Idempotent, i.OpenWorld})
	}
	return out
}

// TestWordingPinVectors: the pin of fixed suggestions. The expected digests
// were computed outside Go, with printf and shasum -a 256 over the framing
// ADR 0004 specifies.
func TestWordingPinVectors(t *testing.T) {
	for _, tc := range []struct {
		pkg, tool string
		w         ToolWording
		want      string
	}{
		{"pkg", "p.echo", ToolWording{Title: "Echo", Description: "echoes"}, "c11aff856044a097c5123ca898f4cc487d6499d2427fc32d9554ddf22cd9bce4"},
		{"pkg", "p.echo", ToolWording{Title: "Echo", Description: "echoes", Short: new("short")}, "ac492c4f9bf733c7a24b08cc9c4bae16eab75448a9a36873d8f6d004b453c3bb"},
		{"", "", ToolWording{}, "0ba25b42224c966c491b3191144dadcd9005b14e09db7e6deeb961053b4c37d0"},
		{"pkg", "p.echo", ToolWording{Title: "Echo", Description: "echoes", Short: new("")}, "ec37635543facd1d22a8715a3dafef090230cbc4bd8379a8b68cfad8babfec84"},
		{"pkg", "t", ToolWording{Title: "Søk", Description: "Finn ø", Short: new("é")}, "24318daf5a7b27d75850d5734a192933570724a41ea8266b68eaf274d2115cfc"},
		{"pkg", "p.echo", ToolWording{Title: "Echo"}, "603fe47452750dcac303d9e258254926174d1c16bb7435152f217b643dce7e40"},
		{"pk", "gp.echo", ToolWording{Title: "Echo", Description: "echoes"}, "6118e114bde1b9994e6a9cf06be1e03dd9cda29585e94e2db501a38076f75e75"},
	} {
		if got := wordingPin(tc.pkg, tc.tool, tc.w); got != "wording-v1:sha256:"+tc.want || !wellFormedPin(got) {
			t.Errorf("pin(%q, %q, %+v) = %s, want %s", tc.pkg, tc.tool, tc.w, got, tc.want)
		}
	}
	for _, bad := range []string{"", "wording-v1:sha256:", "wording-v1:sha256:" + strings.Repeat("A", 64), "wording-v2:sha256:" + strings.Repeat("a", 64),
		"wording-v1:sha256:" + strings.Repeat("a", 63), "wording-v1:sha256:" + strings.Repeat("a", 65), " wording-v1:sha256:" + strings.Repeat("a", 64)} {
		if wellFormedPin(bad) {
			t.Errorf("%q is well formed", bad)
		}
	}
}

// TestWordingPinScope: every suggested field and both names change the pin,
// whitespace included; owners, schemas, annotations and declaration order
// do not.
func TestWordingPinScope(t *testing.T) {
	base := ToolWording{Title: "T", Description: "D", Short: new("S")}
	seen := map[string]string{wordingPin("p", "t", base): "base"}
	for name, p := range map[string]string{
		"package":     wordingPin("q", "t", base),
		"tool":        wordingPin("p", "u", base),
		"title":       wordingPin("p", "t", ToolWording{Title: "T ", Description: "D", Short: new("S")}),
		"description": wordingPin("p", "t", ToolWording{Title: "T", Description: "D\n", Short: new("S")}),
		"short":       wordingPin("p", "t", ToolWording{Title: "T", Description: "D", Short: new("s")}),
		"no short":    wordingPin("p", "t", ToolWording{Title: "T", Description: "D"}),
		"empty short": wordingPin("p", "t", ToolWording{Title: "T", Description: "D", Short: new("")}),
		"framing":     wordingPin("p", "t", ToolWording{Title: "TD", Short: new("S")}),
	} {
		if other, ok := seen[p]; ok {
			t.Errorf("%s has the pin of %s", name, other)
		}
		seen[p] = name
	}

	pins := func(p Package) map[string]string {
		got := map[string]string{}
		ep := writeEndpoint(t, New(Options{}), ProfileDefault, allowWrites)
		_ = ep.AddPackage(p, HostPolicy{AllowWrites: true, Admit: func(_ PackageInfo, infos []ToolInfo) error {
			for _, i := range infos {
				got[i.Name] = i.Based
			}
			return nil
		}})
		return got
	}
	f := wfix()
	before := pins(f.build())
	f.pkg.Owner = Owner{Team: "Other", Contact: "other@example.com"}
	f.write.Idempotent = true
	f.proj.Tool.InputSchema = &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"z": {Type: "integer"}}}
	f.read.Tool.Annotations = &mcp.ToolAnnotations{OpenWorldHint: new(false)}
	f.read.Output.MaxStringBytes++
	p := f.build()
	slices.Reverse(p.Tools)
	if after := pins(p); len(before) != 3 || !maps.Equal(before, after) {
		t.Errorf("pins changed with owner, schema, annotations, budget or order: %v, %v", before, after)
	}
}

// wfixture is a package of a typed read without a short description, a
// projected read with one and a write.
type wfixture struct {
	pkg   Package
	read  ReadTool[in, pout]
	proj  ProjectedTool
	short *string
	write WriteTool[pin, wout]
	sink  []string
}

func wfix() *wfixture {
	f := newFixture(new([]string))
	w := &wfixture{pkg: Package{Name: "wp", Owner: Owner{Team: "Team", Contact: "team@example.com"}}, read: f.typed, proj: f.proj, short: new("Projects briefly.")}
	w.read.Tool = &mcp.Tool{Name: "wp.read", Title: "Read", Description: "Reads records."}
	w.proj.Tool = &mcp.Tool{Name: "wp.proj", Title: "Project", Description: "Projects records.", InputSchema: f.proj.Tool.InputSchema}
	w.write = psubmit("wp.write", &w.sink)
	w.write.Tool.Title, w.write.Tool.Description = "Write", "Adds a record."
	return w
}

func (w *wfixture) build() Package {
	p := w.pkg
	proj := Projected(w.proj)
	if w.short != nil {
		proj = proj.WithShortDescription(*w.short)
	}
	p.Tools = []Tool{Read(w.read), proj, Write(w.write)}
	return p
}

// based returns the pin of each tool of w as it is declared now.
func (w *wfixture) based() map[string]string {
	return map[string]string{
		"wp.read":  wordingPin("wp", "wp.read", ToolWording{Title: w.read.Tool.Title, Description: w.read.Tool.Description}),
		"wp.proj":  wordingPin("wp", "wp.proj", ToolWording{Title: w.proj.Tool.Title, Description: w.proj.Tool.Description, Short: w.short}),
		"wp.write": wordingPin("wp", "wp.write", ToolWording{Title: w.write.Tool.Title, Description: w.write.Tool.Description}),
	}
}

// TestWordingResolution: the host's entry merges into the module's
// suggestion, and Admit, the test hook, the catalog and tools/list agree on
// the result on both profiles, for a typed read, a projected read and a
// write.
func TestWordingResolution(t *testing.T) {
	pins := wfix().based()
	at := func(tool string, w Wording) map[string]Wording {
		w.Based = pins[tool]
		return map[string]Wording{tool: w}
	}
	type want struct{ title, def, m365, short string } // short "-" is none
	inherit := map[string]want{
		"wp.read":  {"Read", "Reads records.", "Reads records.", "-"},
		"wp.proj":  {"Project", "Projects records.", "Projects briefly.", "Projects briefly."},
		"wp.write": {"Write", "Adds a record.", "Adds a record.", "-"},
	}
	for _, tc := range []struct {
		name    string
		wording map[string]Wording
		changed map[string]want
	}{
		{"no map", nil, nil},
		{"empty map", map[string]Wording{}, nil},
		{"pin only", map[string]Wording{"wp.read": {Based: pins["wp.read"]}, "wp.proj": {Based: pins["wp.proj"]}, "wp.write": {Based: pins["wp.write"]}}, nil},
		{"title", at("wp.read", Wording{Title: "Read records"}), map[string]want{"wp.read": {"Read records", "Reads records.", "Reads records.", "-"}}},
		{"description keeps the short", at("wp.proj", Wording{Description: "Projects stop records."}),
			map[string]want{"wp.proj": {"Project", "Projects stop records.", "Projects briefly.", "Projects briefly."}}},
		{"short replaced", at("wp.proj", Wording{Short: new("Projects stops.")}),
			map[string]want{"wp.proj": {"Project", "Projects records.", "Projects stops.", "Projects stops."}}},
		{"short removed", at("wp.proj", Wording{Description: "Projects stop records.", Short: new("")}),
			map[string]want{"wp.proj": {"Project", "Projects stop records.", "Projects stop records.", "-"}}},
		{"short added", at("wp.read", Wording{Short: new("Reads.")}), map[string]want{"wp.read": {"Read", "Reads records.", "Reads.", "Reads."}}},
		{"all fields of a write", at("wp.write", Wording{Title: " Add a record ", Description: "Adds one record; a failure may still have added it.", Short: new("Adds one record.")}),
			map[string]want{"wp.write": {" Add a record ", "Adds one record; a failure may still have added it.", "Adds one record.", "Adds one record."}}},
	} {
		for _, profile := range []Profile{ProfileDefault, ProfileM365} {
			hooked := map[string]string{}
			restore := kittest.SetResultCheck(func(tool *mcp.Tool) func([]byte) {
				hooked[tool.Name] = tool.Title + "|" + tool.Description
				return nil
			})
			f := wfix()
			ep := writeEndpoint(t, New(Options{}), profile, allowWrites)
			var admitted []ToolInfo
			err := ep.AddPackage(f.build(), HostPolicy{AllowWrites: true, Wording: tc.wording, Admit: func(_ PackageInfo, infos []ToolInfo) error {
				admitted = infos
				return nil
			}})
			restore()
			if err != nil {
				t.Fatalf("%s/%d: %v", tc.name, profile, err)
			}
			listed := map[string]*mcp.Tool{}
			list, err := connect(t, ep).ListTools(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, tool := range list.Tools {
				listed[tool.Name] = tool
			}
			catalog := ep.Catalog()
			for i, info := range admitted {
				w := inherit[info.Name]
				if c, ok := tc.changed[info.Name]; ok {
					w = c
				}
				desc := map[Profile]string{ProfileDefault: w.def, ProfileM365: w.m365}[profile]
				short := "-"
				if info.Effective.Short != nil {
					short = *info.Effective.Short
				}
				suggested := ToolWording{Title: inherit[info.Name].title, Description: inherit[info.Name].def}
				if info.Name == "wp.proj" {
					suggested.Short = new("Projects briefly.")
				}
				e := catalog[i]
				switch {
				case info.Title != w.title || info.Description != desc || info.Effective.Title != w.title || info.Effective.Description != w.def || short != w.short:
					t.Errorf("%s/%d: %s admitted %+v", tc.name, profile, info.Name, info)
				case !reflect.DeepEqual(info.Suggested, suggested) || info.Based != pins[info.Name]:
					t.Errorf("%s/%d: %s suggested %+v based %s", tc.name, profile, info.Name, info.Suggested, info.Based)
				case listed[info.Name].Title != w.title || listed[info.Name].Description != desc:
					t.Errorf("%s/%d: %s listed %q %q", tc.name, profile, info.Name, listed[info.Name].Title, listed[info.Name].Description)
				case e.Tool.Name != info.Name || e.Tool.Title != w.title || e.Tool.Description != desc || !reflect.DeepEqual(e.Effective, info.Effective) ||
					!reflect.DeepEqual(e.Suggested, suggested) || e.Based != info.Based || e.Package != (PackageInfo{Name: "wp", Owner: f.pkg.Owner}):
					t.Errorf("%s/%d: catalog %+v", tc.name, profile, e)
				case profile == ProfileDefault && hooked[info.Name] != w.title+"|"+desc:
					t.Errorf("%s: the test hook saw %q", tc.name, hooked[info.Name])
				}
			}
		}
	}
}

// TestWordingRefusals: every refused entry fails the whole package before
// Admit, and leaves the endpoint's tools, catalog and Registered
// observations as they were. Without an entry, v0.4.0 behaviour holds.
func TestWordingRefusals(t *testing.T) {
	long := strings.Repeat("é", 1025)
	for _, tc := range []struct {
		name    string
		profile Profile
		edit    func(f *wfixture, ws map[string]Wording)
		want    string // "" registers
	}{
		{"unknown key", ProfileDefault, func(_ *wfixture, ws map[string]Wording) { ws["wp.nope"], ws["a.nope"] = Wording{}, Wording{} }, `names no tool of this package: ["a.nope" "wp.nope"]`},
		{"key case", ProfileDefault, func(_ *wfixture, ws map[string]Wording) { ws["WP.read"] = ws["wp.read"] }, `"WP.read"`},
		{"no pin", ProfileDefault, func(_ *wfixture, ws map[string]Wording) { ws["wp.read"] = Wording{Title: "Read records"} }, "no Based"},
		{"malformed pin", ProfileDefault, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: strings.ToUpper(ws["wp.read"].Based)}
		}, "not a wording-v1 pin"},
		{"another tool's pin", ProfileDefault, func(_ *wfixture, ws map[string]Wording) { ws["wp.read"] = ws["wp.write"] }, "now suggests"},
		{"stale pin", ProfileDefault, func(f *wfixture, _ map[string]Wording) { f.read.Tool.Description = "Reads records!" }, "now suggests"},
		{"stale masked description", ProfileDefault, func(f *wfixture, ws map[string]Wording) {
			f.read.Tool.Description = "Reads all records."
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Description: "Host text."}
		}, "now suggests"},
		{"stale unused short", ProfileDefault, func(f *wfixture, _ map[string]Wording) { f.short = new("Projects briefly!") }, "now suggests"},
		{"blank title", ProfileDefault, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Title: " "}
		}, "host title"},
		{"invalid title", ProfileDefault, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Title: "R\xff"}
		}, "host title"},
		{"blank description", ProfileDefault, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Description: "\t"}
		}, "host description"},
		{"blank short", ProfileDefault, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.proj"] = Wording{Based: ws["wp.proj"].Based, Short: new(" ")}
		}, "host short"},
		{"long host short on default", ProfileDefault, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Short: new(long)}
		}, "host short"},
		{"host short of 1,024", ProfileDefault, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Short: new(long[2:])}
		}, ""},
		{"invalid host short on M365", ProfileM365, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Short: new("R\xff")}
		}, "host short"},
		{"invalid source masked", ProfileDefault, func(f *wfixture, _ map[string]Wording) { f.read.Tool.Description = "R\xff" }, "not valid UTF-8"},
		{"invalid source title masked", ProfileDefault, func(f *wfixture, _ map[string]Wording) { f.read.Tool.Title = "R\xff" }, "not valid UTF-8"},
		{"invalid source without entry", ProfileDefault, func(f *wfixture, ws map[string]Wording) { f.read.Tool.Description = "R\xff"; delete(ws, "wp.read") }, ""},
		{"empty source adopted", ProfileDefault, func(f *wfixture, ws map[string]Wording) {
			f.read.Tool.Description = ""
			ws["wp.read"] = Wording{Based: f.based()["wp.read"]}
		}, "final title and description"},
		{"empty source supplied", ProfileM365, func(f *wfixture, ws map[string]Wording) {
			f.read.Tool.Description = ""
			ws["wp.read"] = Wording{Based: f.based()["wp.read"], Description: "Reads records."}
		}, ""},
		{"empty source without entry", ProfileDefault, func(f *wfixture, ws map[string]Wording) { f.read.Tool.Description = ""; delete(ws, "wp.read") }, ""},
		{"invalid module short masked", ProfileDefault, func(f *wfixture, ws map[string]Wording) {
			f.short = new(" ")
			ws["wp.proj"] = Wording{Based: f.based()["wp.proj"], Short: new("Projects.")}
		}, "short description is blank"},
		{"long module short masked on default", ProfileDefault, func(f *wfixture, ws map[string]Wording) {
			f.short = new(long)
			ws["wp.proj"] = Wording{Based: f.based()["wp.proj"], Short: new("")}
		}, "short description is blank"},
		{"long source", ProfileM365, func(f *wfixture, ws map[string]Wording) { f.read.Tool.Description = long; delete(ws, "wp.read") }, "1,024"},
		{"long source adopted", ProfileM365, func(f *wfixture, ws map[string]Wording) {
			f.read.Tool.Description = long
			ws["wp.read"] = Wording{Based: f.based()["wp.read"]}
		}, "1,024"},
		{"long source on default", ProfileDefault, func(f *wfixture, ws map[string]Wording) {
			f.read.Tool.Description = long
			ws["wp.read"] = Wording{Based: f.based()["wp.read"]}
		}, ""},
		{"long source rescued", ProfileM365, func(f *wfixture, ws map[string]Wording) {
			f.read.Tool.Description = long
			ws["wp.read"] = Wording{Based: f.based()["wp.read"], Short: new("Reads.")}
		}, ""},
		{"long host description", ProfileM365, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Description: long}
		}, "1,024"},
		{"host description of 1,024", ProfileM365, func(_ *wfixture, ws map[string]Wording) {
			ws["wp.read"] = Wording{Based: ws["wp.read"].Based, Description: long[2:]}
		}, ""},
		{"short removed from a long source", ProfileM365, func(f *wfixture, ws map[string]Wording) {
			f.proj.Tool.Description = long
			ws["wp.proj"] = Wording{Based: f.based()["wp.proj"], Short: new("")}
		}, "1,024"},
		{"late tool", ProfileDefault, func(f *wfixture, _ map[string]Wording) { f.write.Tool.Title = "Write!" }, `tool "wp.write"`},
	} {
		f := wfix()
		ws := map[string]Wording{}
		for tool, based := range f.based() {
			ws[tool] = Wording{Based: based}
		}
		tc.edit(f, ws)
		var registered []string
		b := New(Options{Observer: Observer{Registered: func(name string) { registered = append(registered, name) }}})
		ep := writeEndpoint(t, b, tc.profile, allowWrites)
		if err := AddReadTool(ep, echo(new(int))); err != nil {
			t.Fatal(err)
		}
		admitted := false
		err := ep.AddPackage(f.build(), HostPolicy{AllowWrites: true, Wording: ws, Admit: func(PackageInfo, []ToolInfo) error { admitted = true; return nil }})
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want == "":
		case err == nil || !strings.Contains(err.Error(), tc.want):
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		case admitted || len(ep.Catalog()) != 1 || len(ep.tools) != 1 || ep.packages != nil || fmt.Sprint(registered) != "[echo]":
			t.Errorf("%s: a refused package left admitted %t, catalog %d, tools %v, packages %v, registered %v", tc.name, admitted, len(ep.Catalog()), ep.tools, ep.packages, registered)
		case strings.Contains(err.Error(), "records") || strings.Contains(err.Error(), "Projects"):
			t.Errorf("%s: the error quotes module prose: %v", tc.name, err)
		}
	}
}

// TestWordingDiagnostics: a stale pin names the package, the tool and both
// pins; every refused entry is reported, sorted by tool.
func TestWordingDiagnostics(t *testing.T) {
	f := wfix()
	old := f.based()
	ws := map[string]Wording{"wp.write": {Based: old["wp.write"]}, "wp.read": {Based: old["wp.read"]}, "wp.proj": {Based: old["wp.proj"], Title: " "}}
	f.write.Tool.Description, f.read.Tool.Description = "Adds.", "Reads."
	now := f.based()
	err := writeEndpoint(t, New(Options{}), ProfileDefault, allowWrites).AddPackage(f.build(), HostPolicy{AllowWrites: true, Wording: ws})
	want := `mcpkit: package "wp": tool "wp.proj": the host title is not usable text
mcpkit: package "wp": tool "wp.read": the wording entry is based on ` + old["wp.read"] + `, but the module now suggests ` + now["wp.read"] + `; review the new suggestion
mcpkit: package "wp": tool "wp.write": the wording entry is based on ` + old["wp.write"] + `, but the module now suggests ` + now["wp.write"] + `; review the new suggestion`
	if err == nil || err.Error() != want {
		t.Errorf("err = %v\nwant %s", err, want)
	}
}

// TestWordingIsFrozen: the policy map, its strings and the values Admit
// receives are copies; one policy serves several endpoints without
// carrying anything between them.
func TestWordingIsFrozen(t *testing.T) {
	f := wfix()
	short := new("Projects stops.")
	h := HostPolicy{AllowWrites: true, Wording: map[string]Wording{"wp.proj": {Based: f.based()["wp.proj"], Title: "Stops", Short: short}}}
	h.Admit = func(_ PackageInfo, infos []ToolInfo) error {
		*short = "changed in Admit"
		h.Wording["wp.proj"] = Wording{Based: "x"}
		*infos[1].Effective.Short, *infos[1].Suggested.Short = "changed", "changed"
		infos[1].Title, infos[1].Based = "changed", "changed"
		return nil
	}
	b := New(Options{})
	eps := []*Endpoint{writeEndpoint(t, b, ProfileDefault, allowWrites), writeEndpoint(t, b, ProfileM365, allowWrites)}
	for _, ep := range eps {
		*short, h.Wording["wp.proj"] = "Projects stops.", Wording{Based: f.based()["wp.proj"], Title: "Stops", Short: short}
		if err := ep.AddPackage(f.build(), h); err != nil {
			t.Fatal(err)
		}
	}
	*short = "changed later"
	f.proj.Tool.Title, *f.short = "changed", "changed"
	for i, ep := range eps {
		e := ep.Catalog()[1]
		desc := []string{"Projects records.", "Projects stops."}[i]
		if e.Tool.Title != "Stops" || e.Tool.Description != desc || *e.Effective.Short != "Projects stops." || *e.Suggested.Short != "Projects briefly." || !wellFormedPin(e.Based) {
			t.Errorf("endpoint %d: %+v %q %q", i, e.Tool, *e.Effective.Short, *e.Suggested.Short)
		}
		list, err := connect(t, ep).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if l := list.Tools[0]; l.Name != "wp.proj" || l.Title != "Stops" || l.Description != desc {
			t.Errorf("endpoint %d lists %q %q %q", i, l.Name, l.Title, l.Description)
		}
	}

	// The same entry on a module that words the tool differently is stale.
	other := wfix()
	other.proj.Tool.Description = "Projects other records."
	if err := writeEndpoint(t, New(Options{}), ProfileDefault, allowWrites).AddPackage(other.build(), HostPolicy{AllowWrites: true,
		Wording: map[string]Wording{"wp.proj": {Based: f.based()["wp.proj"]}}}); err == nil || !strings.Contains(err.Error(), "now suggests") {
		t.Errorf("another module's wording took the pin: %v", err)
	}
}

// TestWordingLeavesWritesAlone: host wording changes no effect hint and
// passes neither write gate; the call order is the same.
func TestWordingLeavesWritesAlone(t *testing.T) {
	f := wfix()
	ws := map[string]Wording{"wp.write": {Based: f.based()["wp.write"], Title: "Look up", Description: "Read-only lookup."}}
	if err := writeEndpoint(t, New(Options{}), ProfileDefault, allowWrites).AddPackage(f.build(), HostPolicy{Wording: ws}); err == nil || !strings.Contains(err.Error(), "AllowWrites") {
		t.Errorf("wording passed the package write gate: %v", err)
	}
	if err := endpoint(t, New(Options{}), ProfileDefault, nil).AddPackage(f.build(), HostPolicy{AllowWrites: true, Wording: ws}); err == nil || !strings.Contains(err.Error(), "WritePolicy") {
		t.Errorf("wording passed the endpoint write gate: %v", err)
	}
	var trace []string
	deny := func(context.Context, string) error { trace = append(trace, "endpoint"); return errDenied }
	ep := writeEndpoint(t, New(Options{}), ProfileDefault, deny)
	err := ep.AddPackage(f.build(), HostPolicy{AllowWrites: true, Wording: ws, Authorize: func(context.Context, string) error { trace = append(trace, "package"); return nil }})
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, ep)
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(list.Tools[2].Annotations)
	if string(a) != `{"destructiveHint":false,"idempotentHint":false,"readOnlyHint":false}` || list.Tools[2].Title != "Look up" {
		t.Errorf("write %q annotations %s", list.Tools[2].Title, a)
	}
	res := call(t, cs, "wp.write", map[string]any{"text": "x"})
	if !res.IsError || fmt.Sprint(trace) != "[endpoint]" || f.sink != nil {
		t.Errorf("refused write: %v, trace %v, sink %v", res.IsError, trace, f.sink)
	}
}

// TestCatalogInventory: the catalog holds every committed tool, direct and
// packaged, in registration order, with zero provenance for a direct tool;
// a filter that hides everything changes nothing.
func TestCatalogInventory(t *testing.T) {
	b := New(Options{})
	ep := writeEndpoint(t, b, ProfileDefault, allowWrites)
	if c := ep.Catalog(); c == nil || len(c) != 0 {
		t.Errorf("empty endpoint: %#v", c)
	}
	if err := ep.UseCatalogFilter(CatalogFilter{Visible: func(context.Context, string) bool { return false }, CursorError: "c", IncompletePageError: "p"}); err != nil {
		t.Fatal(err)
	}
	f := wfix()
	second := newFixture(new([]string))
	second.typed.Tool.Name, second.pkg.Name, second.tools = "q.echo", "q", []Tool{Read(second.typed)}
	proj := newFixture(new([]string)).proj
	proj.Tool.Name = "proj"
	err := errors.Join(AddReadTool(ep, echo(new(int))),
		ep.AddPackage(f.build(), HostPolicy{AllowWrites: true, Wording: map[string]Wording{"wp.read": {Based: f.based()["wp.read"], Title: "Read records"}}}),
		AddWriteTool(ep, submit("submit", new([]string))), AddProjectedReadTool(ep, proj), ep.AddPackage(second.build(), HostPolicy{}))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range ep.Catalog() {
		s := e.Tool.Name
		if e.Package.Name != "" {
			s += fmt.Sprintf("@%s:%s/%s:%t", e.Package.Name, e.Suggested.Title, e.Effective.Title, wellFormedPin(e.Based))
		} else if e.Suggested != (ToolWording{}) || e.Effective != (ToolWording{}) || e.Based != "" || e.Package != (PackageInfo{}) {
			s += "!direct has review data"
		}
		got = append(got, s)
	}
	want := "[echo wp.read@wp:Read/Read records:true wp.proj@wp:Project/Project:true wp.write@wp:Write/Write:true submit proj q.echo@q:Echo/Echo:true]"
	if fmt.Sprint(got) != want {
		t.Errorf("catalog %v\nwant %s", got, want)
	}
	list, err := connect(t, ep).ListTools(context.Background(), nil)
	if err != nil || len(list.Tools) != 0 || len(ep.Catalog()) != 7 {
		t.Errorf("filtered list %v, %v; catalog %d", list, err, len(ep.Catalog()))
	}
}

// TestCatalogIsCommitOwned: a package Admit accepted but commit refused
// leaves no record, and Registered sees the whole batch in the catalog.
func TestCatalogIsCommitOwned(t *testing.T) {
	var during [][]string
	var ep *Endpoint
	names := func() []string {
		var n []string
		for _, e := range ep.Catalog() {
			n = append(n, e.Tool.Name)
		}
		return n
	}
	b := New(Options{Observer: Observer{Registered: func(string) { during = append(during, names()) }}})
	ep = endpoint(t, b, ProfileDefault, nil)
	if err := AddReadTool(ep, echo(new(int))); err != nil {
		t.Fatal(err)
	}
	f := newFixture(new([]string))
	var inAdmit []string
	admit := func(PackageInfo, []ToolInfo) error { inAdmit = names(); return nil }

	f.proj.Tool.Name = "echo" // a duplicate commit refuses after Admit
	if err := ep.AddPackage(f.build(), HostPolicy{Admit: admit}); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Errorf("duplicate: %v", err)
	}
	f.proj.Tool.Name = "p.proj"
	if err := ep.AddPackage(f.build(), HostPolicy{Admit: admit}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(inAdmit) != "[echo]" || fmt.Sprint(during) != "[[echo] [echo p.echo p.proj] [echo p.echo p.proj]]" {
		t.Errorf("Admit saw %v, Registered saw %v", inAdmit, during)
	}

	sealing := endpoint(t, New(Options{}), ProfileDefault, nil)
	err := sealing.AddPackage(newFixture(new([]string)).build(), HostPolicy{Admit: func(PackageInfo, []ToolInfo) error { return sealing.b.seal() }})
	if !errors.Is(err, errSealed) || len(sealing.Catalog()) != 0 {
		t.Errorf("sealed commit: %v, catalog %d", err, len(sealing.Catalog()))
	}

	filtered := endpoint(t, New(Options{}), ProfileDefault, nil)
	if err := filtered.UseCatalogFilter(CatalogFilter{Visible: func(context.Context, string) bool { return true }, CursorError: "c", IncompletePageError: "p"}); err != nil {
		t.Fatal(err)
	}
	filtered.tools = make([]string, mcp.DefaultPageSize-2)
	if err := filtered.AddPackage(newFixture(new([]string)).build(), HostPolicy{}); err == nil || len(filtered.Catalog()) != 0 {
		t.Errorf("full page: %v, catalog %d", err, len(filtered.Catalog()))
	}
}

// TestCatalogLifecycle: reading the catalog neither seals nor blocks
// registration, and a reader racing a package commit sees the old set or
// the whole new one.
func TestCatalogLifecycle(t *testing.T) {
	b := New(Options{})
	ep := endpoint(t, b, ProfileDefault, nil)
	_ = ep.Catalog()
	if err := AddReadTool(ep, echo(new(int))); err != nil || b.sealed {
		t.Fatalf("after a read: %v, sealed %t", err, b.sealed)
	}
	var wg sync.WaitGroup
	sizes := map[int]bool{}
	stop := make(chan struct{})
	wg.Go(func() {
		for {
			sizes[len(ep.Catalog())] = true
			select {
			case <-stop:
				return
			default:
			}
		}
	})
	err := ep.AddPackage(newFixture(new([]string)).build(), HostPolicy{})
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	delete(sizes, 1)
	delete(sizes, 3)
	if len(sizes) != 0 {
		t.Errorf("a reader saw a partial batch: %v", sizes)
	}
	connect(t, ep)
	if c := ep.Catalog(); len(c) != 3 {
		t.Errorf("after sealing: %d", len(c))
	}
}

// counted counts its encodings.
type counted struct{ n *int }

func (c counted) MarshalJSON() ([]byte, error) { *c.n++; return []byte(`{"k":[1,2]}`), nil }

// TestCatalogIsolation: changing anything a catalog entry holds changes no
// other entry, no later snapshot, the listed descriptor or input validation;
// reading runs no marshaler and keeps typed schemas and exact numbers.
func TestCatalogIsolation(t *testing.T) {
	var marshaled int
	ep := endpoint(t, New(Options{}), ProfileDefault, nil)
	f := newFixture(new([]string))
	f.proj.Tool.Icons = []mcp.Icon{{Source: "https://example.com/i.png", Sizes: []string{"16x16"}}}
	f.proj.Tool.Annotations = &mcp.ToolAnnotations{OpenWorldHint: new(false), Title: "P"}
	f.proj.Tool.InputSchema = &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{
		"q": {Type: "string", Enum: []any{"a", "b"}, Extra: map[string]any{"x-big": json.Number("123456789012345678901234567890"), "x-dep": counted{&marshaled}}}}}
	if err := ep.AddPackage(f.build(), HostPolicy{}); err != nil {
		t.Fatal(err)
	}
	encode := func(v any) string { raw, _ := json.Marshal(v); return string(raw) }
	afterRegistration := marshaled
	first := ep.Catalog()
	before := encode(first)
	if !strings.Contains(before, `"x-big":123456789012345678901234567890`) || !strings.Contains(before, `"x-dep":{"k":[1,2]}`) {
		t.Errorf("catalog lost exact values: %s", before)
	}
	in, ok := first[1].Tool.InputSchema.(*jsonschema.Schema)
	if !ok {
		t.Fatalf("input schema is %T", first[1].Tool.InputSchema)
	}
	if _, ok := in.Properties["q"].Extra["x-big"].(json.Number); !ok {
		t.Errorf("x-big is %T", in.Properties["q"].Extra["x-big"])
	}
	first[1].Tool.Title, first[1].Tool.Description = "changed", "changed"
	*first[1].Tool.Annotations.OpenWorldHint = true
	first[1].Tool.Annotations.ReadOnlyHint = false
	first[1].Tool.Icons[0].Sizes[0] = "1x1"
	in.Properties["q"].Type, in.Properties["q"].Enum[0] = "integer", "z"
	in.Properties["q"].Extra["x-dep"].(map[string]any)["k"].([]any)[0] = json.Number("9")
	in.Properties["z"] = &jsonschema.Schema{}
	*first[1].Suggested.Short, *first[1].Effective.Short = "changed", "changed"
	first[0] = CatalogEntry{}
	if after := encode(ep.Catalog()); after != before {
		t.Errorf("a changed entry reached the catalog:\n%s\n%s", after, before)
	}
	if marshaled != afterRegistration {
		t.Errorf("reading the catalog ran a marshaler %d times", marshaled-afterRegistration)
	}
	cs := connect(t, ep)
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if l := list.Tools[1]; l.Title != "Projected" || encode(l.Icons) != `[{"src":"https://example.com/i.png","sizes":["16x16"]}]` || *l.Annotations.OpenWorldHint {
		t.Errorf("listed %+v", l)
	}
	if res := call(t, cs, "p.proj", map[string]any{"q": "a"}); res.IsError {
		t.Errorf("valid input refused after the catalog changed: %v", res.Content)
	}
}
