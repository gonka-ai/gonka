# Agent guidelines for inference-chain

The repository-wide rules in [`../AGENTS.md`](../AGENTS.md) apply; this file adds the chain's own. Rules use MUST, SHOULD and MAY as RFC 2119 defines them; `(CI)` names the workflow that checks a rule.

## What the chain does

The chain is a Cosmos SDK application. Every validator runs this code and must reach the same state from the same blocks, so a bug here can halt the network or split consensus.

- Modules live under `x/`: `inference` (participants, epochs, proof of compute (PoC), devshard escrows, parameters), `bls`, `bookkeeper`, `collateral`, `genesistransfer`, `restrictions` and `streamvesting`. `x/inference` is where almost all protocol logic is; the design of the others is in `proposals/` (for example `proposals/bls/`, `proposals/bookkeeping/`).
- Epochs run in `x/inference/module/module.go`: `BeginBlock` and `EndBlock` drive the PoC stages, validator-set changes and the next epoch's model assignment. `ComputeNewWeights` (`x/inference/module/chainvalidation.go`) turns committed and validated PoC results into participant weights. `ClaimRewards` pays a participant for an epoch.
- Inference requests are not chain messages. They are served inside devshard sessions and reach the chain only as an escrow. `CreateDevshardEscrow` (`x/inference/keeper/msg_server_create_devshard_escrow.go`) locks the user's coins and fixes the group of host slots (`calculations.GetSlotsFromSorted`); `SettleDevshardEscrow` (`msg_server_settle_devshard_escrow.go`) pays each host its cost plus a share of the fees and refunds the remainder. `VerifyDevshardSettlement` (`devshard_settlement.go`) checks the settler, the nonce, the approved version and a quorum of host signatures over the state root first. The session side is described in [`../devshard/AGENTS.md`](../devshard/AGENTS.md).
- Governance parameters live in `proto/inference/inference/params.proto` and `x/inference/types/params.go`. Approved devshard versions are not parameters: they sit in their own store, changed by `MsgPutDevshardApprovedVersion` and `MsgDeleteDevshardApprovedVersion`.
- State-machine code is everything a transaction, BeginBlock, EndBlock, an upgrade handler or a store migration runs, including the keeper functions they call. Queries and CLI commands under `x/` are not, but a helper they share with a message server is.
- Docs: module usage in `x/<module>/README.md` (`genesistransfer`, `restrictions`) and the specs in [`../docs/specs/`](../docs/specs/); design in [`../proposals/`](../proposals/). `docs/` here is the OpenAPI document and the code that serves it. The root `AGENTS.md` "Docs" section says what goes where.

## Build and test

Run from `inference-chain/`.

```sh
go build ./...
go vet ./x/<module>/...
go test ./x/<module>/...   # while iterating
go test ./...              # once, before the PR (CI: verify.yml)
golangci-lint run ./...    # CI: dont_panic.yml, which pins the golangci-lint version
make proto                 # ignite generate proto-go
make mock-expected-keepers # after changing x/inference/types/expected_keepers.go
```

- Keeper tests build a keeper from `testutil/keeper/` with mocks generated from `expected_keepers.go`; copy a neighbouring test in the same package rather than assembling one.
- The Go version is the one in `go.mod`, and the golangci-lint version is the one `.github/workflows/dont_panic.yml` pins. A newer local golangci-lint can report findings that CI does not; you do not need to fix them.
- Behaviour that other components observe (epochs, PoC, rewards, validation, governance) SHOULD also get a testermint test; see [`../testermint/AGENTS.md`](../testermint/AGENTS.md).

## Determinism

- State-machine code MUST NOT read the wall clock; use the block height or the block time from the context, never `time.Now()`.
- It MUST NOT depend on map iteration order where the order can reach state, events, errors, gas or a returned list: iterate sorted keys (`slices.Sorted(maps.Keys(m))`) or a slice.
- It MUST NOT use `float32` or `float64`: use the decimal types the surrounding code uses (`github.com/shopspring/decimal`, or `cosmossdk.io/math` integers and `LegacyDec`).
- It MUST NOT draw from the global `math/rand` source: derive a seed from chain data and use `rand.New(rand.NewSource(seed))`, as `x/inference/module/model_assignment.go` does.
- It MUST NOT start goroutines, call the network, read files or environment variables, or depend on node-local configuration.
- Chain code outside `cmd/`, `testutil/` and tests MUST NOT use `panic` or `Must*` helpers; return an error (CI: `dont_panic.yml`). The `forbidigo` pattern `Must` in [`.golangci.yml`](./.golangci.yml) matches any identifier that contains it, so a name such as `MustNotX` fails too.
- Collections SHOULD be read by prefix range (`collections.NewPrefixedPairRange`) rather than loaded whole, and work in BeginBlock and EndBlock MUST NOT grow with accumulated state without a cap or pagination.

## Upgrades, migrations and parameters

- A state-breaking change (new or removed store data, changed handling of an existing message, a new, changed or removed parameter) MUST ship in the upgrade handler of the release it belongs to, under `app/upgrades/vX_Y_Z/`, registered with `setTrackedUpgradeHandler` in `app/upgrades.go`. A new upgrade train starts from [`../skills/upgrade-bootstrap/SKILL.md`](../skills/upgrade-bootstrap/SKILL.md); [`app/upgrade_handler_primer.md`](./app/upgrade_handler_primer.md) explains the handler.
- A store layout change MUST bump the module's `ConsensusVersion` in `x/<module>/module/module.go` and register the migration with `RegisterMigration` in `app/upgrades.go`; the upgrade handler calls `mm.RunMigrations`.
- A new parameter MUST get a field in `proto/inference/inference/params.proto`, a default in `x/inference/types/params.go`, a check in `Params.Validate`, and an explicit value set by the upgrade handler, because a live chain does not pick up new defaults (see `migratePoCChallengeParams` in `app/upgrades/v0_2_16/upgrades.go`).
- Every parameter MUST also be added to `testermint/src/main/kotlin/data/AppExport.kt`; the governance tests fail otherwise.
- Each migration step of an upgrade handler SHOULD have a test beside it in `upgrades_test.go`, as `app/upgrades/v0_2_16/upgrades_test.go` does.

## Protobuf and signed bytes

- You MUST edit `.proto` files under `proto/` and regenerate with `make proto`; commit the generated files. Regenerating from the committed `.proto` files MUST leave no diff (CI: `verify-proto-go-generation.yml`).
- A protobuf field number MUST NOT be renumbered, retyped or reused; mark a removed field `reserved`. A message that clients sign keeps its bytes for every field that existed before.
- `network_node.proto` is not stored in this repository: [`../copy_proto.sh`](../copy_proto.sh) copies it from a sibling `chain-protos` checkout, so change it there first.
- `VerifyDevshardSettlement`, `ComputeDevshardHostStatsHash` and `validateDevshardSettlementVersionApproved` in `x/inference/keeper/devshard_settlement.go` verify bytes that devshard hosts sign. A change there MUST follow the signed-bytes rules in [`../devshard/AGENTS.md`](../devshard/AGENTS.md).
