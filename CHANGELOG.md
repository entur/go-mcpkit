# Changelog

## [0.11.1](https://github.com/entur/go-mcpkit/compare/v0.11.0...v0.11.1) (2026-12-21)


### Bug Fixes

* **httpguard:** keep Connection: close after an oversized body behind wrapped writers ([#53](https://github.com/entur/go-mcpkit/issues/53)) ([d035d99](https://github.com/entur/go-mcpkit/commit/d035d992f5a6f3bdd1f660e53cd0e68f5d17e2f9))

## [0.11.0](https://github.com/entur/go-mcpkit/compare/v0.10.0...v0.11.0) (2026-12-21)


### Features

* answer read tool calls with tasks over HTTP ([#50](https://github.com/entur/go-mcpkit/issues/50)) ([34fb285](https://github.com/entur/go-mcpkit/commit/34fb285cd8d9f59eb54e1027311716953784fb68))

## [0.10.0](https://github.com/entur/go-mcpkit/compare/v0.9.0...v0.10.0) (2026-12-21)


### ⚠ BREAKING CHANGES

* consumers need Go 1.27.5 or later (with GOTOOLCHAIN=auto the go command fetches it).

### Features

* observe protocol requests and require Go 1.27.5 ([#48](https://github.com/entur/go-mcpkit/issues/48)) ([6b4b205](https://github.com/entur/go-mcpkit/commit/6b4b2057f37f8c5d4d991d2593b77da9c7217c1c))
* require explicit approval for updates and recoverable deletions ([#46](https://github.com/entur/go-mcpkit/issues/46)) ([a9fdab9](https://github.com/entur/go-mcpkit/commit/a9fdab9c150ff727222a189b54f6d088879be52b))

## [0.9.0](https://github.com/entur/go-mcpkit/compare/v0.8.0...v0.9.0) (2026-12-07)


### Features

* **cimd:** add a guarded resolver for Client ID Metadata Documents ([#41](https://github.com/entur/go-mcpkit/issues/41)) ([1808abd](https://github.com/entur/go-mcpkit/commit/1808abdb0d2b0bd6eb23ef0cd74b5c2e60c28909))

## [0.8.0](https://github.com/entur/go-mcpkit/compare/v0.7.1...v0.8.0) (2026-12-04)


### Features

* let a host choose the approval lifetime ([#39](https://github.com/entur/go-mcpkit/issues/39)) ([5935c9a](https://github.com/entur/go-mcpkit/commit/5935c9a035c5fa6aa57ad53db7fca622c0666f57))

## [0.7.1](https://github.com/entur/go-mcpkit/compare/v0.7.0...v0.7.1) (2026-12-03)


### Bug Fixes

* **ci:** retry the tag audit's pull request lookup ([#33](https://github.com/entur/go-mcpkit/issues/33)) ([3027845](https://github.com/entur/go-mcpkit/commit/30278450d8e1c9363a9671900a2a8c537765f90b))

## [0.7.0](https://github.com/entur/go-mcpkit/compare/v0.6.0...v0.7.0) (2026-12-02)


### Features

* approve the exact content of a write through multi-round-trip requests ([#29](https://github.com/entur/go-mcpkit/issues/29)) ([0793079](https://github.com/entur/go-mcpkit/commit/0793079ff82af3938270754c4d06472eabb7b6ba))

## [0.6.0](https://github.com/entur/go-mcpkit/compare/v0.5.0...v0.6.0) (2026-12-02)


### ⚠ BREAKING CHANGES

* consumers need Go 1.27.4 or later (with GOTOOLCHAIN=auto the go command fetches it).

### Bug Fixes

* require Go 1.27.4 for GO-2026-6859 ([#27](https://github.com/entur/go-mcpkit/issues/27)) ([af07b33](https://github.com/entur/go-mcpkit/commit/af07b33882d20ea9df1d6f9b9f3869dc0b5b2b2e))

## [0.5.0](https://github.com/entur/go-mcpkit/compare/v0.4.0...v0.5.0) (2026-12-01)


### Features

* let hosts own packaged tool wording and add the add-mcp-package skill ([#18](https://github.com/entur/go-mcpkit/issues/18)) ([fe7c5ce](https://github.com/entur/go-mcpkit/commit/fe7c5ce83ffdc67515403e1e1964a7bfe5329cee))


### Bug Fixes

* turn off SDK stream keep-alive and document json.Number in packagetest ([#25](https://github.com/entur/go-mcpkit/issues/25)) ([21f1560](https://github.com/entur/go-mcpkit/commit/21f1560722bf7667af4925331e7b2f5ef9bdd5df))

## [0.4.0](https://github.com/entur/go-mcpkit/compare/v0.3.0...v0.4.0) (2026-12-01)


### Features

* add additive write tools that a host serves on purpose ([#15](https://github.com/entur/go-mcpkit/issues/15)) ([f064d93](https://github.com/entur/go-mcpkit/commit/f064d93ff35d146b1af4100bec60a3bccbf3d9ff))

## [0.3.0](https://github.com/entur/go-mcpkit/compare/v0.2.0...v0.3.0) (2026-11-30)


### Features

* add tool packages that a host admits ([#13](https://github.com/entur/go-mcpkit/issues/13)) ([9ec6770](https://github.com/entur/go-mcpkit/commit/9ec6770de1a65d81ed1ccaf4c42d3a250cd4e75a))

## [0.2.0](https://github.com/entur/go-mcpkit/compare/v0.1.1...v0.2.0) (2026-11-30)


### Features

* add enturauth, an Auth0 resource-server validator ([#9](https://github.com/entur/go-mcpkit/issues/9)) ([3964cc8](https://github.com/entur/go-mcpkit/commit/3964cc889f2a76746d691aa77ec52051102249d6))

## [0.1.1](https://github.com/entur/go-mcpkit/compare/v0.1.0...v0.1.1) (2026-11-18)


### Bug Fixes

* recover tool handler panics at the tool boundary ([#7](https://github.com/entur/go-mcpkit/issues/7)) ([c56db98](https://github.com/entur/go-mcpkit/commit/c56db9844c029b43b7b67def2479ae86d10b4c89))

## 0.1.0 (2026-11-18)


### Features

* shared building blocks for Entur MCP servers ([#2](https://github.com/entur/go-mcpkit/issues/2)) ([d596cf7](https://github.com/entur/go-mcpkit/commit/d596cf7560aa109da371c4f183ccd757c0c514b6))


### Bug Fixes

* **deps:** bump golang.org/x/sys and link the vulnerability report form ([#6](https://github.com/entur/go-mcpkit/issues/6)) ([0eed007](https://github.com/entur/go-mcpkit/commit/0eed007febd991824a389e62ba3d323edbf7d42d))
