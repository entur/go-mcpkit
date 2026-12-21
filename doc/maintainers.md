# Maintainer guide

Operations, CI and release material for the people who run this repository. Users of the library need only the [README](../README.md).

## CI and required checks

| Workflow | Jobs | When | Required to merge into `main` |
|---|---|---|---|
| [ci.yml](../.github/workflows/ci.yml) | `test (floor)`, `test (stable)`, `test-386`, `lint`, `vuln`, `zizmor` | Pull requests, pushes to `main`, weekly | Yes |
| [ci.yml](../.github/workflows/ci.yml) | `fuzz` | Pull requests, pushes to `main`, weekly | No |
| [codeql.yml](../.github/workflows/codeql.yml) | `CodeQL (go)`, `CodeQL (actions)` | Release-please pull requests | No |
| [codeql.yml](../.github/workflows/codeql.yml) | Shared code scan | Release commits on `main` and manual runs from `main` | No |
| [release.yml](../.github/workflows/release.yml) | `release-please`, then `verify-module` if a release was created | Pushes to `main` | No |

`test (floor)` runs the exact Go version in `go.mod`'s `go` directive, and `test (stable)` the latest Go release. The weekly run refreshes the vulnerability data. `fuzz` runs the `enturauth` token parser's fuzz target for 20 s.

## Supply-chain policy

- Every action and reusable workflow is pinned to a full SHA with a `# vX.Y.Z` comment; the shared code-scan workflow (`entur/gha-security`) too.
- `permissions: {}` at the top of every workflow, job-level grants, `persist-credentials: false`, no caches, no secrets, no `pull_request_target`, `GOTOOLCHAIN: local`.
- CodeQL runs once per release, not on every pull request: the release-please pull request runs a local job (`go` manual build, `actions`); the release commit on `main`, and a manual run from `main`, use the shared workflow, granted exactly the permission union its jobs declare at the pinned SHA (re-check on every bump). CodeQL is therefore not a required check. The shared workflow's scanner reads an allowlist from the checked-out tree and can dismiss alerts, so it must not run on pull requests; do not add that allowlist file.
- `govulncheck` and `modhash` are `tool` dependencies of the nested `tools/` module, never of the library. golangci-lint runs at an exact version (`v2.15.0`).
- Dependabot checks for updates weekly with a 7-day cooldown. `github.com/modelcontextprotocol/go-sdk` has its own group (`mcp-go-sdk`, all update types) and is excluded from the other Go groups, security group included, so SDK behaviour changes always arrive as their own pull request. `ci(deps)`/`chore(deps)` never release.

## Releases

1. release-please opens or updates a release pull request on every push to `main`. The pull request is created with `GITHUB_TOKEN`, so its workflow runs start in an approval-required state: a maintainer must use **Approve workflows to run** on the pull request, then review and merge it.
2. On merge, release-please creates the tag and an immutable GitHub release. `verify-module` then:
   - downloads the version through proxy.golang.org, which records it in sum.golang.org;
   - checks that its `h1:` hash equals `modhash -rev <tag>` of the tagged tree;
   - runs `gh release verify`.
3. **A bad release** is fixed forward:
   - a `fix:` pull request adds `retract vX.Y.Z // reason` to `go.mod`;
   - a maintainer edits the GitHub release title to say "retracted";
   - tags are never deleted or moved.

### First release is v0.1.0

release-please's default first version is 1.0.0, which is why go-calendar's first release was 1.0.0. This repository sets the first version explicitly.

Mechanism: `"initial-version": "0.1.0"` in `release-please-config.json`, with an empty `.release-please-manifest.json` (`{}`), so there is no recorded last version.

Evidence (release-please source and docs, checked 2026-11-17; `release-please-action` v5.0.0, which pins release-please `^17.6.0`):

- `src/strategies/base.ts`: when no latest release is found, the next version is `initialReleaseVersion()`, which returns `initialVersion` if set and otherwise the literal `1.0.0`. Because it does not depend on commit types, a `fix:`-only first release also gives 0.1.0.
- `schemas/config.json`: `initial-version` — "Releases the initial library with a specified version". It exists at v17.6.0 and on `main`.
- `docs/manifest-releaser.md`: a manifest entry is the last-released version, and the next version is then computed from conventional commits. A `"0.0.0"` entry would therefore yield 0.0.1 for a `fix:` and, with `bump-minor-pre-major`, 0.1.0 for a `feat:`; it does not guarantee 0.1.0, so the manifest stays empty.
- `bump-minor-pre-major: true` keeps later breaking changes below 1.0.0 as minor bumps; moving to 1.0.0 is then a deliberate `Release-As: 1.0.0`.

This was not run against GitHub from this repository; confirm that the first release pull request is titled `chore(main): release 0.1.0`. If it proposes anything else, do not merge it. Use the fallback: put a `Release-As: 0.1.0` footer in the body of the first feature pull request's squash message (release-please README, "How do I change the version number?": a `Release-As: x.x.x` footer on a commit to the default branch makes the release pull request use that version), or push an empty commit with that footer. After the first release, `initial-version` is inert and may stay.

## Repository settings

The repository is configured to this policy. Its current state is tracked by the owning team, not in this file.

- The [rules for `main`](https://github.com/entur/go-mcpkit/rules?ref=refs%2Fheads%2Fmain) require a pull request, code-owner review, approval of the latest push and the [six required CI checks](#ci-and-required-checks). Commits must be signed and merges must use squash to keep history linear. Force pushes and deletion are blocked.
- **`v*` tags:** no updates, deletions or force pushes; immutable releases.
- **Actions:** read-only default token, approval for fork pull request workflows, actions pinned to full-length SHAs.
- **Security features:** private vulnerability reporting, Dependabot alerts and security updates, secret scanning and push protection.

## Working with an SSH remote

Signed commits and the `main` ruleset apply to pushes over SSH as well. If `origin` is an SSH remote (`git@github.com:entur/go-mcpkit.git`), the `gh` CLI still talks to the API over HTTPS with its own token, and `go get github.com/entur/go-mcpkit` needs no credentials because the module is public. Do not rewrite an SSH remote to HTTPS to work around a failed push; check the signing key and the ruleset instead.
