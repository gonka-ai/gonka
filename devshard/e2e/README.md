# Devshard E2E Tests

This package contains Docker-backed end-to-end tests for `devshard`. The tests run real HTTP between the gateway (`cmd/gateway`) and `devshard-host` containers, use a local mock chain, and include Postgres in the smoke environment.

The Go tests own the service topology through `testcontainers-go`. The `docker-compose.e2e.yml` file only starts the Go test runner container.

## Topology

Each test starts an isolated Docker network with:

- `mock-chain`: testenv gRPC mock chain (`testenv/cmd/mockchain`) seeded from `e2e/mock-chain-config.yaml`; serves escrow/participant queries on `:9090` and the gateway's phase-gate stubs on `:9191` (`/v1/epochs/*`). With `MOCK_CHAIN_HUB_ADDR` set it also answers as the Hugging Face hub over TLS (`MOCK_CHAIN_HUB_DIR`, `MOCK_CHAIN_HUB_CERT`, `MOCK_CHAIN_HUB_KEY`); a scenario that aliases it `huggingface.co`, pins `hf_repo`/`hf_commit` on its epoch group and hands the gateway the certificate through `SSL_CERT_FILE` gets the pinned tokenizer without leaving the network.
- `mock-dapi`: testenv mock dapi (`testenv/cmd/mockdapi`, image `DEVSHARD_E2E_MOCK_DAPI_IMAGE`), the gateway's `NODE_MANAGER_ADDR` on `:9400`. It follows the mock chain's blocks over CometBFT and serves them as the dapi block feed, so the gateway's header-time map keeps a live tip; governance still comes from the mock chain (`DEVSHARD_PARAMS_SOURCE=chain`).
- `postgres`: smoke CI storage dependency.
- `devshard-host-0..2`: three participant hosts with stub inference.
- `devshard-gateway`: the OpenAI-compatible HTTP entry point for the test client, served by `cmd/gateway` with the stand's escrow registered through `DEVSHARDS_JSON`. Its own escrow routes live under `/devshard/{id}/v1/...` and are admin-gated. Its image comes from `DEVSHARD_E2E_GATEWAY_IMAGE` and is built by `make -C cmd/gateway image`, which `make e2e-images` calls.

Some recovery tests also attach named Docker volumes to host containers to verify SQLite-backed restart behavior.

## Running Locally

Build E2E images and run the full suite:

```sh
make -C devshard e2e
```

Run only the test suite using already-built images:

```sh
make -C devshard e2e-test
```

The runner compiles the test binary once, then runs three shards at the same time. Each shard's clock is 25 minutes. The short shard is every test that is not listed as a long accounting test or a timeout-protocol test.

Run one focused test:

```sh
DEVSHARD_E2E_DEBUG=1 docker compose -f devshard/docker-compose.e2e.yml run --rm e2e-test \
  go test ./e2e -run TestE2E_NonStreamingHappyPath -count=1 -v
```

## Debug Output

Enable debug logs with:

```sh
DEVSHARD_E2E_DEBUG=1 make -C devshard e2e-test
```

Debug mode prints E2E request/response details. The testcontainers Docker lifecycle logger is muted so output focuses on test behavior rather than container create/start/stop noise.

## Reports

The Compose runner uses `gotestsum` and writes one JUnit report:

```text
devshard/build/test-results/e2e/junit.xml
```

CI uploads this report as `devshard-e2e-junit-report` and publishes it as the `Devshard E2E Tests` check.

## Test Files

- `non_streaming_test.go`: non-streaming OpenAI-style completions, cache behavior, auth, request validation and finalization.
- `non_streaming_corner_cases_test.go`: non-streaming error and degraded-host behavior.
- `streaming_test.go`: SSE streaming shape, cache-hit streaming shape, and streaming/non-streaming cache isolation.
- `recovery_test.go`: SQLite volume restart and persistence scenarios.
- `protocol_test.go`: signature quorum and signed-nonce gossip convergence.
- `timeout_test.go`: refused-executor timeout votes, timeout transaction application, recovery, and finalization.
- `host_storage_loss_test.go`: a host that comes back with an empty store must be taught the escrow again in time to sign a finalize sent right after. Slot 1's votes finish while it is down, and no completion is sent after the restart, so a verifier reading tip 0 cannot send the journal. It fails until a host pulls the diffs it is missing as soon as it meets the gap: the gateway pushes only what follows its catch-up cursor, the host answers that it cannot reconcile the gap below it, and gossip recovery fetches that gap only on its 60 s tick, after finalize has returned.
- `runtime_config_test.go`: chain-backed runtime configuration wiring.
- `containers_test.go`: Docker network/container setup and restart helpers.
- `gateway_stack_test.go`: `startGatewayEnv`, the entry point every scenario starts its stand with, and the ledger readers the scenarios share.
- `gateway_*_test.go`: gateway scenarios grouped by subject.
- `testutil/`: HTTP clients, request helpers, assertions, and env defaults.

## Notes

E2E tests require `DEVSHARD_E2E=1`. The Compose runner sets this automatically.

The protocol deadlines a nonce is judged against are the stand's to shorten, on the gateway as well as on the hosts: `DEVSHARD_E2E_REFUSAL_TIMEOUT_SECONDS` and `DEVSHARD_E2E_EXECUTION_TIMEOUT_SECONDS` reach the gateway's own session through `gatewayEnvOverrides`, alongside `DEVSHARD_E2E=1`. Without them the chain's half-hour execution deadline stands, and no scenario that ends in an applied timeout can run.

Each test uses a unique Docker network name so stale networks from interrupted runs do not break the next run. If Docker state still gets messy, prune stopped containers/networks with Docker's standard cleanup tools before rerunning.

## Stand behaviour

- The mock dapi follows mock-chain blocks over CometBFT and feeds them to the gateway's header-time map, so chain changes reach the gateway the way production delivers them; epoch tests drive a real transition rather than patching a field.
- The stand opens `DEVSHARD_ALLOW_PRIVATE_ADDRESSES` because hosts are Docker names; production keeps the dial-time SSRF guard. The chat gate's requirement for a seeded tip is off, since the stand has no catalog or oracle; the heartbeat cadence stays on.
- Host session settings must match `mock-chain-config.yaml`, or gateway and hosts disagree. Chain params are patched before an escrow is opened, because a session takes its deadlines at open.
- Restarting the gateway reassigns published ports. Its `/tmp` storage survives a restart only in a scenario that gives it a named volume (`gatewayVolumeName`); otherwise it is a tmpfs and comes back empty. Waits poll `/metrics`.
- The nonce ledger is the only account of where money went: one client request can spend several nonces and some nonces belong to no request, so assertions wait for the ledger to classify the nonces they judge. The state-divergence check matches the text of `ErrPostStateRootMismatch` (`state/diagnostic.go`), so a stubbed host error reproduces it verbatim.
- Scenarios that wait out a protocol deadline take minutes and stay out of the default suite. Finalization retries on 409 (work in flight) and on a 503 whose body says `inference completion pending`.
- A scenario that positions a request on a chosen slot must turn the warm-up probe off, or the probe can take the nonce it set up.
