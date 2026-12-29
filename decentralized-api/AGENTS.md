# Agent guidelines for decentralized-api

The repository-wide rules in [`../AGENTS.md`](../AGENTS.md) apply; this file adds the API node's own. Rules use MUST, SHOULD and MAY as RFC 2119 defines them.

## What the API node does

The API node runs beside each participant's chain node and is the participant's only process that talks to both the chain and its ML nodes.

- Chain side: `cosmosclient/` signs and sends the participant's transactions; `internal/event_listener/` follows blocks and events; `chainphase/` tracks the epoch phase. `poc/` runs the participant's side of proof of compute (PoC): committing results, answering proof requests and validating other participants' samples.
- ML node side: `broker/` keeps the participant's ML nodes, their models and their status, and hands out locks on them (`AcquireMLNode` in `broker/node_lock.go`). `mlnodeclient/` calls the ML node's `/api/v1` HTTP API. `nodemanager/` exposes the broker to devshard hosts over gRPC (`AcquireMLNode`, `ReleaseMLNode`, defined in `common/nodemanager/nodemanager.proto`): a host process borrows a node for one request and releases it with the outcome.
- Servers under `internal/server/`: `public` (participant-facing HTTP: `GET /v1/versions`, the PoC proof routes, and the deprecated `/v1/chat/completions` routes, which answer with a pointer to `/devshard/{version}`), `admin` (`/admin/v1/`: ML nodes, models, price proposals) and `mlnode` (PoC artifacts that ML nodes post under `/v2/poc-batches/`, `GET /versions` with the local overrides from `apiconfig/devshard_version_overrides.go`, and `/sd/devshardd`). Inference itself is served by the devshard hosts ([`../devshard/AGENTS.md`](../devshard/AGENTS.md)).
- Configuration is loaded by `apiconfig/` with koanf from YAML (`config*.yaml`) and `DAPI_` environment variables.
- Docs: package READMEs (`broker/README.md`, `internal/event_listener/README.md`, `internal/server/public/README.md`) and `statsstorage/statsstorage.md`; this component has no `docs/` directory, so operator-facing configuration goes in the root [`../docs/`](../docs/) and design in [`../proposals/`](../proposals/). The root `AGENTS.md` "Docs" section says what goes where.

## Build and test

Run from `decentralized-api/`.

```sh
go build ./...
go vet ./<touched>/...
go test ./<touched>/...   # while iterating
go test ./...             # once, before the PR (CI: verify.yml)
golangci-lint run --new-from-merge-base=origin/<base> ./...   # <base> is the branch the PR targets
```

- The module has no golangci-lint configuration of its own, so lint runs the default linters; its existing issues are why the command compares against the base.
- The module builds against the chain and `common` through `replace` directives in `go.mod` (`../inference-chain`, `../common`). A change to chain messages, queries or `common` MUST be built and tested here too, and a change that needs a chain change MUST ship in the same upgrade, since the chain and API node binaries upgrade together.
- Integration behaviour runs in testermint ([`../testermint/AGENTS.md`](../testermint/AGENTS.md)); `make build-docker` at the repository root builds the image it uses.

## Rules and pitfalls

- Protocol deadlines (PoC stages, commit windows, validation) MUST follow block height and the epoch phase from the chain, not the local clock; [`../proposals/poc/`](../proposals/poc/) holds the timing specs, and code that implements one points to it with one `// See proposals/poc/<file>.md.` line.
- A request the API node sends to an ML node (`mlnodeclient/`) MUST work against the ML node versions still deployed: the ML node keeps its previous API version during a rollout, and the API node switches only when the new one is available.
- An outbound HTTP request to an address another participant supplied (read from the chain or a peer) SHOULD go through `common/httpguard` (`httpguard.NewDialer`, `httpguard.NewNoRedirectClient`), so private addresses stay blocked unless `DAPI_ALLOW_PRIVATE_ADDRESSES` allows them, as `poc/proof_client.go` does. Do not copy the local `NewNoRedirectClient` in `internal/server/public/post_chat_handler.go`.
- A configuration key gets its default and validation in `apiconfig/`. `DAPI_`-prefixed environment variables override keys, with `__` as the nesting separator (`DAPI_API__PORT` sets `api.port`); a new key SHOULD keep that mapping instead of reading `os.Getenv` directly, although a few existing reads do (`DAPI_CHAINORACLE_DISABLED`, `DAPI_ALLOW_PRIVATE_ADDRESSES`).
