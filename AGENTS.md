# Agent guidelines for gonka

Gonka is a decentralized AI inference network. This file says how the pieces fit together, how a change goes from issue to merged pull request (PR) and what the code does not tell you. A component with rules of its own has a nested `AGENTS.md`; read it before you change a file under that directory; its rules are not repeated here. When two files disagree, the one nearer to the file you change wins, and an explicit request from the person running you overrides both. [`CONTRIBUTING.md`](./CONTRIBUTING.md) is the human process (base branches, proposals, review, governance).

Rules use the words MUST, SHOULD and MAY as RFC 2119 defines them. `(CI)` after a rule names the workflow that checks it; every other rule is on you.

## How gonka works

- The chain (`inference-chain`, a Cosmos SDK application) registers participants and runs epochs. In an epoch each participant proves its compute (proof of compute, PoC): its ML nodes run the PoC computation, its API node commits and submits the result, other participants validate samples, and `ComputeNewWeights` turns the validated results into the next epoch's weights.
- Every participant runs an API node (`decentralized-api`) beside its chain node. It sends the participant's transactions, follows chain events and epoch phases, manages the participant's ML nodes, and serves `GET /versions`, the approved devshard versions from the chain plus local overrides, which `versiond` polls.
- An ML node (`mlnode`) is a GPU server that runs inference and the PoC computation. The API node calls its `/api/v1` HTTP API.
- Inference requests are not chain transactions; they run inside devshard sessions (`devshard`). A user locks coins in an escrow with `MsgCreateDevshardEscrow`; the chain picks the escrow's host slots from the epoch's participants by weight and freezes the token price, fees and timeouts on it. Each request is a signed diff that every host applies, serves on an ML node borrowed from its API node and signs (`devshard/AGENTS.md`, "What devshard does").
- Settlement closes the escrow with `MsgSettleDevshardEscrow`. `VerifyDevshardSettlement` accepts it only from the escrow's creator, with a quorum of slot signatures (2n/3+1), for an approved devshard version; each host is paid its cost plus a share of the fees and the rest is refunded to the user.
- Each approved devshard version runs as its own child process of `versiond` (`versioned/`), reached on `/devshard/<version>/...` through `versiond-router`, and versions change with governance, without a chain upgrade (`devshard/docs/upgrade.md`).
- The user side of a session is `devshard/user`, which `devshard/cmd/devshardctl` wraps as a local proxy; the gateway (`devshard/cmd/gateway`, on the devshard release branches) is the production user, an OpenAI-compatible service that owns escrows and races each request across several hosts.

## Workflow

1. Find the issue, or open one with the template that fits in `.github/ISSUE_TEMPLATE/` (`bug_report.md`, `feature_request.yml`, `task.yml`). First search open issues and PRs for the same symbol (`gh issue list` and `gh pr list --state open`, each with `--repo gonka-ai/gonka --search "<symbol>"`) and name any overlap in the PR. A protocol or architecture change MUST link its proposal discussion.
2. Write the design (approach, files and functions, edge cases, the tests that prove it) before you read anyone else's attempt; then compare with open PRs and take the better idea from either side.
3. Branch from the base `CONTRIBUTING.md` names (`main`, the current `upgrade-vX.Y.Z` branch when maintainers ask, or the devshard release branch the issue names, for example `devshard/v7`) and confirm the code you will change exists there.
4. Change the code with its tests and docs. Run the gates of every module you changed and read their output.
5. Use the PR template that fits: `gh pr create --template bugfix.md` for a bug fix, `--template feature.md` for a feature, the default `pull_request_template.md` otherwise (in `.github/PULL_REQUEST_TEMPLATE/` and `.github/`). Fill each section from the examples in the template's comments and delete one that does not apply; never write "N/A" and never leave one empty.
6. The "Linked issue" section holds only issue references, one per line. Write `Refs #<n>`: GitHub applies a closing keyword only to a PR into the default branch, and an issue whose fix ships in an upgrade stays open until the upgrade is released. Write `Closes #<n>` only for a PR into `main` whose change needs no release.
7. The gates pass before review. Do not push, open a PR, or post a review or comment unless the person running you asked for that action.

## Components

| Directory | What it is | Language | Nested rules |
| --- | --- | --- | --- |
| `inference-chain/` | the chain | Go | [`inference-chain/AGENTS.md`](./inference-chain/AGENTS.md) |
| `decentralized-api/` | the API node beside each chain node | Go | [`decentralized-api/AGENTS.md`](./decentralized-api/AGENTS.md) |
| `devshard/` | host daemon, sessions, signing, storage and settlement of escrows | Go | [`devshard/AGENTS.md`](./devshard/AGENTS.md) |
| `devshard/cmd/gateway/` | the gateway, on the devshard release branches | Go | [`devshard/cmd/gateway/AGENTS.md`](./devshard/cmd/gateway/AGENTS.md) |
| `devshard/gatewayprotocol/` | protocol rules shared by gateway, hosts and chain, on the devshard release branches | Go | [`devshard/gatewayprotocol/AGENTS.md`](./devshard/gatewayprotocol/AGENTS.md) |
| `common/` | Go module imported by `decentralized-api` and `devshard` through `replace` directives | Go | this file |
| `mlnode/` | the ML node, Poetry packages under `packages/` | Python | [`mlnode/AGENTS.md`](./mlnode/AGENTS.md) |
| `testermint/` | integration tests on a local chain, API nodes and mock ML nodes in Docker | Kotlin | [`testermint/AGENTS.md`](./testermint/AGENTS.md) |
| `proposals/` | design specs, one directory per area | Markdown | this file |
| `deploy/`, `versioned/`, `versiond-router/`, `proxy*/`, `edge-api*/` | deployment, binary version management, routing | Go, shell, config | this file |

## Gates

Each module's `AGENTS.md` lists its gates under "Build and test": run the touched packages while iterating and the whole module once at the end.

- `common` has no file of its own: run `go build ./...`, `go vet ./<touched>/...` and `go test ./...` there. It is a change to every module that imports it, so you MUST also run the gates of `decentralized-api` and `devshard`.
- `gofmt -l <changed .go files>` MUST print nothing (CI: `agent-standard.yml`). The repository as a whole is not gofmt-clean, so check the files you changed.
- Lint MUST add no new issue in the module you changed; use the golangci-lint version that `dont_panic.yml` pins. CI lints only `inference-chain` (`dont_panic.yml`); the other modules run the default linters and no workflow checks them, so that gate is on you.

## Comments

- A comment states a contract or a non-obvious local reason, in one line, at most three. Names and structure carry the rest. A new exported Go identifier SHOULD have a doc comment that starts with its name; a function returning a boolean "reports whether".
- A Go declaration block is commented above the block, never inside it: no comment between the entries of a `const (...)`, `var (...)` or `type (...)` block, and none on a struct field. When one entry needs explaining, the block's comment or the entry's name says it; when that takes more than three lines, it goes to the doc that owns the area. Generated code is exempt.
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
- Design, background, incident history, the reason for a choice and any explanation longer than three lines MUST go in the doc that owns the area ("Docs" says where). The code keeps one line pointing to a file that exists: `// See devshard/docs/storage-design.md.`
- A comment MUST NOT contain history or ad-hoc labels ("previously", "now", "fix for", finding codes such as `H1`, `O4`, `D3` or `M2`, review-round names, tracker IDs); they belong in the commit message, and MUST NOT appear in the name of a file, a test or a branch either. A new `TODO` names a public issue: `TODO(#1234): ...`.
- You MUST NOT add or rewrite comments in code you did not change. A comment that names a CVE or a security reason stays next to the code it guards.

## Docs

A doc is for a reader who has not read the code and has to understand a part of gonka, run it or change it. Before you write one, look for the doc that already covers the area and extend it.

### Where docs live

- `proposals/<area>/`: design specs and proposals (the problem, the approach, the alternatives, the rollout), usually starting with `README.md`, with plans and reports beside them. `proposals/governance-artifacts/update-vX.Y.Z/` holds the files of one governance upgrade proposal and is not a place for design.
- `docs/` at the root: network-wide documents. Operator guides (`join_chain.md`, `upgrades.md`, `release.md`, `voting.md`), the protocol and the tokenomics (`gonka_poc.md`, `tokenomics.md`, `security-model.md`), module specs in `docs/specs/<module>/`, decision records in `docs/adr/`, `docs/observability/` and the chat API in `docs/chat-api/`.
- Component docs: `devshard/docs/` and `devshard/testenv/docs/`, `devshard/cmd/gateway/docs/` (release branches) and `mlnode/docs/`; each component's `AGENTS.md` says what they hold.
- Package and directory `README.md` files beside the code, such as `devshard/e2e/`, `devshard/testenv/`, `testermint/`, `local-test-net/` and `genesis/`.
- Neither `CONTRIBUTING.md` nor an `AGENTS.md` file carries a component's design or configuration.

### What goes where

- How an existing component works, is configured, run and recovered goes in that component's `docs/`.
- What a package is for, its boundaries and how to use it go in its `README.md`.
- The HTTP API of a server goes beside the server: an OpenAPI document where the component has one (`mlnode/packages/*/docs/openapi.json`, regenerated rather than edited; `inference-chain/docs/static/openapi.yml`), and prose in `docs/chat-api/` or the component's `docs/`.

### How a doc is written

- State the purpose first: what the thing is for and who reads the doc. Then the mechanism, the data flow (who calls whom, what is stored where), the configuration with the exact names and defaults, and an example a reader can run or compare against.
- Markdown MUST keep one physical line per paragraph and per list item; do not rewrap existing files. Name files, functions, variables and flags exactly as the code spells them, and write nothing that the code does not do.
- Link to the doc that owns a fact instead of copying it. A default, a limit or a rule appears in one doc and every other doc links there.

### When docs change

A pull request MUST update, in the same change, the docs that describe the behaviour it changes:

- a new or changed environment variable, setting, flag or parameter, with its name, default and meaning, documented where its neighbours are (search for a neighbouring name);
- a new or changed metric, log line, endpoint, message or error;
- a change of behaviour that an operator, a host, a gateway user or another component can see;
- a protocol change, which also updates the spec it changes and the proposal it follows.

The PR template's checklist asks for this; fix a doc you find wrong in code you are changing, and report one you find elsewhere.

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

A change is consensus-critical when it changes what the chain stores, computes in a transaction, BeginBlock or EndBlock, or verifies from a signature. Its rules are in `inference-chain/AGENTS.md`: "Determinism", "Upgrades, migrations and parameters" and "Protobuf and signed bytes". The signed-bytes checks are in `devshard/AGENTS.md`, "Protocol checks".

## Changes that cross versions

Each file that owns a version boundary states its rule: devshard major versions and rolling builds in `devshard/AGENTS.md` ("Versions"), the chain and API node upgrading together in `decentralized-api/AGENTS.md`, and the ML node API keeping its previous version in `mlnode/AGENTS.md` and `CONTRIBUTING.md` (dual-version rollout).

## Commits

- One commit per problem area, with a Conventional Commit subject scoped to the component (`fix(devshard): ...`, `test(testermint): ...`) and a short body.
- A commit or PR MUST NOT carry AI attribution (no `Co-Authored-By` for an AI tool, no "Generated with" line) and MUST NOT mention internal tracker IDs, private ticket links or personal notes; refer only to public gonka-ai/gonka issues, PRs and discussions.
- Read your own diff as a stranger would (`git diff --stat <base>...HEAD`, then the full diff): every file belongs, nothing is generated by accident, no stray scripts, logs or screenshots.

## Changing this file

- Add a rule when a reviewer has had to correct the same thing twice. Remove a rule when a linter or a CI check starts to enforce it, and name the check instead.
- A relative link in an `AGENTS.md` file MUST point to a path that exists on the branch the file is on (CI: `agent-standard.yml`). A fact that changes with a release (a version, an image tag, a digest) stays in the file that sets it; name that file here instead of copying the value.
