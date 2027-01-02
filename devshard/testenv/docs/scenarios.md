# Stack citest scenarios

Most Go integration tests boot a real Docker Compose stack with mock-chain,
mock-dapi, mock-openai, two versionds, versiond-router, gateway, and Postgres.
The unjoined-router scenario uses two separate Compose projects.

**Design history:** [`testenv-v2-plan.md`](./testenv-v2-plan.md) (planning doc; scenarios below are what shipped).

## Stack under test

| Service | Role in tests |
|---------|----------------|
| **mock-chain** | Cosmos gRPC `:9090`, CometBFT RPC `:26657`, admin `/testenv/*` |
| **mock-dapi** | NodeManager gRPC (`GetRuntimeConfig` long-poll), chainoracle HTTP, fault proxy |
| **mock-openai** | OpenAI-compatible ML upstream for devshardd after `AcquireMLNode` |
| **versiond-0 / versiond-1** | Supervise linux **devshardd** child (protocol `v2`); both load the **same** `KEY_NAME` (HA participant `hosts[0]`) |
| **versiond-router** | Sticky HAProxy (consistent hash on session id, per-version health-checked pools) |
| **gateway** | Gateway (`/v1/chat/completions`, `/v1/status`) |
| **devshard-postgres** | Shared payload store (required for 2× versiond) |

Citest uses an **isolated config** (subnet `172.31.0.0/24`) and lets Docker assign
localhost host ports for router, gateway, and mock services. The harness discovers the
actual ports with `docker compose port`, so tests can run while a dev `make up` stack is
active on default ports.

Harness: `citest/harness/` — temp workdir, `gencompose`, `docker compose up --wait`,
HTTP/gRPC helpers, log dump on failure.

## How to run

**Prerequisites:** Docker, Go 1.24+, linux **devshardd** binary for containers.

```bash
cd devshard/testenv
make build-devshardd
make citest-stack                 # all core stack behavior tests
make citest-unjoined-router-fleet # two routers, explicit endpoints, separate networks
make citest-validation-lease-race # validation lease race only
make citest-payload-withholding   # executor payload withholding (500 → invalidate)
make citest-versiond-rolling-update
make citest-versiond-host-evacuation
make citest-versiond-warm-cutover  # v5 warm-cutover boot + overlap swap
make citest-escrow-longpoll       # escrow long-poll warm (rebuilds devshardd)
make citest-block-feed            # block-change feed (rebuilds devshardd)
make citest-ml-nodes              # multi mock-openai pool + per-node fault
make citest-adversarial           # Phase 9 A1–A5 (A5 is 3-host)
make citest-host-ping             # gateway host-ping e2e (rebuilds devshardd)
make citest-height-sync           # height-sync cadence + host-claim overlays (rebuilds devshardd)
```

Or run a single scenario:

```bash
TESTENV_CITEST=1 go test -tags=testenvci ./citest/ -run TestParamsLongPoll -v -timeout 30m
```

| Variable / tag | Purpose |
|----------------|---------|
| `TESTENV_CITEST=1` | Opt-in gate (`harness.SkipUnlessEnv`) |
| `-tags=testenvci` | Build tag on full-stack citests |
| `make citest-stack` | Builds mock images and runs all core stack behavior tests |

Wrapper script: [`scripts/run-stack-citest.sh`](../scripts/run-stack-citest.sh).

No-proxy grid, pinned baseline versiond versus this tree, JSON and Connect HTTP/1.1:
[`scripts/run-noproxy-baseline-current-citest-grid.sh`](../scripts/run-noproxy-baseline-current-citest-grid.sh).
See [No-proxy baseline versus current](#no-proxy-baseline-versus-current).

CI: `workflow_dispatch` with `integration: true`, or PR comment `/run-testenv`
(OWNER/MEMBER). The `devshard testenv` workflow discovers the runnable suites via
`make -C devshard/testenv list-citest-targets` and fans them out into a GitHub
Actions matrix — **one runner per suite, in parallel**. New `citest-*` suites are
picked up automatically (no workflow edit). For a local sequential subset, use
`make -C devshard ci-testenv-integration`.

## Scenario index

| Scenario | What we validate | Test |
|----------|------------------|------|
| **Stack smoke** | Full stack boots; all boundaries healthy | `TestStackSmoke` |
| **Router stickiness** | Same session → same versiond upstream | `TestRouterStickiness` |
| **Unjoined router fleet** | Two routers on a separate network agree on explicit versiond endpoints and failover | `TestUnjoinedRouterFleet` |
| **Params long-poll** | Governance patch wakes `GetRuntimeConfig` | `TestParamsLongPoll` |
| **Epoch switch** | Epoch advance fast-forwards chain + bumps epoch in long-poll | `TestEpochSwitch` |
| **Gateway chat** | gateway → router → devshardd → mock-openai (stream + non-stream) | `TestGatewayChat` |
| **Versiond failover** | Stop → first-502 failover to survivor | `TestVersiondStickySessionFailover` |
| **Versiond restart persistence** | Restart preserves the gateway session | `TestVersiondRestartSessionPersistence` |
| **HA stale standby catch-up** | Sticky primary advances PG, stop it; stale standby catch-up without `23505` | `TestHAStaleStandbyCatchupIdempotent` |
| **Legacy version pin** | Non-HA path → `VERSIOND_LEGACY_HOST`; HA path remains multi-upstream | `TestLegacyVersionPinnedToSingleHost` |
| **SQLite to Postgres HA migration** | SQLite single-host, multi-host rejection, migration, HA recovery | `TestSQLiteToPostgresHAMigration` |
| **Validation lease race** | Same-key HA lease exclusivity, pending stretch, graceful-stop re-acquire | `TestValidationLeaseRaceCore`, `…PendingStretch`, `…StaleReclaim` |
| **Payload withholding** | Executor `GET /payloads` 500 → Challenged/Invalidated; D7 off releases the lease | `TestPayloadWithholding_AllCallers500_Invalidates`, `…SelectiveValidator_Challenges`, `…D7Off_LeaseReleasedAndReacquired` |
| **Versiond rolling update** | Postgres blue/green drain and hybrid fallback | `TestVersiondRollingUpdateSameVersionSHA`, `…HybridFallback` |
| **Versiond warm cutover** | v5 boot serves while recovery drains; overlap swap waits for `recovery_complete` then publishes | `TestVersiondWarmCutoverBoot`, `TestVersiondWarmCutoverOverlapWaitsThenServes` |
| **Versiond host evacuation** | Router withdrawal, SSE completion, survivor recovery and readiness-gated rejoin | `TestVersiondHostEvacuation` |
| **Escrow long-poll warm** | DAPI escrow-created host event → devshardd `escrow_cache` prefetch → first inference binds from cache with the live escrow query faulted | `TestEscrowLongPollWarmWithoutInferenceNode` |
| **Block feed, live** | mock-dapi `BLOCK` reaches the gateway map and both versiond hosts | `TestBlockFeed_LiveHeights` |
| **Block feed, catch-up** | A restarted gateway sends `after_height` once and reaches the tip | `TestBlockFeed_CatchupAfterRestart` |
| **Block feed, stall** | `Unavailable` fills the next height from Comet; the following height comes from dapi again | `TestBlockFeed_StallUsesComet` |
| **Block feed, reset** | A new mock generation causes one `needs_reset` | `TestBlockFeed_ResetOnce` |
| **Block feed, warm key** | A grant and a revoke from mock-dapi apply on the gateway and on devshardd | `TestBlockFeed_WarmKeyFromDapi` |
| **Block feed, bad header** | The gateway drops a `BLOCK` whose header does not hash to `hash`; devshardd stores it | `TestBlockFeed_GatewayDropsBadHeader` |
| **ML node pool** | N mock-openai instances behind mock-dapi `AcquireMLNode`; a fault on one node leaves the others healthy | `TestMLNodePool_PerNodeFault` |
| **Host ping** | Gateway host-ping target set + metrics (unused → chat → ping tier → deactivate); kill switch; probe outage does not quarantine | `TestHostPing`, `TestHostPingKillSwitch` |
| **Height-sync cadence** | Two chats seed `F` (§10.3.1), then quiet `Interval` → `heartbeat_opened`; one host stopped | `TestContainerE2E_HeightSync_QuietEscrowHeartbeat`, `…OneHostStopped` |
| **Height-sync host claims** | Solo oracle overlay: lag / future `\|Δ\|>D` / fabricated `H+1`; chat 200; detection logs + spread | `TestContainerE2E_HeightSync_HostLowerHeightAutoAligns`, `…HostFutureHeightBeyondD`, `…HostFabricatedHashInsideD` |
| **Baseline smoke** | Pinned 0.2.15-v5 versiond/router, this child, RPC off, no proxy | `TestBaselineSmoke` |
| **Peer RPC chat** | Gateway chat over Connect HTTP/1.1; child counts Attach and Chat | `TestPeerRPCChat` |
| **Peer RPC HA session** | Two escrows hashed to different children both seed and chat; one stateless token admits on both | `TestPeerRPCHASessionSpread` |
| **Mixed fleet** | versiond-0 on 0.2.15-v5, versiond-1 and router on this tree, RPC on, both `:8080` HTTP/1.1 | `TestMixedFleetNoProxy` |

Source files under `devshard/testenv/citest/` use the same behavior-oriented
names. Versiond failover and restart persistence intentionally remain separate
test files because they exercise different lifecycle contracts.

### Phase 9 adversarial scenarios

| ID | Name | What we validate | Test | Status |
|----|------|------------------|------|--------|
| **A1** | Lost first SSE chunk | `mock-openai` `drop_first_chunk` → gateway stream still completes; assembled text missing first rune | `TestA1_LostFirstChunk` | ✅ |
| **A2** | ML upstream 5xx | `mock-openai` `http_status=503` → gateway chat HTTP ≥400 | `TestA2_MLUpstream5xx` | ✅ |
| **A3** | Stale escrow | `POST /testenv/escrow` settle → mock-chain gRPC reports `settled=true` | `TestA3_StaleEscrow` | ✅ |
| **A4** | Bad warm-key | `POST /testenv/grantees` revoke → warm grantee absent from `GranteesByMessageType` | `TestA4_BadWarmKey` | ✅ |
| **A5** | Error-finish miss | HTTP 200 SSE error envelope → `MsgErrorMiss`: client `hostApplicationError`, executor `Missed++`, no validation job, full client refund, `HostStats.Cost` unchanged | `TestA5_ErrorFinishMiss` | ✅ |

A1–A4 boot the standard 2× versiond stack. A5 boots a **3-host** stack so two
non-executor verifiers can exceed `VoteThreshold` (step 10 of
[`error-finish-miss-protocol-plan.md`](../docs/error-finish-miss-protocol-plan.md)).

Run: `make citest-adversarial` from `devshard/testenv/`.

### Phase 12 transport scenarios (gRPC-only gateway)

Full plan: [`chain-transport-consolidation.md`](./chain-transport-consolidation.md).

| ID | Name | What we validate | Test | Status |
|----|------|------------------|------|--------|
| **G1** | gRPC escrow create | An escrow is created via `common/chain/tx` + mock-chain gRPC; escrow visible on gRPC `DevshardEscrow` query | `TestGatewayEscrowCreateGRPC` | ✅ |
| **G2** | gRPC escrow read | Gateway reads escrow fields via gRPC bridge (no `RESTBridge` / LCD) | `TestGatewayEscrowReadGRPC` | ✅ |
| **G3** | Chat without LCD | Gateway chat with compose omitting `DEVSHARD_CHAIN_REST` and `DEVSHARD_TX_QUERY_REST` | `TestGatewayChatGRPCOnly` | ✅ |

Run: `make citest-grpc-transport` from `devshard/testenv/`.

### No-proxy baseline versus current

Peer RPC on the default compose. No `proxy` overlay; `DEVSHARD_RPC_H2_UPGRADE=false`
keeps every cell on Connect over HTTP/1.1. HTTP/2 and native gRPC are not in
this grid. Checklist:
[`grpc-transport-phase6-plan.md`](../../docs/grpc-transport-phase6-plan.md) §8.2.

| Column | versiond + router | Client |
|--------|-------------------|--------|
| **B1 JSON** | `devshard-versiond:0.2.15-v5` and `devshard-versiond-router:0.2.15-v5` | JSON ops GETs (Connect stays mounted) |
| **B1+RPC** | same pin | Connect HTTP/1.1 on `versiond-router:8080` |
| **N0 JSON** | this tree (`:latest`) | JSON |

Peer RPC on this tree’s versiond and router is HTTP/2 by default, on
`versiond-router:8080` directly or through the proxy overlay (plan §8.4).
This grid forces HTTP/1.1 and so does not run that dial.

RPC-on cells set:

```text
DEVSHARD_RPC_ENDPOINTS=signatures,mempool,diffs,gossip,repair,height-sync,verify-timeout,verify-error-miss,challenge-receipt,payload,chat
```

| Scenario | What we validate | Test | Run |
|----------|------------------|------|-----|
| **Baseline smoke** | Old hop + this child boots; router `/healthz`; gateway chat; record `GET /devshard/stats/rpc` | `TestBaselineSmoke` | `make citest-baseline-smoke` |
| **Peer RPC chat** | Non-stream and SSE chat; child `Attach` and `Chat` counters | `TestPeerRPCChat` | `make citest-peerrpc-chat` |
| **Peer RPC HA session** | Height seed and chat on two escrows that hash to different children. Every child checks the same HMAC token with its derived key | `TestPeerRPCHASessionSpread` | `make citest-peerrpc-ha-session` |
| **HAProxy idle h2** | On `haproxy-rpc.cfg`, PING alone does not hold an idle h2 connection past `timeout http-keep-alive`; the client redials. An open Watch-style stream holds the one TCP | `TestProxyHAProxy_H2IdleConnection` | `make citest-proxy-h2-idle` |
| **Mixed fleet** | versiond-0 pinned to 0.2.15-v5, versiond-1 and the router this tree; Chat+Attach; both images' `/{version}/healthz` | `TestMixedFleetNoProxy` | `make citest-mixed-fleet` |

Height-sync and payload withholding use `citest-height-sync` and
`citest-payload-withholding`. B1+RPC turns peer RPC on for those targets.

The three columns over the existing `citest-*` suites, plus chat and the HA
session on B1+RPC, are one sequential run:

```bash
cd devshard/testenv
./scripts/run-noproxy-baseline-current-citest-grid.sh
```

Each cell is one line in
[`grpc-transport-phase6-8.2-results.txt`](../../docs/grpc-transport-phase6-8.2-results.txt)
(`B1-JSON citest-stack PASS`). A `PASS` or `EXPECTED-FAIL` line is skipped on
the next run. A `FAIL` line is retried. `citest-baseline-smoke` and `citest-mixed-fleet` are separate
targets; they are not inside the grid script.

### Proxy overlay hop (§8.3)

Peer RPC on this tree’s versiond and router, through `proxy:8080`, the same
port that carries JSON and healthz. The second half of the test makes the
proxy reset the HTTP/2 preface and requires the same peers to continue over
Connect on HTTP/1.1 through that port.

```bash
cd devshard/testenv
./scripts/run-peerrpc-overlay-citest.sh
```

`TestPeerRPCOverlayHop` (`make citest-peerrpc-overlay`).

### Peer RPC parity (§8.4)

Same chat and the same `GetSignatures` / `GetDiffs` read on one overlay stack.
The gateway is the chat client: JSON on `:8080`, Connect over HTTP/2, then native gRPC.
Unary reads use the escrow user key against the published router and `proxy` ports.

```bash
cd devshard/testenv
./scripts/run-peerrpc-parity-citest.sh
```

`TestPeerRPCParity` (`make citest-peerrpc-parity`).

### Peer RPC rate limits (§9)

R1–R2 on the 0.2.15-v5 pin (Connect over HTTP/1.1, no proxy). R3–R7 on the
current-image overlay, with the child budget and proxy zones lowered in that
stack only. R8 checks both stacks at the default ceilings.

```bash
cd devshard/testenv
./scripts/run-peerrpc-limits-citest.sh
```

`TestPeerRPCLimitsNoProxy` and `TestPeerRPCLimitsOverlay` (`make citest-peerrpc-limits`).

### HTTP/2 suite rerun (§9.1)

The §8.2 suite list on this tree’s versiond and versiond-router, with
`TESTENV_PROXY_OVERLAY=1` and Connect over HTTP/2 on `proxy:8080`, the
pooled InferenceUrl. Rate limits stay at the defaults. A solo participant
(`http://versiond-N:8080`) keeps dialing that host directly, on h2c. The
0.2.15-v5 pin and native gRPC are not in this grid.

```bash
cd devshard/testenv
./scripts/run-h2-overlay-citest-grid.sh
```

Each cell is one line in
[`grpc-transport-phase6-9.1-results.txt`](../../docs/grpc-transport-phase6-9.1-results.txt)
(`H2 citest-stack PASS`). A `PASS` line is skipped on the next run. A `FAIL`
line is retried.

---

## Stack smoke

**What we test:** The generated multi-versiond compose comes up cleanly and every
service boundary responds.

**How:**

1. `harness.BootStack` — writes 2-host citest config, runs `gencompose`, `docker compose up --wait`.
2. `harness.WaitStackHealthy` — polls:
   - mock-chain RPC `/health`
   - mock-dapi `/healthz` and `/v1/epochs/latest`
   - versiond-router `/healthz`
   - gateway `/v1/status`
3. `stack.RequireServicesRunning` — `docker compose ps` shows `mock-chain`, `mock-dapi`, `mock-openai`, `versiond-router`, `gateway`, `devshard-postgres`, `versiond-0`, `versiond-1` running.

**Pass criteria:** All health endpoints return 2xx; all listed containers running. Implies
devshardd children started under versiond (protocol `v2`, chain dial to mock-chain).

---

## Router stickiness

**What we test:** versiond-router **consistent-hash** pins a session id to one upstream
versiond across repeated requests, and at least two distinct upstreams are reachable.

**How:**

1. Boot the standard stack; wait for router `/healthz`.
2. Hit `/{version}/sessions/{sessionA}/healthz` **8 times**; read `X-Upstream-Addr` header
   (set by the router on every response).
3. Assert every retry returns the **same** upstream address.
4. Probe up to 64 other session ids until one lands on a **different** upstream.

**Pass criteria:** Stable upstream for session A; at least one session B routes elsewhere.
Validates deploy/join-style sticky routing before chat or long-poll scenarios depend on it.

---

## Unjoined router fleet

**What we test:** Two real versiond-routers use `VERSIOND_POOL_ENDPOINTS_FILE`
to reach the same PostgreSQL-backed versiond pair without sharing its Docker
network. This covers the missing cross-router routing check in
[issue #1733](https://github.com/gonka-ai/gonka/issues/1733).

**Topology:** Compose A contains two versionds, shared Postgres, and the three
mocks. Compose B contains two HAProxy routers from
[`docker-compose.unjoined-routers.yml`](../docker-compose.unjoined-routers.yml).
Both routers mount the same endpoint JSON. Each endpoint uses the Linux Docker
daemon's default bridge gateway address and a versiond's randomly published host
port. Neither router joins a network belonging to Compose A. The scenario uses
static version configuration and does not start a gateway, public proxy, or
the fleet CLI. It does not create sessions or run chat, height-sync, or host-ping
scenarios.

**How:**

1. Wait for both versionds' `/readyz` and `/<version>/healthz`.
2. Write the canonical `{id, host, port}` entries and start both routers. Verify
   their network attachments are disjoint from the versionds', their mounted
   endpoint files match, and `getent hosts versiond-pool` fails inside each router.
3. Wait for each router's `/healthz`, per-version `/readyz`, and both endpoints
   to be `UP` in its version backend.
4. Find two session IDs assigned to different versionds. For each session, send
   eight `/<version>/sessions/<session>/healthz` requests through each router.
   Require the exact same canonical `X-Upstream-Addr` on every request. These
   synthetic session paths currently return an upstream 404 because devshardd
   only registers `/healthz`; HTTP 200 is also accepted, but gateway failures and
   other status codes fail the test. Child readiness was checked separately.
5. Stop `versiond-0`. Within one shared 45-second window, both routers must send
   its session to `versiond-1`. Repeat the eight-request checks for both sessions:
   the moved session reaches the survivor, and the survivor's session stays there.

**Pass criteria:** Membership comes from the endpoint file, both routers agree
on the full upstream address, both versionds receive traffic before the stop,
and both routers converge on the survivor afterward. Failures dump both Compose
projects' logs.

Run `make build-devshardd` then `make citest-unjoined-router-fleet` on a Linux
Docker daemon. This is a separate auto-discovered CI matrix target and is not
included in `citest-stack`.

---

## Legacy version pinned to single host

**What we test:** versiond-router sends version prefixes listed in
`VERSIOND_NON_HA_VERSIONS` only to `VERSIOND_LEGACY_HOST` (`versiond_legacy`),
while other versions sticky-hash across the `versiond-pool` members (and get
`Devshard-Ha: true` for multi-host HA).

**How:**

1. Boot the standard stack with an empty static version floor. Wait until the
   governance catalog admits `VersionName` into a `versiond_dynamic_*` pool and
   verify that the pool reaches both versiond hosts.
2. Recreate only the router with `VersionName` in
   `VERSIOND_NON_HA_VERSIONS` and `versiond-0` as the legacy host.
3. Probe `/<VersionName>/sessions/<id>/healthz` for 16 distinct session ids. Assert every
   response has `X-Versiond-Backend: versiond_legacy` and the same
   `X-Upstream-Addr` mapped to `versiond-0`.
4. Stop the non-legacy versiond; repeat legacy probes — still pinned to
   `versiond-0`.

**Pass criteria:** governance admission creates a working multi-host dynamic
pool, then the explicit non-HA pin constrains that same route to one host.
See `devshard/docs/v5-deploy-test-plan.md` (v4 nginx dummy-`v1` probes in
`v4-deploy-test-plan.md` §1.6 do not apply to HAProxy).

---

## Dynamic catalog removal and readmission

**What we test:** the router and the real versiond supervisors interpret a
non-empty governance snapshot as the same desired set.

**How:**

1. Start both versiond hosts from the catalog and wait for the dynamic route.
2. Replace the catalog with a non-empty set that omits the running version;
   require both children to retire and the old path to return `503`.
3. Stop one host and re-add the version; require the surviving child to start,
   while the router still returns `503` behind its two-host activation reserve.
4. Start the second host and require the dynamic route to become available.

**Pass criteria:** removal reaches both control loops, and re-addition cannot
reuse the old route without satisfying admission again.

---

## SQLite → Devshard-Ha fail → Postgres migrate → HA

**What we test:** sqlite → Devshard-Ha 503 → postgres migrate → HA (v4
§1.7 intent; v5 pin/catalog procedure in
`devshard/docs/v5-deploy-test-plan.md`).

**How:**

1. Boot 2×versiond + Postgres compose patched to `DEVSHARD_STORAGE_MODE=sqlite`,
   `GONKA_HA=""`, and `VERSIOND_NON_HA_VERSIONS` set to the running `VersionName`
   (a real child, same pattern as `TestLegacyVersionPinnedToSingleHost`); stop
   `versiond-1`. Do not pin a fictional `v1` — HAProxy L7-checks `/{version}/healthz`.
2. **Phase 0:** assert `/{VersionName}/healthz` 200 and session probes hit
   `versiond_legacy` / `versiond-0`. Pin at boot so the router is not recreated
   while the gateway is seeding.
3. **Phase 1:** Gateway chat ×3 while still pinned; inventory
   `{data}/versiond-0/<version>/_meta.db` (`escrow_epoch`).
4. **Phase 2:** Stop the gateway (router recreates otherwise persist a participant
   quarantine). Unpin `VersionName`, set `GONKA_HA=true`, start `versiond-1`,
   recreate the router once. HA `/<version>/healthz` → **503** with routing headers
   (not catalog NOSRV).
5. **Phase 3:** Patch `DEVSHARD_STORAGE_MODE=postgres`; recreate both versiond.
   Assert `*.migrated.*`, `.pg-bound`, and Postgres `devshard_session_index`
   matches the SQLite inventory.
6. **Phase 4:** Recreate the router (DNS) while the gateway is still down; start
   the gateway; chat OK; sticky fan-out across hosts.

**Pass criteria:** Multi-host + sqlite is rejected; migrate preserves escrow
index; HA + postgres serves. Test: `TestSQLiteToPostgresHAMigration`.

---

## Versiond rolling update

**What we test:** A governance-style `/versions` change that keeps the same
version name but changes archive `sha256` causes `versiond` to download the new
devshardd archive. In Postgres mode, `versiond` runs a blue/green swap and
drains the old child without dropping already accepted work. In hybrid mode, the
same change falls back to stop-then-start and must not overlap old and new
children.

**How:**

1. Boot the standard stack with `VERSIOND_OVERRIDE_<version>` removed, so `versiond`
   downloads devshardd from mock-dapi rather than copying a local override.
2. Serve two zip archives from mock-dapi `/testenv/binaries/*`; both contain the
   real linux `devshardd`, but have different archive sha values.
3. Wait both versiond hosts to report old sha `running` in `/healthz`.
4. For each versiond host, boot a fresh stack with versiond-router pinned to
   that host, slow mock-openai SSE chunks, start a streaming gateway chat, and
   wait for the first content chunk from the old child.
5. `POST /testenv/versions` with the same version name and new archive sha.
6. Poll the pinned versiond host `/healthz`; require a moment where a new child
   is `running` while the old sha is `draining`. The positive test repeats this
   for both versiond hosts.
7. Send a new gateway chat and require success while the old stream is still
   finishing; continue probing router health during the swap.
8. Require the original stream to finish with `[DONE]` and the old draining child
   to disappear.

**Pass criteria:** In Postgres mode, no router-health interruption occurs during
the swap; new traffic succeeds on the new child; the old stream completes; each
versiond host is exercised in a pinned subtest and shows the expected
`running(new sha)` + `draining(old sha)` overlap. In hybrid mode, the running
version is pinned to `VERSIOND_NON_HA_VERSIONS` (legacy single-host pool, no
`Devshard-Ha`) so catalog `/healthz` can admit; both versiond hosts still
converge to the new sha without ever reporting an old draining child.

Tests: `TestVersiondRollingUpdateSameVersionSHA` and
`TestVersiondRollingUpdateHybridFallback`.

---

## Versiond warm cutover

**What we test:** The v5 ready-probe status-vs-body split and the
`versiond` warm-cutover wait (companion *ready-on-boot-warm-cutover* flow). A
devshardd child serves on its public listener (`/healthz` 200) while its
recovery backlog is still draining — the status code answers "can serve",
the body field `recovery_complete` answers "is warm". Only a version
replacement with a healthy old generation waits on the body; a solo start
publishes on status alone. These tests pin the externally visible halves of
that contract end to end against the real stack.

**Why this is split from the rolling-update suite:** the rolling-update test
exercises the overlap path as a side effect of a streaming cutover. The
warm-cutover suite isolates the new v5 contract — `VERSIOND_RECOVERY_TIMEOUT`
is wired, the public listener serves during recovery, and the overlap swap
completes (the wait returns) — so a regression in any one of them fails a
focused test rather than a large streaming one.

**How (boot):**

1. Boot the standard 2-host Postgres stack with `VERSIOND_RECOVERY_TIMEOUT=30s`
   inserted next to the other `VERSIOND_*` knobs (gencompose does not emit it
   yet) and `VERSIOND_NON_HA_VERSIONS` cleared.
2. Wait the devshardd public `/healthz` through the router (`/{version}/healthz`)
   to return 200 — the status-code path that admits a solo restart.
3. Require both versiond hosts to report the child `running` with the booted
   sha.
4. Send one gateway chat and require mock-openai echo — the admitted child
   actually serves inference, not just health.

**How (overlap):**

1. Boot the same warm-cutover stack; stop the non-target host so new sessions
   pin to the target.
2. `POST /testenv/versions` with the same version name and a new archive sha.
3. Poll the pinned versiond host `/healthz` until the new sha reaches
   `running` (3m window, well past the 30s `VERSIOND_RECOVERY_TIMEOUT`). The
   new sha only becomes `running` after `waitForChildRecoveryComplete` returns
   and `downloadAndSwap` publishes the new child — a broken or deadlocked warm
   wait would abort the swap (`ErrRecoveryTimeout`) and the old child would
   keep serving, so the new sha would never appear and the 3m poll would fail.
4. Send a new gateway chat and require success on the new child.
5. Require the old sha to be fully retired (no lingering `draining` child).

The test does **not** assert the timing-sensitive `running(new)` +
`draining(old)` overlap pair: with no in-flight stream the old child drains and
is removed in milliseconds, so a 100 ms poll can miss the simultaneous window.
Asserting the new sha reaches `running` is the load-bearing check — it is
exactly what a timed-out warm wait would prevent. (The rolling-update suite
keeps the old child draining with a long stream and asserts the overlap pair
there.)

**Pass criteria:** Public `/healthz` is 200 with `VERSIOND_RECOVERY_TIMEOUT`
configured; both hosts report the booted child `running`; a chat round-trip
succeeds after boot; the sha flip drives the new sha to `running` (warm wait
returned, swap published); new traffic serves after the swap; the old child
retires.

**Scope and limits:** the admin `/ready` listener is loopback inside the
versiond container on a dynamic port and is not reachable from the test host, so
the `recovery_complete` body field and the wait bail-outs are pinned at the unit
level (`devshard/cmd/devshardd/lifecycle_test.go` for the body shape,
`versioned/internal/process/manager_recovery_wait_test.go` for the wait and every
bail-out). The testenv suite pins the end-to-end effect: the wait returns and the
swap completes. With the testenv's empty journal the wait is sub-second, so the
suite does not assert a measurable wait duration.

Run: `make citest-versiond-warm-cutover` from `devshard/testenv/`. Not part of
`citest-stack`. Skips if the linux `devshardd` binary is absent (run
`make build-devshardd` first).

Tests: `TestVersiondWarmCutoverBoot`,
`TestVersiondWarmCutoverOverlapWaitsThenServes`.

---

## Versiond host evacuation

**What we test:** stopping a versiond container first withdraws it from the
HAProxy pool, then lets accepted work finish within a bounded shutdown budget.
The surviving replica recovers the session from shared PostgreSQL, while a
restarted host stays out of rotation until its requested version is ready.

**How:**

1. Boot two versiond pool members and pin an active SSE response to one host.
2. Stop that host and require its per-version backend slot to leave service
   while the accepted stream still completes with `[DONE]`.
3. Require new traffic and the existing session to work through the survivor.
4. Start the host with convergence deliberately blocked; it must remain out of
   rotation even though its DNS address exists.
5. Restore convergence and require HAProxy to admit it again.

**Pass criteria:** no continuity probe fails, accepted work is not truncated,
the stopped process exits without Docker SIGKILL, and rejoin is readiness-gated.

Test: `TestVersiondHostEvacuation`.

---

## Validation lease race (HA exclusivity)

**What we test:** join-style same-`KEY_NAME` HA replicas under
`validation_rate=10000` do not double-validate. Postgres
`devshard_validation_leases` uniqueness is the PASS/FAIL signal. Also covers
pending stretch (slow ML) and graceful-stop reclaim (abort Validate, free the
row, survivor catch-up re-acquires). Manual companion:
[`../../docs/validation-lease-race-manual-test.md`](../../docs/validation-lease-race-manual-test.md).

**Topology:** 3 versionds — `versiond-0`/`versiond-1` HA pair (same `KEY_NAME`),
`versiond-2` solo executor. Escrow slots alternate HA + solo so the HA
participant validates someone else's finished inferences (own executions are
never validated).

**How:**

1. Boot the validation lease race stack (`WriteValidationLeaseRaceConfig` /
   `BootValidationLeaseRaceStack`); seed chat; warm escrow on all versionds.
2. **Core:** parallel lease monitor + chat load; require zero duplicate groups
   and ≥5 lease rows (`TestValidationLeaseRaceCore`).
3. **7a:** slow mock-openai; observe `pending ≥ 1`; restore ML; uniqueness PASS
   (`TestValidationLeaseRacePendingStretch`).
4. **7b:** slow ML so a lease stays pending; stop one HA replica (graceful
   stop aborts Validate and **frees** the row); catch-up the survivor via
   `/mempool`; restore ML; submitted grows by the pending count
   (`TestValidationLeaseRaceStaleReclaim`).

**Manual scripts:** `scripts/lease-race-run.sh` (monitor + load + PASS/FAIL).

**Pass criteria:** Monitor / citest report PASS (no duplicate lease keys);
optional paths prove pending visibility and survivor re-acquire after a
graceful stop frees the in-flight row.

---

## Payload withholding (executor fetch failure)

**What we test:** a withholding executor that fails `GET /sessions/:id/payloads`
with HTTP 500 cannot suppress validation. Validators publish `MsgValidation{Valid:false}`
(`Reason: executor_payload_unavailable`), the inference reaches `Challenged`,
mandatory Phase B votes settle it `Invalidated`. A second scenario faults only
one validator address. A third turns D7 off so the failure stays an error:
the Postgres lease is **released** (no 30m pending park) and a later attempt
can acquire well inside the TTL.

**Topology:** 4 versionds — HA pair + two solos (3 distinct addresses) so
Phase B still has a voter after the challenger. `validation_rate=10000`.
Fault injection is `DEVSHARD_TESTENV_PAYLOAD_HTTP_STATUS` /
`DEVSHARD_TESTENV_PAYLOAD_FAULT_VALIDATOR` on versiond (not mock-openai).

The env vars are only read by a `devshardd` compiled with the `devshard_testenv`
build tag. `make build-devshardd` in `testenv/` sets it; release builds do not,
so a stray env var cannot make a production executor withhold payloads. Run this
suite via `make citest-payload-withholding`, which rebuilds the tagged binary — a
binary from a plain `make devshardd-build` silently ignores the fault and the
tests will time out waiting for a challenge.

**How:**

1. Boot `WritePayloadWithholdingConfig` / `BootPayloadWithholdingStack`.
2. **All callers 500:** every payload GET returns 500. Drive chat until
   `/v1/debug/inferences` shows `invalidated` (`TestPayloadWithholding_AllCallers500_Invalidates`).
3. **Selective:** 500 only for `hosts[2]`'s address. Assert `challenged`
   (`TestPayloadWithholding_SelectiveValidator_Challenges`).
4. **D7 off:** `DEVSHARD_VALIDATION_VOTE_FALSE_ON_FETCH_FAILURE=false`. Observe
   a pending lease, then pending=0, then a later acquire (`TestPayloadWithholding_D7Off_LeaseReleasedAndReacquired`).

**Pass criteria:** unfixed code keeps inferences `Finished` and parks the lease
for 30m; fixed code challenges/invalidates and frees the row.

---

## Params long-poll

**What we test:** Lane-C governance fields flow **mock-chain → mock-dapi →
GetRuntimeConfig long-poll** the way production devshardd consumes `NODE_MANAGER_ADDR`.

**How:**

1. Boot the standard stack; dial mock-dapi NodeManager gRPC.
2. Read baseline `GetRuntimeConfig` (`max_nonce`, `refusal_timeout`, `params_block_height`).
3. Start a **blocked long-poll** at the baseline height (`max_wait` ≈ 25s).
4. `POST /testenv/params` on mock-dapi (proxied to mock-chain) with patched
   `max_nonce`, `refusal_timeout`, `execution_timeout`.
5. Assert long-poll **wakes** with higher `params_block_height` and patched values.
6. Assert caught-up client gets `unchanged=true`; stale-height client still receives full snapshot.

**Pass criteria:** Long-poll unblocks within 20s after param patch; snapshot fields match
patch. Exercises `common/runtimeconfig` server + client path without production dapi.

---

## Epoch switch

**What we test:** Epoch transition on mock-chain (block fast-forward to `next_poc_start`,
roll `next_poc_start` forward) propagates into **GetRuntimeConfig** (`current_epoch_id` bump).

**How:**

1. Boot the standard stack; read mock-chain epoch snapshot (`epoch_index`,
   `next_poc_start`, block height).
2. Baseline `GetRuntimeConfig` — record `current_epoch_id` and `params_block_height`.
3. Blocked long-poll at baseline height.
4. `POST /testenv/epoch` `{advance: true}` on mock-dapi.
5. Assert long-poll wakes with **higher** `current_epoch_id` and `params_block_height`.
6. Re-read mock-chain snapshot — block height ≥ previous `next_poc_start`, `poc_start` moved,
   `next_poc_start` += `epoch_length`.

**Pass criteria:** Epoch index increments; chain block cursor catches up; long-poll clients
see new epoch. Covers CometBFT RPC face (3b) + params notification path used at epoch change.

---

## Gateway chat

**What we test:** Full **MVP+ chat path**: the gateway uses its seeded escrow, routes through sticky versiond-router to devshardd, which calls mock-openai — **non-stream and SSE stream**.

**How:**

1. Boot the standard stack; wait gateway `/v1/status` and devshardd health via router
   `/{version}/healthz`.
2. `POST /v1/chat/completions` on the gateway (pooled chat, `stream=false`) with test API key.
3. Assert HTTP 200 and mock-openai deterministic assistant content/role.
4. Repeat with `stream=true`; assemble SSE chunks; assert same mock-openai content shape.

On failure, dumps logs for `gateway`, `versiond-0`, `versiond-1`, `mock-openai`.

**Pass criteria:** Both stream modes return 200 with expected mock-openai payload. Escrow
create/settle uses mock-chain gRPC only (see **G3** in
[`chain-transport-consolidation.md`](./chain-transport-consolidation.md)).

---

## Versiond fault and restart

These tests cover two production-shaped versiond lifecycle paths: **upstream
stop** (router failover) and **stop/start restart** (Postgres-backed devshardd
recovery with the same gateway session).

### Versiond sticky-session failover

**What we test:** Behaviour when a **sticky upstream versiond is stopped** — the
router redispatches a connection failure to a
surviving peer; sessions already hashed to a live upstream keep working.

**Test:** `TestVersiondStickySessionFailover` (`citest/versiond_failover_test.go`)

**How:**

1. Boot the standard stack; `harness.FindDistinctStickySessions` — two session ids on **different**
   upstreams (`X-Upstream-Addr`).
2. `docker compose stop` the host mapped to session A's upstream.
3. Retry session A's router URL — expect **non-gateway** response with survivor in
   `X-Upstream-Addr` (first-502 failover; not sticky-502 forever).
4. Session B (live upstream) must still succeed with correct `X-Upstream-Addr`.

**Pass criteria:** Sticky session on the stopped host fails over to the survivor;
surviving session keeps working. Mid-stream SSE after StartConfirm is **not** spliced
(client reconnects with a new request) — out of scope for this healthz probe.

### Versiond restart persistence

**What we test:** The **versiond → devshardd → router → gateway** stack survives versiond restarts without losing the active escrow session or regressing nonce/state. The gateway stays up; restarted devshardd children recover from Postgres.

**Test:** `TestVersiondRestartSessionPersistence` (`citest/versiond_restart_persistence_test.go`)

**How:**

1. Boot the standard stack; wait gateway chat readiness and snapshot session via `/v1/status` +
   `/v1/debug/state` (`harness.GetGatewaySessionSnapshot`).
2. Gateway chat #1 — assert session nonce advances (`RequireGatewaySessionAdvanced`).
3. `docker compose stop` + `start` **one** versiond host (`harness.RestartService`);
   wait router + session `healthz` (`WaitVersiondSessionHealthy`).
4. Assert session identity survived restart — same escrow and phase; session /
   latest nonce did not go backwards (`RequireGatewaySessionStable`). Height-sync
   heartbeats may advance the producer cursor while a replica drains.
5. Gateway chat #2 — assert nonce advances again.
6. Restart **all** versiond hosts; wait healthy; assert stable again.
7. Gateway chat #3 — final nonce advance.

**Pass criteria:** Gateway chat succeeds after each restart; session nonce never regresses;
balance/phase unchanged immediately after restart (before the next chat). Validates
persistence across the multi-host topology, not only mock-chain or gateway in-memory state.

---

## Height-sync host claims

**What we test:** One live host reports a **lower** tip, a **future** tip beyond `D`,
or a **slightly future fabricated hash**. Chat must keep returning 200. Detection is
logs, marks, and gateway `height_spread` / `host_height_lag`. Dispute / Strong slash
is not in this release.

In-process pins live next to the Gherkin in
[`heightsync_host_claims.feature`](../scenarios/heightsync_host_claims.feature)
(`TestHeightSync_E2E_HostLowerHeightAutoAlignsAndLogs`,
`…HostFutureHeightBeyondDDetected`, `…HostFabricatedHashInsideDReconciles`).

Citest boots HA pair + solo and patches **only the solo** with a testenv-only
`Latest()` overlay (`DEVSHARD_TESTENV_ORACLE_HEIGHT_DELTA` /
`DEVSHARD_TESTENV_ORACLE_FABRICATE_HASH`, compiled under `devshard_testenv`).
Host `Latest()` comes from the Comet tip cache, so changing mock-dapi
`/block/:height` would not make one host report a different tip.

**Tests:** `TestContainerE2E_HeightSync_HostLowerHeightAutoAligns`,
`TestContainerE2E_HeightSync_HostFutureHeightBeyondD`,
`TestContainerE2E_HeightSync_HostFabricatedHashInsideD`
(`citest/height_sync_host_claims_test.go`)

```gherkin
Feature: Height-sync host claims

  Scenario: Host reports a lower height than the roster
    Given an escrow with honest hosts at height H
    And one host whose oracle tip is much lower than H
    When the gateway has already aligned on the higher tip
    And chat is sent to the lagging host
    Then inferences complete without error
    And the floor F is the higher host-signed height
    And operators see negative delta, height_spread, and host_height_lag
    And a Diff stamp below F after alignment is INVALID(height_regression)

  Scenario: Host reports a future height with unknown hash beyond D
    Given D is 2
    And one host claims H+Δ with Δ > D and a hash not in the honest oracle
    When chat continues
    Then chat still returns 200
    And trust_level is untrusted_peer
    And L5a records MARK(l5a_admission) when that height is bound on a heartbeat or ack
    And Strong slash is not required in this release

  Scenario: Host reports a slightly future fabricated hash
    Given one host claims H+1 (Δ ≤ D) with a fabricated block hash
    When honest followers later reach height H+1 and see the canonical hash
    Then hosts log warn "heightsync: untrusted peer tip disagrees with oracle at reconciled height"
    And L6 DEFERRED_FAIL is recorded when Oracle.At(H) is available
    And chat was never blocked
```

**How:** `harness.BootHeightSyncSoloOracleOverlayStack`. Overlay shifts only
`Latest()`; `At` / `Prove` / `Subscribe` stay canonical so reconcile can still
see the real header. Gateway `DEVSHARD_GATEWAY_CHAIN_ORACLE=true` so courier
`delta` / `local_aligned` are meaningful.

**Run:** `make -C devshard/testenv citest-height-sync`

**Pass criteria:** Chat 200 throughout. Scenario A: negative `delta`,
`height_spread` ≥ 15. Scenario B: `trust_level=untrusted_peer`, `l5a_admission`.
Scenario C: reconcile warn on the honest HA host. A stamp **below** `F` after
alignment (`INVALID(height_regression)`) stays a unit pin.

---

## Related test suites

| Suite | Command | Scenarios |
|-------|---------|-----------|
| Height-sync | `make citest-height-sync` | Cadence, dapi pause, host claims A/B/C ([`heightsync_host_claims.feature`](../scenarios/heightsync_host_claims.feature)) |
| gRPC transport | `make citest-grpc-transport` | G1–G3 ✅ ([`chain-transport-consolidation.md`](./chain-transport-consolidation.md)) |
| Adversarial | `make citest-adversarial` | A1–A5 (fault injection on mock-openai / mock-chain) |
| Observability | `make citest-observability` | Profile smoke, trace↔log correlation, jaeger-promtail regression, and the mock-dapi hop — see [`gateway-tracing.md`](../../docs/gateway-tracing.md) |
| Observability (node-selection hop only) | `make citest-dapi-correlation` | Gateway, host, and mock-dapi share one trace; subset of `citest-observability` |
| ML node pool | `make citest-ml-nodes` | Per-node ML fault targeting |
| Gateway smoke | `TESTENV_GATEWAY_SMOKE=1` | Phase 7 wiring without full citest tag |
| No-proxy baseline versus current | [`scripts/run-noproxy-baseline-current-citest-grid.sh`](../scripts/run-noproxy-baseline-current-citest-grid.sh) | B1 JSON, B1+RPC HTTP/1.1, N0 JSON; no `proxy` |

See [`README.md`](../README.md) for adversarial and observability detail.

## G1 — gRPC escrow create ✅

**What we test:** `common/chain/tx` creates a devshard escrow via mock-chain gRPC
(`BroadcastTx` + `GetTx` + auth `Account` query) — no LCD for the tx path.

**How:** `TestGatewayEscrowCreateGRPC` boots the mock-chain stack, dials mock-chain gRPC, calls `chaintx.CreateDevshardEscrow`, queries `DevshardEscrow` on gRPC.

**Run:** `make citest-grpc-transport` (or `-run TestGatewayEscrowCreateGRPC`).

---

## G2 — gRPC escrow read ✅

**What we test:** Escrow read via `bridge.GRPCBridge` / `common/chain.Client` against dockerized mock-chain (no LCD).

**Test:** `TestGatewayEscrowReadGRPC` — boots mock-chain only, reads escrow `1` via gRPC.

---

## G3 — Gateway chat without LCD ✅

**What we test:** Gateway chat (non-stream + SSE) with gRPC-only chain transport.

**How:** `TestGatewayChatGRPCOnly` — full standard stack with `docker compose up --build`; the compose gate asserts that the gateway has no `DEVSHARD_CHAIN_REST` or `DEVSHARD_TX_QUERY_REST`.

**Pass criteria:** Non-stream + stream chat return 200.

**Run:** `make citest-grpc-transport` (or `-run TestGatewayChatGRPCOnly`).

---

## A5 — Error-finish miss ✅

**What we test:** a streamed OpenAI error envelope (HTTP 200 SSE, companion to A2's
HTTP 503) is accounted as `MsgErrorMiss`. Accounting changes; the served
client response does not.

Specified as step 10 of
[`error-finish-miss-protocol-plan.md`](../docs/error-finish-miss-protocol-plan.md).

**How:** `TestA5_ErrorFinishMiss` boots a 3-host stack
(`BootErrorMissAdversarialStack`) so two non-executor verifiers can exceed
`VoteThreshold`. `POST /testenv/fault` sets mock-openai `stream_error_envelope`;
the test then posts a non-stream chat through the gateway.

**Pass criteria:**

- Client HTTP 500 `hostApplicationError` with today's EngineCore body.
- Inference reaches `StatusTimedOut`; executor slot `HostStats.Missed` increments
  by 1 (settlement copies this counter).
- Client balance unchanged (full `ReservedCost` refund).
- Executor `HostStats.Cost` unchanged.
- No validation votes (`VotesValid` / `VotesInvalid` stay 0) and
  `CompletedValidations` unchanged.

**Run:** `make citest-adversarial` (or `-run TestA5_`).

---

## Escrow long-poll warm (first inference without live escrow fetch)

**What we test:** the escrow long-poll warm path from
[`../../docs/v4-deploy-test-plan.md`](../../docs/v4-deploy-test-plan.md) §6.1–§6.3.
DAPI publishes an escrow-created event over NodeManager `GetHostEvents`; v4
`devshardd` consumes it and prefetches escrow metadata into `escrow_cache`
**before any chat**. A first inference for that escrow then binds from the warm
cache even when the live chain escrow query is unavailable — i.e. without a
request-time round-trip through the escrow fetch path.

**Production wiring exercised (PR #1443 consumer side):**

- `devshardd` starts `devshard/hostevents.Run` (gated by
  `DEVSHARD_HOST_EVENTS_ENABLED`, default on) against `NODE_MANAGER_ADDR`.
- The warm sink (`cmd/devshardd/hostevents_sink.go`) fetches escrow metadata
  from chain and writes `storage.PutEscrowCache`.
- Lazy bind reads through `CachingEscrowBridge`
  (`cmd/devshardd/bridge/caching.go`): chain-first, with `escrow_cache` fallback
  when the live query fails. A cache bind copies that row’s `model_id` into
  `SessionConfig.Model`. This path is cache fallback, not session recovery.

**Mock support:**

- mock-dapi implements `GetHostEvents` over an in-memory ring
  (`mockdapi/hostevents.go`); `POST /testenv/host-events/escrow-created`
  appends an event.
- mock-chain can fault the `DevshardEscrow` query
  (`POST /testenv/escrow-query-fault`) to simulate the request-time escrow
  fetch path being down; `{absent:true}` instead answers `found=false` for every escrow, as a node behind the create height does.

**How:** `TestEscrowLongPollWarmWithoutInferenceNode`

1. Boot the standard stack; wait gateway + router health. Read the gateway
   escrow id.
2. Assert `devshard_escrow_cache` has **no** row for the escrow (no chat yet).
3. `POST /testenv/host-events/escrow-created` for the escrow; poll shared
   Postgres until the warm row appears (before any chat).
4. `POST /testenv/escrow-query-fault {faulted:true}` — live escrow fetch now
   fails.
5. Gateway chat for the escrow → **200** with mock-openai content; the first
   bind is served from the warm cache.

**Pass criteria:** warm row appears from the long-poll (not a chat); first
inference succeeds with the live escrow query faulted.

**Run:** `make citest-escrow-longpoll` (rebuilds `devshardd`; or `-run TestEscrowLongPollWarm`).

---

## ML node pool — per-node fault targeting

**What we test:** the stack can express one ML node broken while the others stay healthy.
`ml_nodes: N` in the citest config makes `gencompose` emit `mock-openai-0…N-1`, and mock-dapi
hands them out through real `AcquireMLNode` node ids.

**How:** `TestMLNodePool_PerNodeFault`

1. `harness.BootMLNodePoolStack` with `ml_nodes: 2`; wait for stack health.
2. Two `AcquireMLNode` calls return distinct `NodeId`s, then both locks are released.
3. A latency fault applies to `mock-openai-1` only. Chat against node-0 stays fast; node-1 is slow.
4. Stopping `mock-openai-1` leaves node-0 serving `/healthz`.

**Pass criteria:** distinct node ids per acquire; fault and stop stay on the targeted instance.

**Run:** `make citest-ml-nodes` (or `-run TestMLNodePool_`).

---

## Block feed

**Status:** Landed. [block-change-feed-plan.md](../../docs/block-change-feed-plan.md) step 9. Tests: `citest/block_feed_test.go`.

**What we test:** mock-dapi is a live `GetHostEvents` feed. `BLOCK` updates the header-time map on the gateway and on both devshardd hosts. The gateway checks the header before it stores it. devshardd stores its own dapi's block as verified.

**Mock support** (step 8):

- mock-chain signs each block with one testenv validator, so the gateway can anchor its tip.
- mock-dapi appends `BLOCK` from that header and answers `after_height`, `supported_kinds`, and pages of 1000.
- `NODE_MANAGER_ADDR` on `devshardctl` is mock-dapi. `DEVSHARD_NODE_MANAGER_ADDR` stays.
- Admin: `POST /testenv/host-events/stall`, `/generation`, `/warm-key`, `/block`. `POST /testenv/host-events/escrow-created` stays.
- Gateway `GET /v1/debug/heightsync` includes `header_time` (`high_water`, `tip_height`, `tip_origin`, `tip_verified`, `block_feed_live`).
- Poller logs: `hostevents: GetHostEvents` (`after_height`, `cursor`), `hostevents: needs_reset`, `hostevents: warm-key`, `header_time: applied` (`height`, `origin`, `verified`, plus the map tip fields).

**How:** six tests, one stack each, no chat. Suite `make citest-block-feed` (`-run '^TestBlockFeed_'`), its own runner via `list-citest-targets`.

### Live heights — `TestBlockFeed_LiveHeights`

1. Boot the standard stack.
2. Advance mock-chain.
3. Read gateway `header_time`. `high_water` is that tip, `tip_origin` is `dapi`, `tip_verified` is true.
4. versiond-0 and versiond-1 each log `header_time: applied` for that height with `origin=dapi` and `verified=true`.

**Pass criteria:** both hosts and the gateway name the same tip, from dapi, verified.

### Catch-up after restart — `TestBlockFeed_CatchupAfterRestart`

1. Boot, advance mock-chain, wait until the gateway `high_water` is that tip.
2. Restart `devshardctl` and re-read Docker-assigned gateway ports (`RestartService` remaps them).
3. Wait until `high_water` is the tip again.

**Pass criteria:** the new process logs one request with a non-zero `after_height` and no `needs_reset`.

### Stall uses Comet — `TestBlockFeed_StallUsesComet`

1. `POST /testenv/host-events/stall` and advance one block.
2. Gateway `tip_origin` is `comet` and `high_water` includes that height.
3. `POST /testenv/host-events/warm-key` with a grant while the stall is on.
4. Clear the stall and advance one block.

**Pass criteria:** the stalled height stays `comet`; the next height is `dapi`. The grant is applied on the next successful poll.

### One reset — `TestBlockFeed_ResetOnce`

1. `POST /testenv/host-events/generation`, wait for one `needs_reset`, then advance one block.
2. Read the gateway log and `header_time`.

**Pass criteria:** one `needs_reset`, then a poll at the returned cursor with `after_height = 0`. A second `needs_reset` fails the test. `high_water` reaches the new tip.

### Warm key from dapi — `TestBlockFeed_WarmKeyFromDapi`

1. `POST /testenv/host-events/warm-key` with a grant.
2. `POST /testenv/host-events/warm-key` with that grant's revoke.

**Pass criteria:** the gateway log records the grantee and then the revoke, with no chain warm-key read. devshardd logs the same two events.

### Gateway drops a bad header — `TestBlockFeed_GatewayDropsBadHeader`

1. Note gateway `high_water`.
2. `POST /testenv/host-events/block` with a header that does not hash to `hash`.

**Pass criteria:** gateway `high_water` does not move to that height and the log contains the self-check failure (`dapi header rejected`). devshardd logs `header_time: applied` for that height.

**Run:** `make citest-block-feed` (or `-run '^TestBlockFeed_'`). `make citest-escrow-longpoll` stays the escrow-warm regression and must still pass against this mock.

---

## Chaining vs. parallelism

Every full-stack citest boots a Docker Compose stack that pins a **fixed subnet
`172.31.0.0/24`** (`citest/harness/config.go` → `cmd/gencompose/compose.go`).
Host ports are Docker-assigned (no clash), but two stacks with the same subnet
**cannot be `up` at once on one host** — the second network create fails. This
is why each Makefile group runs in a single `go test` process with a `-run`
pattern and **no `t.Parallel()`**.

**Must be chained (sequential — order/state dependent):**

- Steps *within* a scenario are ordered and stateful:
  - `TestSQLiteToPostgresHAMigration` — phases 0→1→2→3→4 (migration is
    irreversible mid-test).
  - `TestVersiondRollingUpdate*` — create → swap → drain, with per-host subtests
    run one at a time.
  - `TestValidationLeaseRace*` — seed → warm → load/monitor → verify.
  - **`TestEscrowLongPollWarmWithoutInferenceNode`** — baseline → host-event
    warm → assert cache row *before* chat → fault escrow query → first chat. The
    first inference must be the first bind (so it exercises the cache path), so
    nothing may chat that escrow earlier.
- **On a single host, all full-stack scenarios are effectively serial** because
  of the shared subnet. This is the current model.

**Can run in parallel (only across isolated hosts / CI runners, or if
`network.subnet` + `base_ip` are parameterized per stack):**

- Distinct top-level scenarios that each `BootStack` are logically independent
  (own project dir, own stack, Docker-assigned ports): `TestStackSmoke`,
  `TestRouterStickiness`, `TestGatewayChat`, `TestEpochSwitch`,
  `TestParamsLongPoll`, `TestLegacyVersionPinnedToSingleHost`, the `G1/G2/G3`,
  `A1–A5`, the observability suite (`O1`, correlation, disposition, payload capture,
  jaeger-promtail regression), `TestMLNodePool_PerNodeFault`, **escrow
  long-poll warm**, and **block feed** (`TestBlockFeed_*`).
- They are grouped into separate Makefile targets (`citest-stack`,
  `citest-validation-lease-race`, `citest-payload-withholding`, `citest-versiond-rolling-update`,
  `citest-adversarial`, `citest-grpc-transport`, `citest-observability`,
  `citest-ml-nodes`, `citest-escrow-longpoll`, `citest-block-feed`) so CI can fan them out to **separate runners** — the
  supported form of parallelism today. CI enumerates these targets automatically
  with `make list-citest-targets` (excludes the `citest-images` /
  `citest-stack-build` helpers) and builds a GitHub Actions matrix from the list,
  so adding a new `citest-*` suite runs it in parallel with no workflow change.
- **Escrow long-poll warm caveat:** although it can run on its own runner in
  parallel with other *groups*, it must **not** share a stack (or run in the same
  `-run` batch) with another scenario that chats its escrow, or the "first
  inference binds from cache" assertion is invalidated. Keep it in its own
  `citest-escrow-longpoll` target. **Block feed** stays in `citest-block-feed`
  and does not share that stack: it never chats, and the escrow-warm test
  must be the first bind.

To parallelize on a single host, parameterize `network.subnet` / `base_ip` per
stack (e.g. derive from a worker index); it is hard-coded today.

## Scenario design notes

### Height-sync in-process scenarios

The scenarios under `testenv/scenarios` run real HTTP hosts and a user session in one process.

- The echo servers are pinned to the HTTP client: an environment-selected RPC set would wrap every peer call in Connect and `Attach` would never become ready. The package permits loopback dials past the SSRF guard. The protocol pin is `v6`, which accepts an empty first start before any floor exists, and these stacks skip gateway warm-up, so each test runs the session-open seed itself.
- A heartbeat's height is the floor, and only a host stamp seeds it, so a session that has never inferred has nothing to heartbeat with; the first start is hashless and confirm and finish on the next request raise it.
- Courier tests warm the peer-tip cache from host oracles or responses and must record verified-shaped blobs, because the cache requires them by default. Replay tests widen the courier freshness while the host keeps the default, since the attack is the replay.
- Divergence of hundreds of blocks must never block inference: lag is not blame, and the difference survives in the response envelope, not in the log, which lifts to the floor. Only admission marks may appear.
- A scripted oracle that lags, runs ahead or fabricates a hash models the three host-claim cases: auto-alignment, an untrusted peer tip beyond `D`, and reconciliation when the honest follower reaches the height.

### Stack scenarios

- Height-sync stacks use two identities or more: the default two-container stack is one identity that owns every slot, so stopping a replica proves nothing about an unreachable slot. Stopping the solo identity does.
- The timeout-evidence and error-miss rosters need three distinct identities, so that two non-executor verifiers can exceed the vote threshold.
- Sticky-failover and replica tests must warm both replicas, and always stop the same replica regardless of which one the search found first.
- Peer-RPC limit scenarios open their load together on one HTTP/2 connection, and the control request must get an HTTP answer. Tests rewrite the HAProxy ceilings only in the booted stack's copy. HTTP/2 PING does not reset `http-keep-alive` on a connection with no open stream.
- Host evacuation compresses production's shutdown contract but keeps the phase order; declared versions are health-checked through their own pool, so that pool is read. Nothing may fail while the host leaves, and a restarted router may rebuild its pool in any address order.
- The HTTP/2 fail-closed check pins a baseline versiond commit (`baselineVersiondPin`) and fetches it with `git fetch --depth=1` when a shallow checkout does not have it.
