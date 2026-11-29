# Setting up Auth0 for an `enturauth` server

`enturauth` validates tokens; it does not configure Auth0. Before a server built on it can accept a single request, someone with access to the Auth0 tenant must create an **API** (the resource) and a **public native application** (the client the MCP hosts log in with). This page lists the settings and the reason `enturauth` needs each one, the callback URLs each MCP host uses, and how to verify the result with a real client.

The token checks themselves are in [contract.md](contract.md#auth0-resource-server) and [ADR 0001](adr/0001-enturauth.adoc).

## What you need per environment

| Thing | Value | Goes into |
|---|---|---|
| Tenant and environment | for example `Partner`, `Dev` (issuer `https://partner.dev.entur.org/`) | `Config.Tenant`, `Config.Env` |
| API identifier | your server's canonical URL, for example `https://mcp.dev.example.org/partner` | `Config.Resource` |
| Permission | for example `mcp:read` | `Config.RequiredScopes` |
| Client ID | returned when the application is created | `Config.ClientIDs` |

Request one API and one application **per environment**. The same identifier and client cannot span tenants, because each environment is a separate issuer.

## The API

| Setting | Value | Why |
|---|---|---|
| Identifier | Exactly `Config.Resource`: `https`, lowercase host, no trailing slash, no query | It becomes the token's `aud`. `enturauth` compares it exactly and refuses a trailing slash. A shared audience such as `https://api.entur.io` is refused by `New`. |
| Signing algorithm | RS256 | `alg` must be `RS256`. |
| JSON Web Token profile | **RFC 9068** | Gives `typ: at+jwt` and a `client_id` claim. The Auth0 profile (`typ: JWT`, `azp`) is refused. |
| Token expiration | 3600 s or less | A token living longer than one hour is refused. |
| Allow offline access | On | Lets hosts get refresh tokens, so users are not sent to the browser every hour. |
| Permissions | Your required scopes, for example `mcp:read` | Every one in `RequiredScopes` must be in the token's `scope`. Do not use OIDC scopes (`openid`, `offline_access`, …) as required scopes; `New` refuses them. |
| User access | Only through a client grant to your application, not to every application | Keeps other applications on the tenant from minting tokens for your server. |
| RBAC | Off, unless your server reads roles | `enturauth` checks scopes only. |

The tenant must also put the integer claim `https://entur.io/organisationID` (at least 1) in the access token. Entur's partner tenant does this for every login; check it with a real login (below), because a token without it is refused for everyone.

### An optional probe API

To check that a host keeps tokens apart for two servers on the same host name, ask for a second API on the same domain (for example `https://mcp.dev.example.org/probe`) with the same settings and a grant to the same application. A host that sends the `/partner` token to `/probe` will be refused there.

## The application

| Setting | Value | Why |
|---|---|---|
| Type | Native | MCP hosts run on the user's machine or as a public web client. |
| Token endpoint authentication | None (public client, no secret) | Hosts cannot keep a secret. They use authorization code with PKCE S256. |
| Grant types | Authorization Code, Refresh Token | Login and silent renewal. |
| Refresh token rotation | On | Each refresh returns a new refresh token and retires the old one. Do not shorten lifetimes to test it. |
| Connections | The identity providers your users actually sign in with | A partner server needs partner logins, not only employee single sign-on. |
| Allowed callback URLs | See below | Auth0 matches them exactly, trailing slash included. |

Dynamic client registration stays off, and Client ID Metadata Documents (CIMD) are not yet a production feature in Auth0, so every host uses the pre-registered client ID. Do not add an OAuth proxy to work around that: `enturauth` is a resource server only.

### Callback URLs

| Host | Callback | Notes |
|---|---|---|
| Claude.ai, Claude Desktop | `https://claude.ai/api/mcp/auth_callback`, `https://claude.com/api/mcp/auth_callback` | Register both host names. |
| Claude Code | `http://localhost:33418/callback` | Fixed with `--callback-port 33418`. |
| Codex CLI | `http://127.0.0.1:33418/callback` | Fixed in `config.toml` (below). |
| VS Code | `http://127.0.0.1:33418/` (with the trailing slash), `https://vscode.dev/redirect`, `https://insiders.vscode.dev/redirect` | |

Port 33418 is a convention, not a requirement; whatever you pick must match the host configuration exactly.

## Connecting the hosts

Replace `<client-id>` and the URL with your own values.

**Claude Code**

```sh
claude mcp add --transport http --client-id <client-id> \
  --callback-port 33418 my-server https://mcp.dev.example.org/partner
```

Then run `/mcp` and choose authenticate.

**Codex CLI**

```sh
codex mcp add my-server --url https://mcp.dev.example.org/partner \
  --oauth-client-id <client-id>
```

Do not pass `--oauth-resource`. Codex already sends `resource` from the protected-resource metadata; the flag adds a second `resource` parameter, and Auth0 rejects the login with `invalid_request: resource parameter must be a string`. If `codex mcp add` starts a login at once, cancel it: that login uses a callback without the fixed port. Then add to `~/.codex/config.toml`:

```toml
[mcp_servers.my-server]
scopes = ["mcp:read", "offline_access"]

[mcp_servers.my-server.oauth]
callback_url = "http://127.0.0.1:33418/callback"
callback_port = 33418
```

and log in with `codex mcp login my-server`. Without `offline_access` in `scopes` there is no refresh token.

## Verifying the setup

Run these against the deployed server before announcing it.

1. **Challenge and metadata.**
   - `curl -si -X POST <resource>` returns 401 with `WWW-Authenticate: Bearer resource_metadata="…/.well-known/oauth-protected-resource<path>", scope="mcp:read"`.
   - The metadata document names your resource and the tenant issuer.
2. **Login.** With `codex mcp login my-server --no-browser`, the printed authorization URL carries `resource=<your resource>` exactly once, `code_challenge_method=S256` and your callback.
3. **A tool call.** A tool that returns `enturauth.FromContext(ctx)`'s `Organisation` and `ClientID` shows that the organisation claim and the client reached the server.
4. **Refresh.** More than an hour after login, call a tool again in each host: it must succeed with no browser prompt. More than another hour later, after restarting the host, call again: that refresh reuses the rotated refresh token.
5. **Refusal.** Log in once with `codex mcp login my-server --scopes offline_access`. The token lacks your scope, so the server answers 403 `insufficient_scope` and the host must report a failure, not a result. Log in normally afterwards.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| Auth0: `invalid_request: resource parameter must be a string` | The host sent `resource` twice (Codex with `--oauth-resource`). |
| Auth0: callback URL mismatch | The host's callback differs from the registered one, often by a trailing slash, `localhost` versus `127.0.0.1`, or the port. |
| 401 `invalid_token` right after a successful login | Read the `OnReject` reason: an identifier that differs from `Resource` (a trailing slash, or a link tool that dropped `https://`), the Auth0 JWT profile instead of RFC 9068, or a lifetime over one hour. |
| 403 with no `WWW-Authenticate` | The token's `client_id` is not in `ClientIDs`, or admission refused the organisation. |
| 403 `insufficient_scope` | The token lacks a required scope: missing client grant, or the host did not request the scope. |
| 503 `authentication unavailable` | No signing keys loaded yet (or none for 24 h); check `OnRefresh` and egress to the tenant's JWKS. |
| Users stop at the identity provider before reaching Auth0 | The identity provider's own consent or connection setup, outside Auth0 and this library. |
| Hourly browser prompts | `offline_access` not requested by the host, offline access off on the API, or the refresh-token grant missing on the application. |
