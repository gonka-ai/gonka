# Agent guidelines for the devshard gateway

The gateway lives on the devshard release branches (for example `devshard/v7`); these rules apply wherever `devshard/cmd/gateway` and `devshard/gatewayprotocol` exist. The rules in [`../../../AGENTS.md`](../../../AGENTS.md) and [`../../AGENTS.md`](../../AGENTS.md) apply too. Rules use MUST, SHOULD and MAY as RFC 2119 defines them; `(CI)` names the workflow that checks a rule. The gateway's own `CONTRIBUTING.md` holds the full build, layout, naming, error, logging, metrics, configuration, concurrency and test conventions; read it before your first change here.

## What the gateway does

The gateway is the user side of devshard sessions as a service: an OpenAI-compatible HTTP server (`POST /v1/chat/completions`) that owns the escrows, keeps sessions with their hosts and settles them. It is not a plain proxy, because a nonce costs money the moment it is committed, hosts are untrusted and uneven, and the network moves while requests are in flight; `docs/architecture.md` explains the shape this forces.

- A request enters `api` (`handleChat` in `api/routes.go`), passes the request filters, admission and the cache, takes a slot from `limits`, and is picked a host by the `scheduler` (`Scheduler.Pick` in `scheduler/request_pick.go`). The `engine` then races the request across several hosts (`runRace` in `engine/race.go`) and returns the winner's answer; the cost of the losers is still accounted for in `nonces` and `accounting`. `docs/request.md` walks the whole path step by step.
- The `escrow` manager (`escrow/manager.go`, `escrow/rotation.go`) creates escrows on the chain, rotates them as they deplete or the epoch changes, and settles them with the host signatures that `registry` collects (`registry/settlement.go`). The `registry` holds the live escrows and sessions.
- `devshard/gatewayprotocol` holds the rules that hosts, verifiers or the chain judge (settlement, timeout claims, stream evidence, probes); `cmd/gateway` is the runtime that calls them.
- Depth: `docs/` beside the code (`architecture.md`, `request.md`, `escrows.md`, `accounting.md`, `routing.md`, `rules.md`, `configuration.md`, `operations.md`, `observability.md`, `runbook.md`).

## Build and test

Run from `devshard/cmd/gateway`. The gateway is not its own Go module: the module is `devshard`.

```sh
make verify                    # go test -race ./... and golangci-lint run ./...; the gate before a push
make test                      # go test ./... -count=1
GATEWAY_VERSION=<version> make build
go test ./registry -run '^TestADrainedEscrow' -race -count=1 -v   # one package or test
golangci-lint run --default=none --enable=mnd --tests=false ./...   # magic-number candidates
```

- `GATEWAY_VERSION` is required for every target that produces a binary: it is stamped into the state-root preimage, and a binary built without it signs settlements the network computes differently.
- Scenario tests under `scenarios/` run on `testing/synctest`; end-to-end tests under `devshard/e2e` need Docker (`make e2e` in `devshard/`).

## Boundaries

- A gateway change MUST NOT alter code a host binary runs. Code outside `devshard/cmd/gateway` and `devshard/gatewayprotocol` is touched only when hosts never run it, shown with `go list -deps` and the callers. Shared devshard packages (`user`, `state`, `storage`, `types`, `host`) are not edited for the gateway's sake, except for the money-losing defects `docs/rules.md` lists under "Boundaries it declines to cross".
- `devshard/gatewayprotocol` holds the rules; `devshard/cmd/gateway` calls them. A protocol rule written again in `cmd/gateway` instead of called from `gatewayprotocol` is a finding.
- `gatewayprotocol/guard_test.go` MUST stay green: every package has a row in its layer table and a `README.md`, imports stay inside the row, and hosts do not link `gatewayprotocol` (CI: `verify.yml`, "Build and Test Devshard").
- A changed `gatewayprotocol` rule MUST be traced through every caller in `cmd/gateway`; a caller left on the previous behaviour is a finding.

## Code

- Environment variables are strict `GATEWAY_*` names read in the `env` package. A boolean switch is named `..._ENABLED`, one that is on by default is turned off with `false`, and none ends in `_DISABLED`. A new knob also touches `config/defaults.go`, `config/build.go`, `config/validate.go` and the docs listed below.
- Comments: none on unexported identifiers, struct fields or inside function bodies. An exported identifier gets at most one doc line, starting with its name and ending in a period. No comment inside a `const (...)` or `var (...)` block; one before the block, or none. Reasoning goes into the package `README.md` or `docs/`. A comment naming a CVE or a security reason stays next to the code it guards.
- No magic values: a number with a meaning is a named constant used at every return and comparison; a bare `""` or `0` meaning "none" or "unknown" on a named type is a named constant declared with the type's other values. The struct literal in `config/defaults.go` is exempt, and so is a division by 2 that is the arithmetic itself.
- Adjacent top-level `const` and `var` declarations form one block each; wire strings and typed enums live in the package's `vocabulary.go`.
- A production file over 500 lines MUST be split along the seam its declarations already have; test files may be longer.
- Lifecycle packages never call `logging` directly; they log through a narrator interface (`journal/guard_test.go` enforces it). Metric families are declared only in `metrics/` as `devshard_gateway_<noun>_<unit>`.
- Every test carries a `// Test flow:` block directly above its `func Test...` line, never inside the body, with numbered steps and no other comment, is deterministic (no real clock, network or sleep; inject the clock or use `testing/synctest`), and tests behaviour, not implementation.
- A new variable, setting or behaviour MUST be documented where its neighbours are: variables and admin overrides in `docs/configuration.md` and `config/README.md`, routes and the boot order in `docs/operations.md`, log lines and metrics in `docs/observability.md`. The docs describe the gateway in its own terms, with no run numbers or dates.
