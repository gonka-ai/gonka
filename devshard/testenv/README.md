# devshard testenv

Local Docker stack for integration testing: **mock-chain**, **mock-dapi**, **mock-openai**, **versiond × N** (supervising **devshardd**), **versiond-router**, and the **gateway** (`devshard/cmd/gateway`).

Config-driven via `config/config.yaml` and `cmd/gencompose`.

## Documentation

- **Stack behavior scenarios:** [`docs/scenarios.md`](docs/scenarios.md)
- **gRPC transport plan (G1–G4):** [`docs/chain-transport-consolidation.md`](docs/chain-transport-consolidation.md)
- **Phase 12 index:** [`docs/phase12-followup.md`](docs/phase12-followup.md)
- **Operator runbook:** [`../docs/testenv-v2.md`](../docs/testenv-v2.md)
- **Design plan:** [`docs/testenv-v2-plan.md`](docs/testenv-v2-plan.md)
- **Load testing:** [`loadtest/README.md`](loadtest/README.md). Run `make loadtest SCENARIO=normal-load` from this directory.

## Development

Go packages under `devshard/testenv/` — what each one is for:

| Package | Purpose |
|---------|---------|
| **`config/`** | Schema for `config.yaml`: hosts, escrows, mock service ports, versiond mode, network CIDR. `Load` / `Validate` / `ApplyDefaults` / `Save`; chain-seed fields feed mock-chain. |
| **`cmd/gencompose`** | Reads config, generates keys, syncs chain seed, materializes keyrings, writes `docker-compose.yml` + `.env`. Single entry point for `make gen-compose`. |
| **`cmd/mockchain`** | Container entrypoint: loads config into an in-memory chain store and serves **gRPC**, **CometBFT RPC**, and **admin** HTTP from `mockchain/`. |
| **`cmd/mockdapi`** | Container entrypoint: gRPC NodeManager (`GetRuntimeConfig`, `AcquireMLNode`) + HTTP chainoracle (`/versions`, blocks SSE) + testenv fault proxy. |
| **`cmd/mockopenai`** | Container entrypoint: OpenAI-compatible `POST /v1/chat/completions` (JSON + SSE) with deterministic replies and fault knobs. |
| **`mockchain/`** | Fake Cosmos chain library: escrow/participant store, gRPC query/tx server, RPC events, seed loader, `/testenv` admin mutations. |
| **`mockdapi/`** | Fake dapi library: polls mock-chain for params, serves long-poll runtime config, hands out mock-openai URL as ML node, mounts `gatewayphase` stubs. |
| **`mockopenai/`** | Fake ML node library: minimal OpenAI HTTP API used by production `devshardd` after `AcquireMLNode`. |
| **`gatewayphase/`** | Tiny HTTP stubs for the gateway’s **chain epoch phase** reads: `/v1/epochs/latest` and `/v1/epochs/current/participants`. Mounted on mock-dapi; not a mock gateway. |
| **`keymaterial/`** | Builds deterministic Cosmos **file keyrings** from config host keys so devshardd can sign txs in containers (`KEYRING_DIR`, `KEY_NAME`). |
| **`citest/`** | Go integration tests: compose validation, gateway wiring, full-stack behavior tests (`make citest-stack`), block-change feed (`make citest-block-feed`), Phase 9 adversarial A1–A5 (`make citest-adversarial`, `-tags=testenvci`), and optional gateway chat smoke (`TESTENV_GATEWAY_SMOKE=1`). |

Production binaries (`devshardd`, `gateway`, `versiond`) are **not** reimplemented here — testenv only fakes their external dependencies (chain, dapi, ML) and wires them in Compose.

## Version naming

| Concept | Value | Where used |
|---------|-------|------------|
| **Protocol version** (approved slot name) | `v2` | `DEVSHARD_VERSION`, `VERSIOND_FORCE`, mock-dapi `/versions`, `versiond.version_name` |
| **Binary log version** (log prefix / build id) | `0.2.13-v2-r2` | `DEVSHARD_BINARY_VERSION`, devshardd log lines |

Build devshardd with **both** flags so versiond’s protocol check and log prefix match.

## Prerequisites

- Docker and Docker Compose v2
- Go 1.24+ (for tests and `gencompose`)
- Repo root: build **devshardd** with protocol **`v2`** (what mock-dapi `/versions` advertises)

## CPU usage challenge profile

From `devshard/testenv`, run `make citest-usage-challenge` with Docker Compose v2, Go 1.25.9 or later and GNU `timeout`. The target builds the `devshard_testenv` child for `v7` with binary version `0.2.18-v7-usage-citest`. Four hosts represent three participants. Each participant uses its own PostgreSQL instance and replicas share only their participant's data. The public HTTP/2 proxy routes `state` and `verify-usage-challenge` with peer RPC enabled. The proxy stream idle timeout is 1200 seconds for these tests and defaults to 60 seconds in `make citest-peerrpc-overlay`.

Each scenario runs in a separate `testenvci` invocation with a 25-minute timeout and a shared 60-minute deadline. Set `USAGE_CHALLENGE_TESTS` to a space-separated subset of these names to select cases.

- `TestUsageChallenge` checks a refund, an honest paid control and forced payment during a check. `TestUsageChallengeSilentVerifiers` checks Attach without a child.
- `TestUsageChallengeCutStream` checks a cut transfer against an intact stored answer.
- `TestUsageChallengeSilentVerifiers` follows assigned windows and group retries through a paid settlement. The test removes a verifier after Start picks the executor because a routing filter before Start could consume an extra inference nonce. Each of the three group rounds can take a full RPC window. Retries target 15 and 30 seconds from the preceding round's start. If that target has passed, the schedule waits one drive interval.
- `TestUsageChallengeMLCloses` uses fixed test sampling keys to select one ML verifier and one CPU verifier. The sampled host earns validation credit by serving on a second escrow while the other verifier is waiting to retry. The second escrow rarely samples a validation, leaving the credit available for the disputed inference.
- `TestUsageChallengeEpochBodyRetained` reads retained evidence after an epoch change and checks the refund.
- `TestUsageChallengeEpochPayloadNotFound` checks a signed expiration result after two epoch changes. The test keeps `Attach` working because only a `GetPayload` response of `NotFound` can produce `PAYLOAD_EXPIRED`.

These integration cases wait for live child readiness, applied diffs, counters and settlement results under bounded deadlines. The services run outside the Go test clock. The settlement checks compare per-slot charges and invalidations against live records and the frozen prices, then reconcile the last observed balance with active nonce fees and the signed settlement. The mock chain records the transaction without executing production payouts.

### Mock controls and settlement evidence

- Mock-chain admin `POST /testenv/poc-challenge` takes `{"target":"<participant address>","generating":true}`. A successful update returns 204. Invalid input, a missing address or an unconfigured participant returns 400. A new store starts empty. Setting `generating` to false or omitting it leaves a decided record for that address. The gRPC `OpenPoCChallenges` response lists `challenges` sorted by target, each with `challenge.target`, the current `challenge.epoch_index` and `generating`. Replacing the seed clears these records.
- Mock OpenAI `POST /testenv/fault` accepts `{"empty_stream":true,"empty_stream_usage":true,"wide_empty_usage":true}` and returns `{"status":"ok"}` with HTTP 200. On an empty stream the first usage switch adds estimated prompt tokens and zero completion tokens to the stop chunk. The wide switch independently adds a final usage event with an unsigned prompt count above the signed 64-bit range. The executor can parse it as `uint64`, but it overflows the gateway's `int64` decoder. All three default to false. Omitted fields keep their values. Send false for each switch to reset it.
- Mock-chain admin `GET /testenv/txs?type=settle` returns `txs` in ledger order. Each decoded `settle` includes `settler`, `escrow_id`, `nonce`, `state_root`, `state_root_and_protocol_version`, `rest_hash`, `fees`, `host_stats`, `signature_slots` and `signatures`. Roots, hashes and signatures use hex. Each signature pairs `slot_id` with `signature`. Each stats row carries `slot_id`, `assigned`, `finished`, `validated`, `missed`, `invalid`, `cost`, `required_validations` and `completed_validations`. Start a fresh stack for a new ledger.

## Config

Skeleton: [`config/config.yaml`](config/config.yaml).

| Section | Purpose |
|---------|---------|
| `mock_chain`, `mock_dapi`, `mock_openai` | Mock services (ports, hosts) |
| `versiond` | Protocol `version_name` (`v2`), `binary_version`, `mode` (`single` \| `multi`), devshardd override path, keyring |
| `versiond_router` | Sticky HAProxy router (`:8080`) |
| `gateway` | Gateway listen port |
| `postgres` | Shared Postgres — **required** for `versiond.mode: multi`; **off** for `single` (file payload fallback) |
| `hosts` | One **versiond** + **devshardd** slot per entry (`id`, keys, IP) |
| `user` | Escrow owner / gateway private key (filled by gencompose) |
| `escrow`, `network` | Slot layout and docker bridge CIDR |

### Single vs multi versiond mode

`versiond.mode` controls host count and whether shared Postgres is required:

| Mode | Hosts | Postgres | Payload storage |
|------|-------|----------|-----------------|
| `single` | 1 (`versiond-0` only) | `enabled: false` | File fallback under `{data-dir}/payloads` |
| `multi` (default) | 3 (`versiond-0..2`) | `enabled: true` | Shared `devshard-postgres` |

Set in `config/config.yaml`:

```yaml
versiond:
  mode: single   # or multi
```

`gencompose` trims or pads the `hosts` list to match. **Multi versiond without
Postgres is rejected** at validate time. Compose also sets
`DEVSHARD_STORAGE_MODE=postgres` on versiond services so devshardd boots in
Postgres-only mode: boot fails if Postgres is down, and any local SQLite
sessions are batch-migrated into Postgres once at startup.

### Three versiond instances (multi mode)

The default skeleton defines **three** hosts (`versiond-0`, `versiond-1`, `versiond-2`).
`gencompose` emits one compose service per host and puts `versiond-0` and
`versiond-1` behind the `versiond-pool` network alias:

```text
VERSIOND_POOL_HOST="versiond-pool"     # on versiond-router
```

The router resolves that name to whichever pool members are running and
health-checks each address. `versiond-2` is a **solo** participant reached via
direct `inference_url` (`http://versiond-2:8080`), not the HA pool. Escrow slots round-robin
across the HA identity (`hosts[0]`) and solo hosts (`hosts[2+]`). Solo uses **sqlite**
storage so it does not multi-write the HA pair’s shared Postgres diffs; the HA pair keeps
`DEVSHARD_STORAGE_MODE=postgres` (leases + sticky single-writer).

### Shared keyring

All versiond containers mount the **same** `./keyring/` directory at `/keyring`. `gencompose`
imports one Cosmos key per host (key name = host id). In **multi/HA** mode the HA pair
(`hosts[0]`, `hosts[1]`) sets `KEY_NAME` to the HA participant (`versiond-0`) — join-style
same-identity HA. Solo hosts (`hosts[2+]`) keep their own `KEY_NAME`. Escrow slots alternate
HA + solo so validations (and lease races) can run; a host never validates its own executions.
Passphrase is `versiond.keyring_password` in config (default `testenv1`).

To **recreate** the keyring after a failed or stale materialize:

```bash
make clean-keyring    # rm -rf ./keyring
make gen-compose      # rewrites keyring/, docker-compose.yml, .env
```

Do not run `gen-compose` in a half-written keyring state — delete `keyring/` first if
materialize failed or you changed `keyring_password`.

## Build

From **`devshard/testenv/`**:

```bash
# 1. Render config.yaml, .env, docker-compose.yml, and shared keyring/
make gen-compose

# 2. Build devshardd for Linux containers (requires Docker daemon)
make build-devshardd
```

`build-devshardd` runs at the repo root via Docker and produces `../../build/devshardd` (linux,
mounted into versiond). **Start Docker Desktop** before this step.

To only check version stamps on your Mac (no Docker):

```bash
make build-devshardd-local
../../build/devshardd --print-protocol-version   # v2
../../build/devshardd --print-binary-version     # 0.2.13-v2-r2
```

`build-devshardd-local` builds a **host** binary — use `build-devshardd` for the compose stack.

`build-devshardd` equivalent at repo root:

```bash
make devshardd-build DEVSHARD_VERSION=v2 DEVSHARD_BINARY_VERSION=0.2.13-v2-r2
```

## Start the stack

From **`devshard/testenv/`** (after `gen-compose` + `build-devshardd`):

```bash
docker compose config          # validate rendering
docker compose build           # first time or after image changes
make up
make logs                      # follow all services
```

Quick checks:

```bash
curl -s http://localhost:9100/versions | jq .
curl -s http://localhost:8088/healthz
docker compose logs versiond-0 --tail=40
```

Stop: `make down` (or `make clean` to remove volumes).

### Dev overlay (live reload)

For mock-chain / mock-dapi / mock-openai hacking without image rebuilds:

```bash
make gen-compose && make dev-build && make dev-up
```

See [DEVELOPMENT-MODE.md](DEVELOPMENT-MODE.md) and [`vscode-launch.json`](vscode-launch.json).

## Manual Phase 6 validation

1. **Generate + build** (above).
2. **Start:** `make up` → `docker compose ps` — all services `running`.
3. **Mocks:** `curl -sf http://localhost:8088/healthz`; `curl -sf http://localhost:9100/versions | jq .` — name **`v2`**.
4. **versiond child** (each host):

   ```bash
   docker compose logs versiond-0 2>&1 | grep -E 'override binary|starting child|devshardd starting|child exited|protocol mismatch|keyring'
   ```

   **Pass:** `using override binary` … `v2`; `starting child` … `version=v2`; `devshardd starting` … `protocol_version=v2` … `binary_log_version=0.2.13-v2-r2`; `chain node` … `mock-chain`.

   **Fail:** `protocol mismatch`, `keyring:` errors, `child exited` (rebuild with correct versions / arch).

5. **Router:** `docker compose logs versiond-router --tail=20` — upstreams `versiond-0:8080` … `versiond-2:8080`.

## Tests

```bash
cd devshard
go test ./testenv/cmd/gencompose/... ./testenv/citest/... ./testenv/keymaterial/... ./testenv/gatewayphase/... -count=1
go test ./testenv/... -count=1
```

### Stack citest (Docker)

The stack suite covers smoke, routing, runtime updates, gateway behavior,
versiond lifecycle, storage migration, validation leases, rolling updates, and
router-observed host evacuation. The evacuation scenario verifies SSE
continuity, graceful exit, survivor recovery and readiness-gated rejoin.
Tests use behavior-oriented names and isolated stacks on dedicated subnets with
Docker-assigned localhost ports, so they can run while a dev `make up` stack is
active.

```bash
cd devshard/testenv
make build-devshardd
make citest-stack                  # all core stack behavior tests
make citest-validation-lease-race # validation lease race only
make citest-block-feed            # block-change feed (rebuilds devshardd)
make citest-versiond-rolling-update
make citest-versiond-host-evacuation
# or: ./scripts/run-stack-citest.sh
```

Peer-RPC Phase 6 keeps **this** gateway and `devshardd` and swaps only
`versiond` / `versiond-router`. Previous participant images (HTTP/1.1) come from
branch `devshard-0.2.15-v5`. **Existing `citest-*` stay without `proxy`.**

```bash
make build-baseline-infra
make citest-stack \
  TESTENV_VERSIOND_IMAGE=devshard-versiond:0.2.15-v5 \
  TESTENV_VERSIOND_ROUTER_IMAGE=devshard-versiond-router:0.2.15-v5
```

Join-parity (HTTP/2, native gRPC, hop rate limits) is a later **proxy overlay** and
`citest-peerrpc-parity`. Checklist:
[`../docs/grpc-transport-phase6-plan.md`](../docs/grpc-transport-phase6-plan.md).

`TestRouterStickiness` checks that repeated requests to
`/<version>/sessions/<id>/…` land on the same versiond upstream.

`TestParamsLongPoll` updates mock-dapi params while `GetRuntimeConfig` is blocked
and requires the poll to wake with the new values.

`TestEpochSwitch` advances the mock-chain epoch and requires runtime config to
report the higher epoch.

`TestGatewayChat` exercises non-streaming and SSE chat through the full stack.

`TestVersiondStickySessionFailover` stops one versiond and requires affected
sessions to fail over on the first upstream connection failure.

`TestValidationLeaseRace*` exercises lease exclusivity across a same-key HA pair
and a solo executor. `TestVersiondRollingUpdate*` separately checks same-version
sha replacement with Postgres overlap and the hybrid stop-then-start fallback.

`TestVersiondHostEvacuation` stops one versiond while an SSE response is active,
requires HAProxy to withdraw it before listener shutdown, verifies survivor
recovery through shared Postgres, and admits the host again only after it
converges.

**Phase 9 adversarial** (`make citest-adversarial`): A1 lost first SSE chunk, A2 ML 503, A3 stale escrow on chain gRPC, A4 bad warm-key grantees, A5 streamed HTTP 200 SSE error envelope accounted as `MsgErrorMiss` (companion to A2; 3-host stack). Fault hooks: `mock-openai` `/testenv/fault`, mock-chain `/testenv/escrow` + `/testenv/grantees` (via mock-dapi).

### Public-proxy overlay (optional)

Adds a `proxy` service on in-network **`proxy:8080`**, a one-port stand-in for join's `proxy-router`. Peer RPC (HTTP/2 preface) and JSON share that port, as they share join's `:80`/`:443`: the preface is handed to an HAProxy frontend with the production path zones, which dials `versiond-router:8081` with `proto h2` as join's proxy-router does; everything else passes through to `versiond-router:8080`. With `TESTENV_PROXY_OVERLAY=1`, gencompose makes `http://proxy:8080` the pooled InferenceUrl, so the gateway and the hosts dial the proxy. Default `make up` / `make citest-stack` / `make citest-images` **do not** start `proxy`.

```bash
cd devshard/testenv
TESTENV_PROXY_OVERLAY=1 make gen-compose
docker compose -f docker-compose.yml -f docker-compose.proxy.yml up -d
```

There is no dial override: a peer tries prior-knowledge HTTP/2 on its peer's InferenceUrl and drops to Connect over HTTP/1.1 on the same port when that origin does not answer it (`DEVSHARD_RPC_H2_UPGRADE=false` forces HTTP/1.1). `TestPeerRPCOverlayHop` covers both: the HTTP/2 hop, then the same stack with the proxy resetting the preface (`harness.RejectProxyH2`).

### Phase 10 / T2 observability overlay (optional)

Default profile is **`tempo-alloy`**: Alloy receives OTLP + docker logs; Tempo stores traces; Loki/Prometheus/Grafana stay shared.
Legacy **`jaeger-promtail`** remains available for C7 regression.

Host ports (offset from join defaults): Grafana **13000**, Loki **13101**, Prometheus **19099**, Tempo **13200**, Alloy UI **12345**, Jaeger UI **11686** (legacy profile only).

**Profiles** (`TESTENV_OBS_PROFILE` / `OBS_PROFILE` for Make):

| Profile | OTLP endpoint | Trace store | Logs → Loki |
|---------|---------------|-------------|-------------|
| `tempo-alloy` (default) | `http://alloy:4317` | Tempo | Alloy |
| `jaeger-promtail` | `http://jaeger:4317` | Jaeger | Promtail |
| `tempo-promtail` | `http://tempo:4317` | Tempo | Promtail |
| `jaeger-alloy` | `http://alloy:4317` | Jaeger | Alloy |

Roadmap: [docs/observability-plan.md](docs/observability-plan.md) · forensics: [../docs/gateway-tracing.md](../docs/gateway-tracing.md)

**Manual (after `gen-compose` + `build-devshardd`):**

```bash
cd devshard/testenv
make obs-up                              # default tempo-alloy
# OBS_PROFILE=jaeger-promtail make obs-up  # legacy
```

Send traffic, then explore:

| UI | URL | What to look for |
|----|-----|------------------|
| Tempo | http://127.0.0.1:13200/ | Ready; Grafana Explore → Tempo datasource |
| Alloy | http://127.0.0.1:12345/ | Pipeline UI (OTLP + docker logs) |
| Grafana | http://127.0.0.1:13000/ (admin/admin1) | Explore → Tempo / Loki `{compose_service=~"versiond.*"}` |
| Prometheus | http://127.0.0.1:19099/targets | Jobs `devshardd`, `gateway`; Tempo span metrics remote_write |
| Jaeger | http://127.0.0.1:11686/jaeger/ | Legacy profile only |

Quick probe after gateway chat (tempo-alloy):

```bash
curl -sf http://127.0.0.1:13200/ready
curl -sG 'http://127.0.0.1:13200/api/search' --data-urlencode 'tags=service.name=devshardd' | jq .
curl -sG 'http://127.0.0.1:13101/loki/api/v1/query_range' \
  --data-urlencode 'query={compose_service=~"versiond.*"} |~ "devshard request terminal"' \
  --data-urlencode 'limit=5' | jq '.data.result | length'
curl -sf http://127.0.0.1:18080/v2/metrics | grep devshardd_request_duration_seconds | head
```

**Automated citest** (O1 + TraceLogCorrelation on tempo-alloy, plus jaeger-promtail C7)
uses a **copy** of this overlay in the stack workdir:
bind-mounted empty `./data/{jaeger,loki,…}` (not the named `testenv_*_data`
volumes), random host ports (discovered with `docker compose port`), Promtail
kept to this compose project, Loki queried with `{compose_project=…}`, and
histogram samples scraped **inside each versiond host** (`wget /{version}/metrics`).
Sticky `GET {router}/{version}/metrics` can land on the idle replica and omit
`HistogramVec` names until the first Observe.

```bash
make citest-observability
# or: TESTENV_CITEST=1 go test -tags=testenvci ./citest/ \
#   -run 'TestObservabilitySmoke|TestTraceLogCorrelation|TestJaegerPromtailRegression' -v
```

Compose images are reused by default (Makefile runs `citest-images` first). For local gateway-image iteration without a separate `make citest-images`, set `TESTENV_CITEST_BUILD=1` so `docker compose up` passes `--build`.

Debugging tips:

- Set `TESTENV_CITEST_KEEP_STACK=1` to keep the generated compose stack/workdir after the test, and `TESTENV_CITEST_DUMP_LOGS=1` to dump compose logs during test cleanup.
- When running Go tests from a Docker-based runner, set `TESTENV_HOST_ADDR=host.docker.internal` so probes from inside the runner can reach host-published compose ports.
- On Docker Desktop for macOS, mount this repository into the runner at the same absolute host path. Synthetic paths such as `/work` can make generated bind mounts fail because the host daemon does not have that path shared.

Stop overlay: `make obs-down`.

Requires rebuilding **devshardd** after pulling observability init changes (`make build-devshardd`). Gateway changes need a runtime image rebuild (`make citest-images` or `TESTENV_CITEST_BUILD=1`).

### Phase 7 gateway smoke (Docker)

Full path: `gateway` → `versiond-router` → `devshardd` → `mock-openai`.

```bash
cd devshard/testenv
make gen-compose && make build-devshardd
TESTENV_GATEWAY_SMOKE=1 go test ./citest/ -run TestGatewaySingleHostSmoke -count=1 -v
```

Quick gateway checks after `make up`:

```bash
curl -s http://localhost:8081/v1/status | jq .
curl -s http://localhost:8081/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"test-model","messages":[{"role":"user","content":"hello"}],"max_tokens":32}' | jq .
```

OpenAI path: `POST /v1/chat/completions` → gateway → versiond-router (sticky) → devshardd → mock-openai.

## Generated artifacts

`make gen-compose` writes (gitignored under `testenv/`):

| Path | Contents |
|------|----------|
| `config.yaml` | Filled keys + synced mock-chain seed |
| `.env` | `TESTENV_USER_PRIVATE_KEY`, `TESTENV_KEYRING_PASSWORD`, `TESTENV_CHAIN_ID` |
| `docker-compose.yml` | Full stack |
| `keyring/` | Shared Cosmos file keyring (all hosts) |

## Wire summary

| Service | Ports | Notes |
|---------|-------|-------|
| mock-chain | 9090 gRPC, 26657 RPC, 9191 admin | Chain seed from `config.yaml` |
| mock-dapi | 9400 gRPC, 9100 HTTP | `GetRuntimeConfig`, blocks SSE, `/versions` |
| mock-openai | 8088 | OpenAI-compatible ML stub |
| versiond-0..2 | 8080 (internal) | `VERSIOND_ORACLE_URL` → mock-dapi |
| versiond-router | 8080 | Sticky route to versiond by escrow/session |
| gateway | 8081 | Gateway: chain over gRPC, public API stubs, chat via router |

## Troubleshooting

| Symptom | Check |
|---------|--------|
| `devshardd-build` / docker.sock error | Start Docker Desktop, then `make build-devshardd` |
| `exec format error` on `../../build/devshardd` | Stale wrong-arch binary; rebuild with Docker (`make build-devshardd`) |
| versiond skips forced version | Linux `build/devshardd` exists; `--print-protocol-version` = `v2` inside container |
| Protocol mismatch in versiond logs | Rebuild: `DEVSHARD_VERSION=v2 DEVSHARD_BINARY_VERSION=0.2.13-v2-r2` |
| devshardd keyring error | Re-run `make gen-compose`; shared `./keyring/keyhash` exists |
| compose config fails | `make test-compose` |
