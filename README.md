# effectgo

[![Go Reference](https://pkg.go.dev/badge/github.com/effectgo/effectgo.svg)](https://pkg.go.dev/github.com/effectgo/effectgo)
[![Release](https://img.shields.io/github/v/release/effectgo/effectgo)](https://github.com/effectgo/effectgo/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

effectgo infers Effect-TS-style signatures — `Effect<A, E, R>` — for plain Go code. No rewrite into a monad: errors (E) and side effects (R) are inferred statically, cross-package, and enforced by contracts at `go vet` time.

## 30-second example

`examples/layers/domain/todo.go` declares a function pure, but one of its callees reaches the clock two hops down:

```go
// Normalize trims a title and appends a stamp. Declared pure, but the stamp
// reaches time.Now through infra.Stamp: a two-hop leak.
//
//effectgo:pure
func Normalize(s string) string {
	return strings.TrimSpace(s) + infra.Stamp()
}
```

```
$ cd examples/layers && effectgo ./...
domain/todo.go:31:6: Normalize is declared //effectgo:pure but has effect time via Normalize → infra.Stamp → time.Now
```

## Install

With a Go 1.27 or newer `go` command first on `PATH`:

```sh
go install github.com/effectgo/effectgo/cmd/effectgo@v0.6.0
```

A Go 1.26 `go` command that switches to Go 1.27 through `GOTOOLCHAIN` or the `go.mod` line is not enough. Loading the standard library then fails with "requires go1.27 or later".

The backend runtime is a separate, standard-library-only module:

```sh
go get github.com/effectgo/effectgo/rt@v0.6.0
```

See the [runtime API](https://pkg.go.dev/github.com/effectgo/effectgo/rt/web). Both modules are public; no repository credentials or effectgo-specific `GOPRIVATE` setting are required.

From v0.3.0, Go imports use `github.com/effectgo/effectgo`. Earlier tags retain `github.com/faintghost/effectgo`; update imports and regenerate any pinned source/runtime snapshots when upgrading.

## Use it

- `effectgo ./...` runs the six analyzers (effects, errset, mustuse, exhaustive, schematag, directive) with no configuration.
- `go vet -vettool=$(which effectgo) ./...` runs the same analyzers through `go vet`.
- `effectgo sig ./...` prints `Effect<A, E, R>` for each function.
- `effectgo openapi`, `http-gin`, `http-huma` and `http` check HTTP error responses against the error sets.
- `effectgo ts -name NAME ./...` writes the TypeScript client of the `rt/web` routes (effect/http-api).
- `effectgo contract` provides one shared text or JSON report for the six static analyzers and HTTP checks. See [Contract checks](docs/guide/contract-checks.md) and [the CLI reference](docs/reference/cli.md#contract).

The stable release is `v0.6.0`; its shared contract report uses JSON `schema_version: 1`. Adapter route counts retain their documented coverage limits.
Release validation: install the locked example dependencies, then run `bash scripts/release-check.sh`; see [releasing](docs/guide/releasing.md). Generated-client compilation and HTTP decoding are mandatory at this gate.

To upgrade an existing application's pinned generator and runtime, run `go run github.com/effectgo/effectgo/cmd/effectgo@v0.6.0 upgrade /path/to/app --to v0.6.0`. This verifies release binaries, installs the launcher, migrates the runtime to a normal Go module requirement and regenerates contracts. Review the checklist of remaining runtime snapshot and verifier references. Regenerate after upgrading from v0.5.0 to remove source digests from generated clients. For manual source pinning, run `node scripts/pin-source.mjs /path/to/app --release v0.6.0` only from the clean tagged release. See [the upgrade reference](docs/reference/cli.md#upgrade).

## Documentation

- [Contract checks](docs/guide/contract-checks.md): the shared text/JSON report and CI gates.
- [Contract mode](docs/guide/contract-mode.md): writing new code with contracts.
- [Editor integration](docs/guide/editor.md): golangci-lint, VS Code, Neovim.
- [HTTP checks](docs/guide/http-checks.md): the Huma, Gin and Fuego/OpenAPI checks.
- [Benchmarks and related tools](docs/guide/benchmarks.md): pinned analyzer comparisons, paired fixtures, public-source timings and scope limits.
- [Reference](docs/reference/directives.md): [directives](docs/reference/directives.md), [stub files](docs/reference/stubs.md), [effects](docs/reference/effects.md), [error sets](docs/reference/errors.md), [analyzers](docs/reference/analyzers.md), [command line](docs/reference/cli.md).
- [Design](docs/design/architecture.md): [architecture](docs/design/architecture.md), [decisions](docs/design/decisions.md), [limitations](docs/design/limitations.md).
- [Journal](docs/journal/index.md): the development history and its measurements.
- [AGENTS.md](AGENTS.md): the entry point for coding agents, both those using effectgo and those developing it.
- The documentation site built from `docs/` with Nimbus: see [site/README.md](site/README.md).

Formerly goeffect.
