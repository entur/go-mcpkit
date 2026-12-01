package catalogtest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/httpguard"
	"github.com/entur/go-mcpkit/mcpkittest/catalogtest"
	"github.com/entur/go-mcpkit/output"
)

var budget = output.Policy{MaxEnvelopeBytes: 4 * output.KiB, MaxStringBytes: 512}

type lookupIn struct {
	ID string `json:"id" jsonschema:"the record id"`
}

type lookupOut struct {
	Name string `json:"name"`
}

// calls counts handler and authorizer runs: the helpers run none.
type calls struct{ n int }

func (c *calls) handle(context.Context, *mcp.CallToolRequest, lookupIn) (lookupOut, error) {
	c.n++
	return lookupOut{}, nil
}

func (c *calls) authorize(context.Context, string) error { c.n++; return nil }

// records is a module's package: a typed read with a short description, a
// projected read with nested schema prose and exact numbers, and a write.
func records(c *calls) mcpkit.Package {
	failures := mcpkit.Failures{Fallback: "The request failed; it may still have been recorded."}
	return mcpkit.Package{Name: "records", Owner: mcpkit.Owner{Team: "Records", Contact: "records@example.com"}, Tools: []mcpkit.Tool{
		mcpkit.Write(mcpkit.WriteTool[lookupIn, lookupOut]{Tool: &mcp.Tool{Name: "record_add", Title: "Add a record", Description: "Adds a record."},
			Output: budget, Failures: failures, Handle: c.handle}),
		mcpkit.Read(mcpkit.ReadTool[lookupIn, lookupOut]{Tool: &mcp.Tool{Name: "record_get", Title: "Get a record", Description: "Gets a record by id."},
			Output: budget, Failures: failures, Handle: c.handle}).WithShortDescription("Gets a record."),
		mcpkit.Projected(mcpkit.ProjectedTool{
			Tool: &mcp.Tool{Name: "record_find", Title: "Find records", Description: "Finds records <by> prefix & kind.",
				Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(false)},
				InputSchema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{
					"prefix": {Type: "string", Description: "the id prefix", Examples: []any{"b", "a"}},
					"kind":   {Type: "string", Enum: []any{"z", "a"}, Extra: map[string]any{"x-max": json.Number("123456789012345678901234567890")}},
					"page":   {Type: "object", Properties: map[string]*jsonschema.Schema{"size": {Type: "integer", Description: "nested prose", Maximum: new(50.0)}}},
				}}},
			DataSchema: &jsonschema.Schema{Type: "object"}, Output: budget, Failures: failures,
			Handle: func(context.Context, *mcp.CallToolRequest, map[string]any, error) (any, bool, error) {
				c.n++
				return map[string]any{}, false, nil
			}}),
	}}
}

func rule(t testing.TB) mcpkit.Instructions {
	t.Helper()
	r, err := mcpkit.UntrustedDataRule(mcpkit.English, "a record", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func passThrough(next http.Handler) http.Handler { return next }

// protected is a Protected endpoint with writes, on b.
func protected(t testing.TB, b *mcpkit.Builder, name string, profile mcpkit.Profile, c *calls) *mcpkit.Endpoint {
	t.Helper()
	ep, err := b.Endpoint(name, mcpkit.EndpointOptions{Implementation: mcp.Implementation{Name: "records", Version: "1"},
		Access: mcpkit.Protected(passThrough, "test"), Instructions: rule(t), Profile: profile,
		Writes: &mcpkit.WritePolicy{Authorize: c.authorize}})
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func TestSuggestions(t *testing.T) {
	var c calls
	got, err := catalogtest.Suggestions(records(&c))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range got {
		names = append(names, s.Name)
		if s.Package.Name != "records" || s.Package.Owner.Team != "Records" || !strings.HasPrefix(s.Based, "wording-v1:sha256:") {
			t.Errorf("%+v", s)
		}
	}
	if fmt.Sprint(names) != "[record_add record_find record_get]" || got[2].Wording.Description != "Gets a record by id." || *got[2].Wording.Short != "Gets a record." || got[0].Wording.Short != nil {
		t.Errorf("suggestions %+v", got)
	}
	if c.n != 0 {
		t.Errorf("the probe ran %d handlers or authorizers", c.n)
	}

	// The pins are the ones registration checks.
	ws := map[string]mcpkit.Wording{}
	for _, s := range got {
		ws[s.Name] = mcpkit.Wording{Based: s.Based}
	}
	if err := protected(t, mcpkit.New(mcpkit.Options{}), "e", mcpkit.ProfileDefault, &c).AddPackage(records(&c), mcpkit.HostPolicy{AllowWrites: true, Wording: ws}); err != nil {
		t.Errorf("the suggested pins do not register: %v", err)
	}

	// A missing description is a suggestion a host can complete.
	p := records(&c)
	p.Tools = p.Tools[:1]
	p.Tools[0] = mcpkit.Write(mcpkit.WriteTool[lookupIn, lookupOut]{Tool: &mcp.Tool{Name: "record_add", Title: "Add"}, Output: budget,
		Failures: mcpkit.Failures{Fallback: "failed"}, Handle: c.handle})
	if got, err := catalogtest.Suggestions(p); err != nil || len(got) != 1 || got[0].Wording.Description != "" {
		t.Errorf("empty description: %+v, %v", got, err)
	}

	// Invalid source UTF-8 and a package that does not prepare are errors,
	// never the probe's own sentinel.
	p.Tools[0] = mcpkit.Read(mcpkit.ReadTool[lookupIn, lookupOut]{Tool: &mcp.Tool{Name: "record_get", Title: "Get", Description: "G\xff"}, Output: budget,
		Failures: mcpkit.Failures{Fallback: "failed"}, Handle: c.handle})
	if _, err := catalogtest.Suggestions(p); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("invalid UTF-8: %v", err)
	}
	p.Tools[0] = mcpkit.Read(mcpkit.ReadTool[lookupIn, lookupOut]{Tool: &mcp.Tool{Name: "record_get"}, Output: budget,
		Failures: mcpkit.Failures{Fallback: "failed"}, Handle: c.handle})
	if _, err := catalogtest.Suggestions(p); err == nil || !strings.Contains(err.Error(), "no title") || strings.Contains(err.Error(), "probe") {
		t.Errorf("invalid package: %v", err)
	}
}

// catalogs builds one endpoint per profile with a direct tool and the
// package, registered in the given order, and returns their catalogs.
func catalogs(t testing.TB, packageFirst bool) map[mcpkit.Profile][]mcpkit.CatalogEntry {
	t.Helper()
	out := map[mcpkit.Profile][]mcpkit.CatalogEntry{}
	for _, profile := range []mcpkit.Profile{mcpkit.ProfileDefault, mcpkit.ProfileM365} {
		var c calls
		ep := protected(t, mcpkit.New(mcpkit.Options{}), "e", profile, &c)
		direct := func() error {
			return mcpkit.AddReadTool(ep, mcpkit.ReadTool[lookupIn, lookupOut]{Tool: &mcp.Tool{Name: "echo", Title: "Echo", Description: "Echoes an id."},
				Output: budget, Failures: mcpkit.Failures{Fallback: "failed"}, Handle: c.handle})
		}
		pkg := func() error {
			s, err := catalogtest.Suggestions(records(&c))
			if err != nil {
				return err
			}
			return ep.AddPackage(records(&c), mcpkit.HostPolicy{AllowWrites: true, Wording: map[string]mcpkit.Wording{
				"record_get": {Based: s[2].Based, Description: "Gets one record by its id; use record_find to search.", Short: new("")},
			}})
		}
		steps := []func() error{direct, pkg}
		if packageFirst {
			steps[0], steps[1] = pkg, direct
		}
		for _, step := range steps {
			if err := step(); err != nil {
				t.Fatal(err)
			}
		}
		out[profile] = ep.Catalog()
	}
	return out
}

const wantM365 = `{
  "format": "go-mcpkit-catalog-v1",
  "profile": "m365",
  "tools": [
    {
      "descriptor": {
        "annotations": {
          "idempotentHint": false,
          "readOnlyHint": true
        },
        "description": "Echoes an id.",
        "inputSchema": {
          "additionalProperties": false,
          "properties": {
            "id": {
              "description": "the record id",
              "type": "string"
            }
          },
          "required": [
            "id"
          ],
          "type": "object"
        },
        "name": "echo",
        "title": "Echo"
      },
      "review": {
        "origin": "direct"
      }
    },
    {
      "descriptor": {
        "annotations": {
          "destructiveHint": false,
          "idempotentHint": false,
          "readOnlyHint": false
        },
        "description": "Adds a record.",
        "inputSchema": {
          "additionalProperties": false,
          "properties": {
            "id": {
              "description": "the record id",
              "type": "string"
            }
          },
          "required": [
            "id"
          ],
          "type": "object"
        },
        "name": "record_add",
        "title": "Add a record"
      },
      "review": {
        "based": "BASED_ADD",
        "effective": {
          "description": "Adds a record.",
          "short": null,
          "title": "Add a record"
        },
        "origin": "package",
        "package": {
          "contact": "records@example.com",
          "name": "records",
          "team": "Records"
        },
        "suggested": {
          "description": "Adds a record.",
          "short": null,
          "title": "Add a record"
        }
      }
    },
    {
      "descriptor": {
        "annotations": {
          "idempotentHint": false,
          "openWorldHint": false,
          "readOnlyHint": true
        },
        "description": "Finds records <by> prefix & kind.",
        "inputSchema": {
          "properties": {
            "kind": {
              "enum": [
                "z",
                "a"
              ],
              "type": "string",
              "x-max": 123456789012345678901234567890
            },
            "page": {
              "properties": {
                "size": {
                  "description": "nested prose",
                  "maximum": 50,
                  "type": "integer"
                }
              },
              "type": "object"
            },
            "prefix": {
              "description": "the id prefix",
              "examples": [
                "b",
                "a"
              ],
              "type": "string"
            }
          },
          "type": "object"
        },
        "name": "record_find",
        "title": "Find records"
      },
      "review": {
        "based": "BASED_FIND",
        "effective": {
          "description": "Finds records <by> prefix & kind.",
          "short": null,
          "title": "Find records"
        },
        "origin": "package",
        "package": {
          "contact": "records@example.com",
          "name": "records",
          "team": "Records"
        },
        "suggested": {
          "description": "Finds records <by> prefix & kind.",
          "short": null,
          "title": "Find records"
        }
      }
    },
    {
      "descriptor": {
        "annotations": {
          "idempotentHint": false,
          "readOnlyHint": true
        },
        "description": "Gets one record by its id; use record_find to search.",
        "inputSchema": {
          "additionalProperties": false,
          "properties": {
            "id": {
              "description": "the record id",
              "type": "string"
            }
          },
          "required": [
            "id"
          ],
          "type": "object"
        },
        "name": "record_get",
        "title": "Get a record"
      },
      "review": {
        "based": "BASED_GET",
        "effective": {
          "description": "Gets one record by its id; use record_find to search.",
          "short": null,
          "title": "Get a record"
        },
        "origin": "package",
        "package": {
          "contact": "records@example.com",
          "name": "records",
          "team": "Records"
        },
        "suggested": {
          "description": "Gets a record by id.",
          "short": "Gets a record.",
          "title": "Get a record"
        }
      }
    }
  ]
}
`

func TestRender(t *testing.T) {
	s, err := catalogtest.Suggestions(records(new(calls)))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer("BASED_ADD", s[0].Based, "BASED_FIND", s[1].Based, "BASED_GET", s[2].Based).Replace(wantM365)
	first, second := catalogs(t, false), catalogs(t, true)
	before := fmt.Sprintf("%+v", first[mcpkit.ProfileM365])
	got, err := catalogtest.Render(first[mcpkit.ProfileM365], mcpkit.ProfileM365)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("m365 golden:\n%s", got)
	}
	if after := fmt.Sprintf("%+v", first[mcpkit.ProfileM365]); after != before {
		t.Error("Render changed its input")
	}
	again, err := catalogtest.Render(second[mcpkit.ProfileM365], mcpkit.ProfileM365)
	if err != nil || !bytes.Equal(again, got) {
		t.Errorf("registration order changed the golden: %v\n%s", err, again)
	}

	// The default profile keeps the output schema the M365 one leaves out.
	def, err := catalogtest.Render(first[mcpkit.ProfileDefault], mcpkit.ProfileDefault)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(def, []byte("{\n  \"format\": \"go-mcpkit-catalog-v1\",\n  \"profile\": \"default\",")) ||
		bytes.Count(def, []byte(`"outputSchema"`)) != 4 || bytes.Contains(got, []byte(`"outputSchema"`)) ||
		!bytes.Contains(def, []byte(`"description": "Gets one record by its id; use record_find to search.",`)) {
		t.Errorf("default golden:\n%s", def)
	}
}

func TestRenderRefusals(t *testing.T) {
	good := catalogs(t, false)[mcpkit.ProfileDefault]
	with := func(edit func([]mcpkit.CatalogEntry) []mcpkit.CatalogEntry) []mcpkit.CatalogEntry {
		return edit(catalogs(t, false)[mcpkit.ProfileDefault])
	}
	for _, tc := range []struct {
		name    string
		entries []mcpkit.CatalogEntry
		profile mcpkit.Profile
		want    string
	}{
		{"profile", good, mcpkit.Profile(7), "unknown profile"},
		{"nil tool", with(func(c []mcpkit.CatalogEntry) []mcpkit.CatalogEntry { c[1].Tool = nil; return c }), mcpkit.ProfileDefault, "entry 1 has no descriptor"},
		{"duplicate", with(func(c []mcpkit.CatalogEntry) []mcpkit.CatalogEntry { return append(c, c[2]) }), mcpkit.ProfileDefault, `"record_get" appears twice`},
		{"malformed raw schema", with(func(c []mcpkit.CatalogEntry) []mcpkit.CatalogEntry {
			c[0].Tool.InputSchema = json.RawMessage(`{"type":`)
			return c
		}), mcpkit.ProfileDefault, `"echo": encode descriptor`},
		{"unencodable schema", with(func(c []mcpkit.CatalogEntry) []mcpkit.CatalogEntry {
			c[3].Tool.InputSchema.(*jsonschema.Schema).Maximum = new(math.NaN())
			return c
		}), mcpkit.ProfileDefault, `encode descriptor`},
		{"channel", with(func(c []mcpkit.CatalogEntry) []mcpkit.CatalogEntry { c[3].Tool.OutputSchema = make(chan int); return c }), mcpkit.ProfileDefault, `encode descriptor`},
	} {
		got, err := catalogtest.Render(tc.entries, tc.profile)
		if got != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	if got, err := catalogtest.Render(nil, mcpkit.ProfileDefault); err != nil || string(got) != "{\n  \"format\": \"go-mcpkit-catalog-v1\",\n  \"profile\": \"default\",\n  \"tools\": []\n}\n" {
		t.Errorf("empty catalog: %q, %v", got, err)
	}
}

// inMemory serves requests with h directly, with no socket.
type inMemory struct{ h http.Handler }

func (m inMemory) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	m.h.ServeHTTP(rec, r.Clone(r.Context()))
	return rec.Result(), nil
}

// list returns every tool an unfiltered tools/list serves at path, over
// every page, each as exact JSON.
func list(t testing.TB, client *http.Client, path string) (tools []map[string]any, pages int) {
	t.Helper()
	cursor := ""
	for {
		params := `{}`
		if cursor != "" {
			params = `{"cursor":"` + cursor + `"}`
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://catalogtest"+path,
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":`+params+`}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(resp.Body)
		dec.UseNumber()
		var msg struct {
			Result struct {
				Tools      []map[string]any `json:"tools"`
				NextCursor string           `json:"nextCursor"`
			} `json:"result"`
			Error any `json:"error"`
		}
		err = errors.Join(dec.Decode(&msg), resp.Body.Close())
		if err != nil || msg.Error != nil {
			t.Fatalf("tools/list: %v %v", err, msg.Error)
		}
		tools, pages = append(tools, msg.Result.Tools...), pages+1
		if cursor = msg.Result.NextCursor; cursor == "" {
			return tools, pages
		}
	}
}

// TestCatalogMatchesTheWire: on both profiles, every catalog descriptor,
// encoded the way the SDK encodes it, is the descriptor an unfiltered
// tools/list serves, over several pages; a filtered list is a subset the
// catalog ignores.
func TestCatalogMatchesTheWire(t *testing.T) {
	var c calls
	b := mcpkit.New(mcpkit.Options{})
	var routes []mcpkit.Route
	eps := map[string]*mcpkit.Endpoint{}
	for _, profile := range []mcpkit.Profile{mcpkit.ProfileDefault, mcpkit.ProfileM365} {
		name := fmt.Sprint("p", profile)
		ep := protected(t, b, name, profile, &c)
		if err := ep.AddPackage(records(&c), mcpkit.HostPolicy{AllowWrites: true}); err != nil {
			t.Fatal(err)
		}
		for i := range mcp.DefaultPageSize {
			err := mcpkit.AddProjectedReadTool(ep, mcpkit.ProjectedTool{
				Tool: &mcp.Tool{Name: fmt.Sprintf("direct_%04d", i), Title: "Direct", Description: "A direct tool.",
					InputSchema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{"n": {Type: "integer", Minimum: new(1.5), Description: "count"}}}},
				DataSchema: &jsonschema.Schema{Type: "object"}, Output: budget, Failures: mcpkit.Failures{Fallback: "failed"},
				Handle: func(context.Context, *mcp.CallToolRequest, map[string]any, error) (any, bool, error) {
					return nil, false, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		eps[name] = ep
		routes = append(routes, mcpkit.Route{Path: "/" + name, Endpoint: ep})
	}
	filtered := protected(t, b, "filtered", mcpkit.ProfileDefault, &c)
	err := errors.Join(filtered.AddPackage(records(&c), mcpkit.HostPolicy{AllowWrites: true}),
		filtered.UseCatalogFilter(mcpkit.CatalogFilter{Visible: func(_ context.Context, tool string) bool { return tool == "record_get" }, CursorError: "c", IncompletePageError: "p"}))
	if err != nil {
		t.Fatal(err)
	}
	h, err := b.Handler(mcpkit.HTTPOptions{Routes: append(routes, mcpkit.Route{Path: "/filtered", Endpoint: filtered}),
		Limiter: httpguard.NewSubjectLimiter(rate.Inf, 1, time.Minute), Subject: func(context.Context) (string, bool) { return "t", true },
		BodyBytes: 1 << 20, WriteDeadline: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: inMemory{h}}
	for name, ep := range eps {
		wire, pages := list(t, client, "/"+name)
		catalog := ep.Catalog()
		if pages < 2 || len(wire) != len(catalog) || len(catalog) != mcp.DefaultPageSize+3 {
			t.Fatalf("%s: %d pages, %d listed, %d in the catalog", name, pages, len(wire), len(catalog))
		}
		listed := map[string]map[string]any{}
		for _, tool := range wire {
			listed[tool["name"].(string)] = tool
		}
		for _, e := range catalog {
			raw, err := json.Marshal(e.Tool)
			if err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var mine map[string]any
			if err := dec.Decode(&mine); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(mine, listed[e.Tool.Name]) {
				t.Errorf("%s: %s differs:\n%s\n%v", name, e.Tool.Name, raw, listed[e.Tool.Name])
			}
		}
	}
	if wire, _ := list(t, client, "/filtered"); len(wire) != 1 || len(filtered.Catalog()) != 3 {
		t.Errorf("filtered: %d listed, %d in the catalog", len(wire), len(filtered.Catalog()))
	}
	if c.n != 0 {
		t.Errorf("%d handlers or authorizers ran", c.n)
	}
}
