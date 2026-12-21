# go-mcpkit

Shared Go building blocks for Entur's [Model Context Protocol](https://modelcontextprotocol.io) (MCP) servers: tools whose results all cross one trust boundary, served over stdio or stateless HTTP. Tools are read-only by default. Hosts explicitly enable writes.

**Status:** `v0.1.0`. The API may still change before 1.0.

```sh
go get github.com/entur/go-mcpkit # Go 1.27.5 or later
```

## The locked contract

Every server built with the kit behaves the same on the wire. The normative description is [doc/contract.md](doc/contract.md); in short:

- Every successful tool result, also one inline in a completed task, is a schema-v2 envelope `{schema_version, event_id, untrusted_data}`; server data lives only below `untrusted_data`.
- A call that fails inside a registered tool returns one of its fixed error texts, chosen at registration; an error's own text is never rendered. SDK protocol errors (an unknown tool name, say) are JSON-RPC errors.
- The transport is stateless with JSON responses. Tools by default (prompts, resources and completions are opt-in content), `listChanged: false`, no logging capability, `private` cache scope on every cacheable result.
- Descriptors and schemas are frozen at registration. A `WriteTool` defaults to `Additive` and requires a `Protected` HTTP endpoint with a `WritePolicy` whose authorizer runs on every write call. Packaged writes also require `HostPolicy.AllowWrites` ([ADR 0003](doc/adr/0003-write-tools.adoc)). A failed write is never proof that nothing was written.
- A write declared with `Prepare` instead of `Handle` needs approval of its exact content: it is served only on an endpoint whose `WritePolicy` has an `Approval`, and each call first asks the client, through a 2026-07-28 multi-round-trip form elicitation, to confirm the exact review text before the prepared plan commits ([ADR 0005](doc/adr/0005-write-approval.adoc)). This is client-attested confirmation, never proof that a person saw the text.
- `Update` and `SoftDelete` always require `Prepare` and an exact tool name and effect in `WritePolicy.AllowedChanges`. A packaged tool needs the same entry in `HostPolicy.AllowedChanges`. The host must [check permissions and revisions and store a receipt atomically](doc/contract.md#updates-and-soft-deletes). Deletion requires a working trash bin for application data. Infrastructure deletion and permanent erasure are excluded ([ADR 0008](doc/adr/0008-updates-and-deletes.adoc)).
- Over HTTP, a read tool the host registers directly with a task policy can answer a client that declares the MCP tasks extension `io.modelcontextprotocol/tasks` (2026-07-28) with a task; `tasks/get` runs the tool again from a sealed handle, and nothing is stored ([ADR 0007](doc/adr/0007-tasks.adoc)). A completed task inlines its run's result: the envelope for a success, the failure text with `isError: true` for a tool error.
- Each endpoint states an access posture and a reason: `Protected` (HTTP behind the application's authentication), `PublicReadOnly`, or `LocalProcess` (stdio only). The zero value is refused.
- HTTP guards run in a fixed order: panic recovery, security headers, write deadline, body cap, authentication, subject rate limit, transport.
- `enturauth` makes a `Protected` endpoint an OAuth resource server for one Entur Auth0 issuer; the bearer never reaches a tool handler.

## Quick start

A local server over stdio with one tool:

```go
package main

import (
	"context"
	"log"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/output"
)

type in struct {
	Text string `json:"text" jsonschema:"the text to echo"`
}
type out struct {
	Text string `json:"text"`
}

func main() {
	rule, err := mcpkit.UntrustedDataRule(mcpkit.English, "an echo result", "", "Use echo to repeat text.")
	if err != nil {
		log.Fatal(err)
	}
	ep, err := mcpkit.New(mcpkit.Options{}).Endpoint("echo", mcpkit.EndpointOptions{
		Implementation: mcp.Implementation{Name: "echo", Version: "0.1.0"},
		Access:         mcpkit.LocalProcess("started by the user's own MCP client"),
		Instructions:   rule,
	})
	if err != nil {
		log.Fatal(err)
	}
	err = mcpkit.AddReadTool(ep, mcpkit.ReadTool[in, out]{
		Tool:     &mcp.Tool{Name: "echo", Title: "Echo", Description: "Echoes the text."},
		Output:   output.Policy{MaxEnvelopeBytes: 4 * output.KiB, MaxStringBytes: 512},
		Failures: mcpkit.Failures{Fallback: "The lookup failed."},
		Handle:   func(_ context.Context, _ *mcp.CallToolRequest, i in) (out, error) { return out(i), nil },
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := ep.RunStdio(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

[example_test.go](example_test.go) has runnable examples of a protected HTTP endpoint with its own toy authentication, of several endpoints, one with the Microsoft 365 descriptor profile, of a host admitting a module's tool package ([ADR 0002](doc/adr/0002-tool-packages.adoc)), of a host serving a module's additive write on a protected endpoint ([ADR 0003](doc/adr/0003-write-tools.adoc)), and of a host publishing its own wording for a packaged tool ([ADR 0004](doc/adr/0004-host-wording.adoc)).

## Adding a module's tool package

A module ships a `mcpkit.Package` and suggests its tools' title, description and short description. Only the host sees every tool an endpoint publishes, so the host owns the wording ([ADR 0004](doc/adr/0004-host-wording.adoc)): per tool it keeps the suggestion, improves it or supplies missing text in `HostPolicy.Wording`, pinned to the suggestion it reviewed. When a later module version changes that suggestion, `AddPackage` fails with the tool and both pins until the host reviews it again. Wording never changes names, schemas, annotations or effects.

```go
err := ep.AddPackage(records.Tools(deps), mcpkit.HostPolicy{Wording: map[string]mcpkit.Wording{
	"record_get":  {Based: "wording-v1:sha256:…"}, // reviewed, kept as is
	"record_find": {Based: "wording-v1:sha256:…", Description: "Finds records by id prefix. To read one record, use record_get."},
}})
```

`mcpkittest/catalogtest` supports the review in the host's tests: `Suggestions` returns a package's suggested wording and pins, and `Render` turns `Endpoint.Catalog()` (every committed tool of an endpoint, direct and packaged) into a stable JSON document per profile, compared with a committed golden. Build the endpoints with the host's normal registration function and fake dependencies; no HTTP handler or client is needed.

This module ships the workflow as an agent skill, [skills/add-mcp-package/SKILL.md](skills/add-mcp-package/SKILL.md): resolve the selected kit version, read the module, render the catalogs, compare every new tool with its neighbours, decide and pin each tool's wording, and keep the goldens and a coverage test in the host repository, with the reasons in the pull request. A module path alone does not make an agent find the skill, so start the request with:

> Add &lt;module&gt; to the MCP server; first read the add-mcp-package skill of the go-mcpkit version this module selects.

The skill tells the agent to locate that version with `go list -mod=readonly -m -json github.com/entur/go-mcpkit`.

## Packages

| Package | Purpose |
|---|---|
| `mcpkit` | Builder, endpoints, read and write tools, tool packages, failure catalogs, instructions, observer, `Handler` |
| `output` | The schema-v2 envelope, output budgets, failure classes, schema generation |
| `retrieved` | Normalises and bounds externally authored text before it enters a result |
| `pagepack` | Packs ordered records into size-bounded pages |
| `httpguard` | The HTTP guards `Handler` composes, for use on their own |
| `cimd` | Resolves OAuth Client ID Metadata Documents through a guarded fetch and compares redirect URIs ([ADR 0006](doc/adr/0006-client-id-metadata-documents.adoc)) |
| `enturauth` | OAuth resource server for Entur's Auth0 tenants: RFC 9068 token validation for a `Protected` endpoint, RFC 9728 metadata |
| `mcpkittest` | Test helpers; import only from `_test.go` files |
| `mcpkittest/packagetest` | Checks a module's tool package on both descriptor profiles, the way a host serves it (`CheckWrites` for a package with writes, `CheckApprovedWrites` for approval-required writes); import only from `_test.go` files |
| `mcpkittest/catalogtest` | A package's suggested wording and pins, and an endpoint's catalog rendered as a golden; import only from `_test.go` files |
| `mcpkittest/enturauthtest` | An in-memory Auth0 stand-in that mints test tokens; import only from `_test.go` files |

## Protected HTTP with Auth0

An MCP host logs the user in at Auth0 and sends the access token as a bearer; `enturauth` validates it on every request and publishes the protected-resource metadata. Login, consent and token issuance stay at Auth0. The behaviour is in [doc/contract.md](doc/contract.md#auth0-resource-server), the decision in [ADR 0001](doc/adr/0001-enturauth.adoc). The Auth0 API and application settings, the callback URLs for each MCP host and how to verify a setup are in [doc/auth0-setup.md](doc/auth0-setup.md).

```go
// ctx is the server's lifetime: the signing keys stay fresh until it ends.
auth, err := enturauth.New(ctx, enturauth.Config{
	Tenant:         enturauth.Partner,
	Env:            enturauth.Prd,
	Resource:       "https://mcp.example.com/partner", // the Auth0 API identifier
	ClientIDs:      []string{"pre-registered-public-client"},
	RequiredScopes: []string{"mcp:read"},
	Admission:      enturauth.AllowAnyOrganisation("data every partner organisation may read"),
})
if err != nil {
	log.Fatal(err)
}
b := mcpkit.New(mcpkit.Options{})
ep, err := b.Endpoint("partner", mcpkit.EndpointOptions{
	Implementation: mcp.Implementation{Name: "partner", Version: "1.0.0"},
	Access:         auth.Access(),
	Instructions:   rule,
})
// ... add tools; a handler reads the caller with enturauth.FromContext(ctx).
mux := http.NewServeMux()
if err := auth.MountMetadata(mux); err != nil {
	log.Fatal(err)
}
h, err := b.Handler(mcpkit.HTTPOptions{
	Mux:           mux,
	Routes:        []mcpkit.Route{{Path: "/partner", Endpoint: ep}},
	Limiter:       httpguard.NewSubjectLimiter(rate.Every(time.Second), 10, time.Minute),
	Subject:       enturauth.SubjectKey,
	BodyBytes:     64 * output.KiB,
	WriteDeadline: time.Minute,
})
```

`auth.Ready()` serves a startup probe. Tests build the authenticator from `enturauthtest.New(t).Context(ctx)` and mint tokens with its `Token` and `Claims`.

Security reports: [SECURITY.md](SECURITY.md). Contributing: [CONTRIBUTING.md](CONTRIBUTING.md).

License: [EUPL-1.2](LICENSE.txt)
