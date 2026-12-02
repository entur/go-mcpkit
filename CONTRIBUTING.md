# Contributing

Read [AGENTS.md](AGENTS.md). Maintainer material: [doc/maintainers.md](doc/maintainers.md).

## AI-generated contributions only

We accept AI-generated contributions only. Hand-written human code, issues, bug-fixes, and code comments are respectfully declined.

Use an AI assistant to draft your contribution. Humans choose the problem, guide the work, review the result, and remain responsible for what they submit. Contributions must still meet the review, testing, security, and documentation requirements in this guide.

Documentation, translations, and discussion may combine human and AI authorship.

Inspired by the [apt-cacher-ultra contribution policy](https://github.com/linsomniac/apt-cacher-ultra/blob/main/CONTRIBUTING.md).

## Checks

```sh
gofmt -l .                                   # must print nothing
go mod tidy -diff && go -C tools mod tidy -diff
go -C tools test ./...                       # tools, incl. the module-ZIP skill check
go vet ./... && go test -race -shuffle=on ./...
GOTOOLCHAIN=go1.26.0 go test ./...           # the Go floor
GOARCH=386 go test ./...                     # 32-bit
golangci-lint run                            # v2.15.0
go -C tools tool govulncheck -C .. ./...
actionlint && uvx zizmor@1.31.1 --offline .github/
shellcheck .github/scripts/*.sh && bash .github/scripts/tag-audit_test.sh
```

Tests never use the network and stay quick.

## Commits

[Conventional Commits](https://www.conventionalcommits.org/), signed, squash-merged only (the squash message is the commit release-please reads). `feat:` is a minor release, `fix:` a patch; below 1.0.0 a breaking `!` bumps the minor.

## Never auto-merged

Changes under `/output/`, `/httpguard/`, `/retrieved/`, `/mcpkittest/`, `/internal/`, `/enturauth/`, the root `*.go` files, `doc/contract.md`, `/.github/`, the release-please files, `go.mod`, `go.sum` and `CODEOWNERS` need a code owner's review, dependency updates included. A locked default changes only with an ADR in `doc/adr/`, accepted before the code change merges.
