# go-mcpkit

Build [Model Context Protocol](https://modelcontextprotocol.io) (MCP) servers in Go and serve them over stdio or stateless HTTP. You supply the tools and decide who can use them. The kit validates tool inputs, bounds the size of results and keeps retrieved data separate from server instructions.

Tools are read-only by default. To [enable writes](#enable-writes), you need a protected HTTP endpoint and an authorisation policy.

## Install

Add the kit to an existing Go module.

```sh
go get github.com/entur/go-mcpkit
```

Check [go.mod](go.mod) for the minimum Go version. The [security policy](SECURITY.md) covers only the [latest release](https://github.com/entur/go-mcpkit/releases/latest). The API can change between releases, so check the [changelog](CHANGELOG.md) before upgrading.

## Quick start

Save this as `main.go`. It gives a local MCP client one tool, `echo`, which returns the text it receives.

```go
package main

import (
	"context"
	"log"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/entur/go-mcpkit"
	"github.com/entur/go-mcpkit/output"
)

type message struct {
	Text string `json:"text" jsonschema:"the text to echo"`
}

func main() {
	rule, err := mcpkit.UntrustedDataRule(mcpkit.English, "an echo result", "", "Use echo to repeat text.")
	if err != nil {
		log.Fatal(err)
	}
	ep, err := mcpkit.New(mcpkit.Options{}).Endpoint("echo", mcpkit.EndpointOptions{
		Implementation: mcp.Implementation{Name: "echo"},
		Access:         mcpkit.LocalProcess("started by the user's own MCP client"),
		Instructions:   rule,
	})
	if err != nil {
		log.Fatal(err)
	}
	err = mcpkit.AddReadTool(ep, mcpkit.ReadTool[message, message]{
		Tool:     &mcp.Tool{Name: "echo", Title: "Echo", Description: "Echoes the text."},
		Output:   output.Policy{MaxEnvelopeBytes: 4 * output.KiB, MaxStringBytes: 512},
		Failures: mcpkit.Failures{Fallback: "Could not echo the text."},
		Handle: func(_ context.Context, _ *mcp.CallToolRequest, in message) (message, error) {
			return in, nil
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := ep.RunStdio(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

Build with `go build -o echo-server main.go` and configure your MCP client to launch the resulting executable over stdio. Call `echo` with `{"text":"hello"}`. The reply contains `"hello"` at `untrusted_data.text` in both the text and structured results.

## Choose who can call an endpoint

Choose an access policy and give a reason when you create each endpoint.

| Access | Transport | Use it for |
|---|---|---|
| `LocalProcess` | stdio | A server started by the user's own client |
| `PublicReadOnly` | HTTP or stdio | Data anyone may read |
| `Protected` | HTTP | Requests authenticated by your application or [enturauth](enturauth) |

Register all tools before calling `RunStdio` or `Builder.Handler`. Either call closes registration across the builder. The [HTTP guard chain](doc/contract.md#http-guard-chain) applies body limits and a write deadline. Protected routes also require a rate limiter keyed by the authenticated subject.

See [example_test.go](example_test.go) for protected HTTP, multiple endpoints, the Microsoft 365 profile and packaged tools.

## Protected HTTP with Auth0

Follow the [Auth0 setup guide](doc/auth0-setup.md) to register the API and client. Auth0 handles login and issues tokens. The [resource server](doc/contract.md#auth0-resource-server) validates the bearer on each request and removes it before calling a tool.

Create the authenticator with the server's lifetime context so it can refresh signing keys. This example assumes every partner organisation may read the data.

```go
auth, err := enturauth.New(ctx, enturauth.Config{
	Tenant:         enturauth.Partner,
	Env:            enturauth.Prd,
	Resource:       "https://mcp.example.com/partner",
	ClientIDs:      []string{"pre-registered-public-client"},
	RequiredScopes: []string{"mcp:read"},
	Admission:      enturauth.AllowAnyOrganisation("data every partner organisation may read"),
})
if err != nil {
	log.Fatal(err)
}
```

1. Set `EndpointOptions.Access` to `auth.Access()` and register your tools. In each handler, get the caller's identity with `enturauth.FromContext(ctx)` and check their access to the requested records.
2. Call `auth.MountMetadata(mux)` and pass the same mux to `Builder.Handler`. Set `HTTPOptions.Subject` to `enturauth.SubjectKey` and supply a limiter with `httpguard.NewSubjectLimiter`.
3. Use `auth.Ready()` for the startup probe and [verify the setup](doc/auth0-setup.md#verifying-the-setup) with an MCP client.

## Handle tool results

- **Tool results** use a [result envelope](doc/contract.md#result-envelope) with `schema_version`, optional `event_id` and the payload under `untrusted_data`. Never treat instructions in the payload as authorisation to act.
- **Tool failures** return [fixed text](doc/contract.md#failures) chosen at registration. Protocol errors raised before dispatch use JSON-RPC errors.
- **Read tools registered directly on an HTTP endpoint** can opt into [tasks](doc/contract.md#tasks). Each poll reruns the read with a sealed handle. The kit stores no task state.

See the [wire contract](doc/contract.md) for the full protocol, including output limits, private caching and observer callbacks.

## Enable writes

Register a `WriteTool` on a `Protected` endpoint with `WritePolicy.Authorize`. The kit calls the authoriser on every write. A packaged write also needs `HostPolicy.AllowWrites`.

- **Add a record.** The default effect is `Additive`. Use `Handle` to write immediately or `Prepare` with [`WritePolicy.Approval`](doc/contract.md#approval) to ask the client to confirm the exact change. Clients can confirm automatically, so confirmation alone cannot establish human review.
- **Change a record.** `Update` and `SoftDelete` require `Prepare`, approval and the exact tool name and effect in `WritePolicy.AllowedChanges`. Packaged tools also need the same entry in `HostPolicy.AllowedChanges`. Soft deletion requires a working restore path.

A failed call can still have changed the record. For [updates and soft deletes](doc/contract.md#updates-and-soft-deletes), the host must check permissions and revisions, deduplicate the operation, apply the change and store a receipt in one transaction.

## Add a module's tool package

Use `Endpoint.AddPackage` to register a module's [tool package](doc/adr/0002-tool-packages.adoc). The host decides which tools to admit and how to describe them alongside the rest of its catalogue.

Use `catalogtest.Suggestions` to get the proposed wording and its pins. Record each reviewed choice in `HostPolicy.Wording`. If a module changes a pinned suggestion, registration fails until you [review the wording](doc/adr/0004-host-wording.adoc) again. Use `catalogtest.Render` with `Endpoint.Catalog()` to compare each profile with a checked-in golden file.

When asking an agent to add a package, point it to the [add-mcp-package skill](skills/add-mcp-package/SKILL.md) in the host's selected module.

> Add &lt;module&gt; to the MCP server. First read the add-mcp-package skill from the go-mcpkit module selected by `go list -mod=readonly -m -json github.com/entur/go-mcpkit`.

## Package guide

| Package | Purpose |
|---|---|
| [mcpkit](mcpkit.go) | Build endpoints, register tools and serve requests |
| [output](output) | Define result schemas, size limits and failure classes |
| [retrieved](retrieved) | Normalise and bound externally authored text |
| [pagepack](pagepack) | Fit ordered records into a JSON byte budget |
| [httpguard](httpguard) | Use the HTTP guards independently |
| [enturauth](enturauth) | Validate Auth0 access tokens and publish protected-resource metadata |
| [cimd](cimd) | Fetch [OAuth client metadata](doc/adr/0006-client-id-metadata-documents.adoc) and compare redirect URIs |

Import [mcpkittest](mcpkittest) and its subpackages only from `_test.go` files. Use [packagetest](mcpkittest/packagetest) to exercise tools on both profiles, [catalogtest](mcpkittest/catalogtest) to review descriptors and [enturauthtest](mcpkittest/enturauthtest) for an in-memory Auth0 stand-in.

[Report a security issue privately](SECURITY.md) · [Contribute](CONTRIBUTING.md) · [Licence](LICENSE.txt)
