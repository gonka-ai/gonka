# Agent guidelines for gonka

Gonka is a decentralized AI inference network. This file says how the pieces fit together, how a change moves from issue to merged pull request (PR), and the rules you could not guess from the code. A component with rules of its own has a nested `AGENTS.md`; read it before you change a file under that directory. When two files disagree, the one nearer to the file you change wins, and an explicit request from the person running you overrides both. [`CONTRIBUTING.md`](./CONTRIBUTING.md) is the human process (base branches, proposals, review, governance).

Rules use the words MUST, SHOULD and MAY as RFC 2119 defines them. `(CI)` after a rule names the workflow that checks it; every other rule is on you.

## How gonka works

- The chain (`inference-chain`, a Cosmos SDK application) registers participants and runs epochs. In an epoch each participant proves its compute (proof of compute, PoC): its ML nodes run the PoC computation, its API node commits and submits the result, other participants validate samples, and `ComputeNewWeights` (`x/inference/module/chainvalidation.go`) turns the validated results into the weights of the next epoch. Hosts claim rewards with `ClaimRewards`.
- Every participant runs an API node (`decentralized-api`) beside its chain node. It sends the participant's transactions, follows chain events and epoch phases, manages the participant's ML nodes, and serves `GET /versions` on its internal ML-node server: the approved devshard versions from the chain's own store plus local overrides, which `versiond` polls.
- An ML node (`mlnode`) is a GPU server that runs inference and the PoC computation. The API node calls its `/api/v1` HTTP API.
- Inference requests are not chain transactions. They run inside devshard sessions (`devshard`): a user locks coins in an escrow with `MsgCreateDevshardEscrow`; the chain picks the escrow's group of host slots from the epoch's participants by weight and freezes the token price, fees and timeouts on the escrow. The user then drives a session with those hosts: each request is a signed diff (a nonce, transactions, the resulting state root); every host applies the diff, serves its part on an ML node it borrows from its own API node over gRPC (`common/nodemanager`), signs the state root and gossips the signatures.
- Settlement closes the escrow. The user submits `MsgSettleDevshardEscrow` with the final state root, the nonce, per-slot host statistics and the host signatures. The chain (`VerifyDevshardSettlement`) accepts it only from the escrow's creator, with a quorum of slot signatures (2n/3+1), and for an approved devshard version. It then pays each host its cost plus a share of the fees and refunds the rest of the escrow to the user.
- Each approved devshard version runs as its own child process of `versiond` (`versioned/`) and is reached on the path `/devshard/<version>/...` through `versiond-router`. Versions change with governance, without a chain upgrade ([`devshard/docs/upgrade.md`](./devshard/docs/upgrade.md)).
- The user side of a session is the `devshard/user` package. `devshard/cmd/devshardctl` wraps it as a local OpenAI-compatible proxy ([`devshard/docs/proxy-architecture.md`](./devshard/docs/proxy-architecture.md)). The devshard gateway (`devshard/cmd/gateway`, on the devshard release branches) is the production user: an OpenAI-compatible HTTP service that owns escrows and races each request across several hosts.

## Workflow

1. Find the issue, or open one with the template that fits: `.github/ISSUE_TEMPLATE/bug_report.md`, `feature_request.yml` or `task.yml`. Search open issues and PRs for the same symbol first (`gh issue list --repo gonka-ai/gonka --search "<symbol>"`, `gh pr list --repo gonka-ai/gonka --state open --search "<symbol>"`) and name any overlap in the PR. A protocol or architecture change MUST link its proposal discussion.
2. Write the design before you read anyone else's attempt: approach, files and functions, edge cases and the tests that prove it. Then compare with open PRs and take the better idea from either side.
3. Branch from the base `CONTRIBUTING.md` names (`main`, the current `upgrade-vX.Y.Z` branch when maintainers ask, or the devshard release branch the issue names, for example `devshard/v7`) and confirm the code you will change exists there.
4. Change the code with its tests and docs. Run the gates of every module you changed (table below) and read their output. Commit one problem area at a time.
5. Open the PR only when the person running you asked for it. Use the template that fits: `gh pr create --template bugfix.md` for a bug fix, `--template feature.md` for a feature, and the default `pull_request_template.md` for anything else (the names are the files in `.github/PULL_REQUEST_TEMPLATE/` and `.github/`). Fill the sections from the examples in the template's comments and delete a section that does not apply; never write "N/A" and never leave one empty.
6. The "Linked issue" section holds only issue references, one per line. Write `Refs #<n>`: GitHub applies a closing keyword only to a PR into the default branch, and an issue whose fix ships in an upgrade stays open until the upgrade is released. Write `Closes #<n>` only for a PR into `main` whose change needs no release.
7. The gates pass before review. Do not push, open a PR, or post a review or comment unless the person running you asked for that action.

## Components

| Directory | What it is | Language | Nested rules |
| --- | --- | --- | --- |
| `inference-chain/` | the chain: modules under `x/`, upgrade handlers under `app/upgrades/`, protobuf under `proto/` | Go | [`inference-chain/AGENTS.md`](./inference-chain/AGENTS.md) |
| `decentralized-api/` | the API node beside each chain node | Go | [`decentralized-api/AGENTS.md`](./decentralized-api/AGENTS.md) |
| `devshard/` | host daemon, sessions, signing, storage and settlement of escrows | Go | [`devshard/AGENTS.md`](./devshard/AGENTS.md) |
| `devshard/cmd/gateway/` | the gateway, on the devshard release branches | Go | [`devshard/cmd/gateway/AGENTS.md`](./devshard/cmd/gateway/AGENTS.md) |
| `devshard/gatewayprotocol/` | protocol rules the gateway shares with hosts and the chain, on the devshard release branches | Go | [`devshard/gatewayprotocol/AGENTS.md`](./devshard/gatewayprotocol/AGENTS.md) |
| `common/` | Go module that `decentralized-api` and `devshard` import through `replace` directives | Go | this file |
| `mlnode/` | the ML node, Poetry packages under `packages/` | Python | [`mlnode/AGENTS.md`](./mlnode/AGENTS.md) |
| `testermint/` | integration tests on a local chain, API nodes and mock ML nodes in Docker | Kotlin | [`testermint/AGENTS.md`](./testermint/AGENTS.md) |
| `proposals/` | design specs, one directory per area | Markdown | this file |
| `deploy/`, `versioned/`, `versiond-router/`, `proxy*/`, `edge-api*/` | deployment, binary version management, routing | Go, shell, config | this file |

## Gates

Run from the module directory. While iterating run the touched packages; run the whole module once at the end.

| Module | Build | Vet and lint | Test |
| --- | --- | --- | --- |
| `inference-chain` | `go build ./...` | `go vet ./<touched>/...`, `golangci-lint run ./...` | `go test ./...` |
| `decentralized-api` | `go build ./...` | `go vet ./<touched>/...`, `golangci-lint run --new-from-merge-base=origin/<base> ./...` | `go test ./...` |
| `devshard` | `go build ./...` | `go vet ./<touched>/...`, `golangci-lint run --new-from-merge-base=origin/<base> ./...` | `go test -race ./<touched>/...`, then `make test` |
| `common` | `go build ./...` | `go vet ./<touched>/...` | `go test ./...`, plus the gates of `decentralized-api` and `devshard` |
| `mlnode`, `testermint` | see their files | | see their files |

- A change to `common/` is a change to every module that imports it, so you MUST build and test `decentralized-api` and `devshard` too.
- `gofmt -l <changed .go files>` MUST print nothing (CI: `agent-standard.yml`). The repository as a whole is not gofmt-clean, so check the files you changed.
- Lint MUST add no new issue in the module you changed. `decentralized-api` and `devshard` carry existing issues, so compare against the branch the PR targets with `--new-from-merge-base=origin/<base>`. Use the golangci-lint version that `dont_panic.yml` pins. CI lints only `inference-chain` (`dont_panic.yml`), whose `.golangci.yml` enables `forbidigo` for `panic` and `Must*` and skips test files; the other modules run the default linters and no workflow checks them, so that gate is on you.

## Comments

- A comment states a contract or a non-obvious local reason, in one line, at most three. Names and structure carry the rest. A new exported Go identifier SHOULD have a doc comment that starts with its name; a function returning a boolean "reports whether".
- One thought is one line. Do not hard-wrap it at 80 or 120 columns, and do not split it into several short sentences.

  Bad, wrapped early:
  ```go
  // The reason a refused request's log line carries when the limiter did
  // not turn it away. See ../docs/observability.md, "The request record".
  ```
  Bad, one thought split into three:
  ```go
  // Legacy request header names. The gateway ignores these for all callers.
  // Enablement comes from GATEWAY_CHAT_FRAMES_ENABLED and /v1/admin/settings;
  // Join comes from the frozen session.
  ```
  Good:
  ```go
  // Legacy request headers, ignored by the gateway: enablement and Join come from its own settings and the frozen session.
  ```
- An explanation that does not fit in three lines MUST go in the doc that owns the area ("Docs" says where), and the code keeps one line pointing to it: `// See devshard/docs/storage-design.md.`
- A comment MUST NOT contain history or ad-hoc labels ("previously", "now", "fix for", finding codes such as `H1`, `O4`, `D3` or `M2`, review-round names, tracker IDs); that belongs in the commit message. The same labels MUST NOT appear in the name of a file, a test or a branch. A new `TODO` names a public issue: `TODO(#1234): ...`.
- You MUST NOT add or rewrite comments in code you did not change. A comment that names a CVE or a security reason stays next to the code it guards.

## Docs

A doc is for a reader who has not read the code and has to understand a part of gonka, run it or change it. Where a doc goes depends on what it says; before you write one, look for the doc that already covers the area and extend it.

### Where docs live

- `proposals/<area>/`: design specs and proposals, one directory per area, usually starting with `README.md`, with plans and reports beside it (`proposals/poc/`, `proposals/mlnode-upgrade/`). `proposals/governance-artifacts/update-vX.Y.Z/` holds the files of one governance upgrade proposal and is not a place for design.
- `docs/` at the root: network-wide documents. Operator guides (`join_chain.md`, `upgrades.md`, `release.md`, `voting.md`), the protocol and the tokenomics (`gonka_poc.md`, `tokenomics.md`, `security-model.md`), module specs in `docs/specs/<module>/`, decision records in `docs/adr/`, `docs/observability/` and the chat API in `docs/chat-api/`.
- `devshard/docs/`: how devshard works and is released and operated (`inference-lifecycle.md`, `upgrade.md`, `rolling-update.md`, `storage-design.md`), with plans and pre-proposals in `devshard/docs/proposals/`. `devshard/testenv/docs/` holds the test environment's notes.
- `devshard/cmd/gateway/docs/` (on the devshard release branches, for example `devshard/v7`): the gateway's architecture, configuration, operations, observability and runbook, next to `devshard/cmd/gateway/README.md` and `devshard/cmd/gateway/config/README.md`.
- `mlnode/docs/` and `mlnode/packages/<package>/docs/`: ML node notes and the OpenAPI documents of the packages (`make generate-docs`). `inference-chain/docs/` is the chain's OpenAPI document and the code that serves it, not a place for prose; chain design goes in `proposals/<area>/`, and the usage of a module in its `README.md`.
- Package and directory `README.md` files beside the code: `inference-chain/x/genesistransfer/`, `inference-chain/x/restrictions/`, `decentralized-api/broker/`, `decentralized-api/internal/event_listener/`, `devshard/e2e/`, `devshard/testenv/`, `mlnode/packages/*/`, `testermint/`, `local-test-net/`, `genesis/`.
- `CONTRIBUTING.md` is the human process (branches, proposals, review, governance) and `AGENTS.md` files hold the rules for agents; neither carries a component's design or configuration.

### What goes where

- A design spec or proposal (the problem, the approach, the alternatives, the rollout) goes in `proposals/<area>/`. A protocol or architecture change links its proposal discussion as well ("Workflow", step 1).
- A description of how an existing component works, is configured, run and recovered goes in that component's `docs/`; network-wide material goes in the root `docs/`.
- What a package is for, its boundaries and how to use it go in its `README.md`.
- The HTTP API of a server goes beside the server: an OpenAPI document where the component has one (`mlnode/packages/*/docs/openapi.json`, regenerated with `make generate-docs` rather than edited; `inference-chain/docs/static/openapi.yml`), and prose in `docs/chat-api/` or the component's `docs/`.
- Design, background, incident history and the reason for a choice MUST go in a doc, not in a comment; the doc is where a later reader looks.

### How a doc is written

- State the purpose first: what the thing is for and who reads the doc. Then the mechanism, the data flow (who calls whom, what is stored where), the configuration with the exact names and defaults, and an example a reader can run or compare against.
- Markdown MUST keep one physical line per paragraph and per list item; do not rewrap existing files. Name files, functions, variables and flags exactly as the code spells them, and write nothing that the code does not do.
- Link to the doc that owns a fact instead of copying it. A default, a limit or a rule appears in one doc and every other doc links there.
- Code MUST point to its doc with one line: `// See devshard/docs/storage-design.md.`. The line names a file that exists. "Comments" says when an explanation leaves the code.

### When docs change

A pull request MUST update, in the same change, the docs that describe the behaviour it changes. This applies to:

- a new or changed environment variable, setting, flag or parameter, with its name, default and meaning, documented where its neighbours are (find the place by searching for a neighbouring name);
- a new or changed metric, log line, endpoint, message or error;
- a change of behaviour that an operator, a host, a gateway user or another component can see;
- a protocol change, which also updates the spec it changes and the proposal it follows.

The pull request template's checklist asks for this; fix a doc you find wrong in code you are changing, and report one you find elsewhere.

## Code

- A number or string with a meaning MUST be a named constant whose name says what it means; a bare `""` or `0` meaning "none" or "unknown" is one too. A midpoint's division by 2 needs no name.
- Names in new code MUST be full words with no cryptic abbreviations, in tests too: booleans read as predicates, functions as verbs, collections as plurals.
- A new boolean environment variable MUST end in `_ENABLED` and be turned off with `false`. Existing `_DISABLED` variables (`DAPI_CHAINORACLE_DISABLED`, `DEVSHARD_GATEWAY_DISABLED`, `DEVSHARD_GATEWAY_HOST_PING_DISABLED`) keep their names because operators set them.
- A rule, constant or encoder MUST live in the one package that owns it and be called from there. When you change a shared rule, update every caller in the same change.
- A new production file SHOULD stay under 500 lines; do not add a new responsibility to a file already over it.
- A queue, cache, allocation or loop sized by input from another party (host, gateway, client, ML node, chain field) MUST have a fixed bound. A performance parameter you pick (buffer, batch or pool size, interval) SHOULD come with a measurement on realistic data, stated in the PR.
- Versions in a Makefile, Dockerfile, workflow or `go.mod` MUST be pinned; never `latest`.
- You MUST NOT edit generated code (`*.pb.go`, `*.pb.gw.go`, `*.pulsar.go`) by hand; change the `.proto` file and regenerate (CI: `verify-proto-go-generation.yml`, chain only).
- Secrets, private keys and mnemonics MUST NOT be committed; test keys are named as test keys.

## Tests

- A new test MUST be deterministic: no real sleep, timer, ticker, network or polling loop. Inject the clock or use `testing/synctest`, and wait on the component's own signal (a channel, a `WaitGroup`, a hook in a fake). Existing tests that sleep are not a model.
- A new Go test SHOULD carry one `// Test flow:` block directly above the `func Test...` line as its doc comment, never inside the function body, with numbered steps saying what the test does, and no other comments inside the body. In `devshard` it MUST; `devshard/e2e/protocol_test.go` shows the form.
- A test checks behaviour and fails when the code is wrong. For a bug fix, show the test failing before the fix. You MUST NOT make a check pass by weakening, skipping or deleting a test or by raising a timeout; a failing test means the change is wrong until shown otherwise.

## Consensus-critical changes

A change is consensus-critical when it changes what the chain stores, computes in a transaction, BeginBlock or EndBlock, or verifies from a signature. [`inference-chain/AGENTS.md`](./inference-chain/AGENTS.md) has the details.

- State-machine code MUST be deterministic: no wall clock, no map iteration order, no floating point, no unseeded randomness, no I/O, no goroutines.
- Chain code outside `cmd/`, `testutil/` and tests MUST NOT use `panic` or `Must*` helpers (CI: `dont_panic.yml`).
- A state-breaking change MUST ship in an upgrade handler under `inference-chain/app/upgrades/vX_Y_Z/`; a store layout change bumps the module's consensus version and registers a migration.
- A new or changed parameter MUST have a default, validation, a value set by the upgrade handler on the live chain, and a matching field in `testermint/src/main/kotlin/data/AppExport.kt`.
- Signed bytes MUST stay byte-identical for every message that was already signed: compare them at the base and at your head from one fixture with every field set. A new field is inside the signed bytes on both the signing and the verifying side.

## Changes that cross versions

- Devshard major versions do not interoperate: each approved version runs as its own process and a session is bound to one protocol version. Devshard code MUST carry no branch for an older devshard version; only the chain branches on version ([`devshard/AGENTS.md`](./devshard/AGENTS.md)).
- Chain and API node binaries upgrade together at the upgrade height (Cosmovisor), so a `decentralized-api` change that needs a chain change MUST ship in the same upgrade.
- An ML node API change MUST keep the previous API version served until API nodes have switched, as the dual-version rollout in `CONTRIBUTING.md` describes.

## Commits

- One commit per problem area, with a Conventional Commit subject scoped to the component (`fix(devshard): ...`, `test(testermint): ...`) and a short body.
- A commit or PR MUST NOT carry AI attribution (no `Co-Authored-By` for an AI tool, no "Generated with" line) and MUST NOT mention internal tracker IDs, private ticket links or personal notes; refer only to public gonka-ai/gonka issues, PRs and discussions.
- Read your own diff as a stranger would (`git diff --stat <base>...HEAD`, then the full diff): every file belongs, nothing is generated by accident, no stray scripts, logs or screenshots.

## Changing this file

- Add a rule when a reviewer has had to correct the same thing twice. Remove a rule when a linter or a CI check starts to enforce it, and name the check instead.
- A relative link in an `AGENTS.md` file MUST point to a path that exists on the branch the file is on (CI: `agent-standard.yml`). A fact that changes with a release (a version, an image tag, a digest) stays in the file that sets it; name that file here instead of copying the value.
