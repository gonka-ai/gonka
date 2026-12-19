# Agent guidelines for devshard

Devshard code outside `cmd/gateway` and `gatewayprotocol` is host code: every host of a group runs it, it signs the state roots and settlements the chain verifies, and it moves escrow money. The repository-wide rules in [`../AGENTS.md`](../AGENTS.md) apply; this file adds the protocol rules. Changes under `cmd/gateway/` also follow [`cmd/gateway/AGENTS.md`](./cmd/gateway/AGENTS.md). Changes under `gatewayprotocol/`, the protocol rules the gateway shares with hosts and the chain, follow this file and the gateway file both, as [`gatewayprotocol/AGENTS.md`](./gatewayprotocol/AGENTS.md) says. Rules use MUST, SHOULD and MAY as RFC 2119 defines them; `(CI)` names the workflow that checks a rule.

Design and protocol docs live in [`docs/`](./docs/) and [`docs/proposals/`](./docs/proposals/); code links them with one `See devshard/docs/<file>.md.` line.

## What devshard does

A devshard session serves inference for one escrow. The chain holds the money and the group of host slots; the session holds everything else, off chain, until settlement.

- The user side (`user/`, `Session` in `user/session.go`) turns each request into a signed diff: a nonce, transactions and the resulting state root (`proto/devshard/v1/diff.proto`). It sends the diff to the hosts and collects their signatures.
- A host (`host/`, run by `cmd/devshardd`) applies each diff to its copy of the state machine (`state/machine.go`: `ValidateDiff`, `ApplyDiff`), executes its part of the inference on an ML node it borrows from the participant's API node over gRPC (`common/nodemanager`), signs the new state root and gossips signatures (`gossip/`) so every host can prove the latest nonce. `heightsync/` tracks whose turn each slot has as the chain height advances; `storage/` persists the sessions.
- Settlement sends the final state root, nonce, per-slot statistics and signatures to the chain in `MsgSettleDevshardEscrow`. The chain recomputes the signed state root and requires a quorum of slot signatures; the money rules are in [`../inference-chain/AGENTS.md`](../inference-chain/AGENTS.md).
- `cmd/devshardd` is the host daemon. It is a child process of `versiond` (`../versioned/`), one process per approved version, behind the path `/devshard/<version>/`. `cmd/devshardctl` is a local OpenAI-compatible proxy over the user side ([`docs/proxy-architecture.md`](./docs/proxy-architecture.md)). `cmd/devshard-host` and `cmd/mock-chain` are the stub host and chain that the end-to-end and testenv stacks use. The gateway is on the release branches.
- Start with [`docs/inference-lifecycle.md`](./docs/inference-lifecycle.md), [`docs/upgrade.md`](./docs/upgrade.md), [`docs/rolling-update.md`](./docs/rolling-update.md), [`docs/storage-design.md`](./docs/storage-design.md) and [`docs/params-dataflow.md`](./docs/params-dataflow.md); they hold the depth this file leaves out.

## Build and test

Run from `devshard/`.

```sh
go build ./...
go vet ./<touched>/...
go test -race ./<touched>/...      # while iterating
make test                          # once, before the PR (CI: verify.yml, "Build and Test Devshard")
golangci-lint run --new-from-merge-base=origin/<base> ./...   # <base> is the branch the PR targets
```

- `make test` runs the whole module through gotestsum. `make e2e` builds the mock chain, host and `devshardctl` images and runs `docker-compose.e2e.yml`; the stacks under `testenv/` do the same with versiond and the router. Both need Docker. Run them when a change alters a host's lifecycle or the host and gateway exchange, and say so in the PR.
- `make ci-testenv-unit` runs the testenv unit checks without Docker.
- The module has existing lint issues, so `--new-from-merge-base` MUST report none for your change.
- The tests under `e2e/` carry a `// Test flow:` block directly above the `func Test...` line, never inside the function body (`e2e/protocol_test.go`). A new test in `devshard/` MUST carry that block.

## Versions

- Devshard major versions do not interoperate. Each approved version runs as its own child process under versiond ([`docs/upgrade.md`](./docs/upgrade.md), "Multiple versions per host"), a session stays bound to the protocol version it started with, and storage refuses a mixed one (`ErrSessionVersionConflict` in `storage/interface.go`). Devshard code MUST therefore carry no branch for an older devshard major version.
- Only the chain branches on devshard version: `validateDevshardSettlementVersionApproved` and the approved-version store in `inference-chain/x/inference/keeper/`. A change that needs the chain to accept a new version goes there, in a chain upgrade.
- Within one version, builds replace one another by rolling update ([`docs/rolling-update.md`](./docs/rolling-update.md)), so hosts of one group can run two builds of the same version at once. A change to what a host computes, signs, stores or sends MUST keep the old and new build in agreement on state roots, signatures, diffs and votes, and a store written by either build MUST load in the other. If it cannot, it belongs in a new major version.

## Protocol checks

Answer each check that your change reaches in the PR under "Compatibility and upgrade impact", and say in one line why a check is not reached.

- Signed bytes. For every message family that existed at the base, the signed bytes at your head MUST be byte-identical to the base, built from one fixture with every field non-zero (a zero field is omitted and hides a missing one). Run `go test ./types/ -run 'TestAllDevshardProtoMessagesClassified|TestSignedProtoPreimagesAreNotInterchangeable|TestCanonicalSignedBytesRejects|TestSignedPreimageDomainsAreUnique'` (CI: `verify.yml`, "Build and Test Devshard"), and treat a regenerated golden file as a breaking change until shown otherwise.
- A new field MUST be inside the signed bytes, and the chain MUST read the same field (`VerifyDevshardSettlement`, `ComputeDevshardHostStatsHash`). Encoding stays deterministic: sorted maps, fixed field order. A changed domain tag is a protocol break.
- Money conservation. For the escrow, amount = host payouts + fees + refund; compute each term independently, because a term computed as "total minus the others" makes the equation always true. Every new arithmetic path MUST check overflow and underflow, handle the remainder of a division, and be tested at a zero price and a zero fee. A balance changed in one place is restored on the rollback path too.
- Nonce and vote accounting. For every new or changed skip, retry, throttle, timeout or quarantine branch, state what happens to the nonce and who pays: the escrow's fee per nonce, the nonce budget, misses and on which host, and user latency. Say whether the work is retried or dropped.
- Chain parameters. For each parameter read or added, state where it comes from (frozen on the escrow at creation, live governance parameter, environment, compiled default) and what an older chain without the field yields. A value every host of a group must agree on MUST come from the escrow, never from local configuration or a live read.
- Host and gateway contract. A field added to `bridge.EscrowInfo`, the session config or the snapshot MUST be copied in every direction: query to info, info to cache and back (`cmd/devshardd/bridge/caching.go`, checked by `caching_conformance_test.go`), config to snapshot and back (`types/snapshot_codec.go`), the gateway's own escrow read, and the mock chain. The gateway and the hosts read it with the same default.
- Peer input. Every length, count or value read from another party MUST have a bound and an overflow check before it sizes an allocation, a queue, a loop or a cache key. Every path that accepts the same artifact (live check and stored evidence, host and gateway parser, replay and live stream) MUST apply the same rules.

## Code and docs

- A new boolean environment variable MUST be named `DEVSHARD_..._ENABLED`, like `DEVSHARD_HOST_EVENTS_ENABLED` in `cmd/devshardd/config.go`.
- In a package with a `vocabulary.go` (`cmd/devshardd/inference/vocabulary.go`, and `user/vocabulary.go` on the release branches), new wire strings and typed enums MUST go there.
- Comment density, error style and lock discipline follow the surrounding package. The gateway's stricter comment rules do not apply to host code.
- A changed protocol behaviour MUST update its doc under `docs/` in the same change.
