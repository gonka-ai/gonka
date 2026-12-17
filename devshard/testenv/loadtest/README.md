# DevShard load testing

This directory contains declarative, reproducible load scenarios for the local
Docker DevShard test environment. A run starts an isolated stack, sends traffic
through the Gateway, evaluates the assertions declared by the scenario, and
writes diagnostic artifacts for investigation.

The load framework is intended to exercise DevShard and its lifecycle under
load. It is not a benchmark of real model quality or production capacity.

## Quick start

From the repository root, run the default normal-load scenario:

```bash
make -C devshard/testenv loadtest SCENARIO=normal-load
```

The Make target accepts the scenario name without the `.yaml` suffix. It builds
the testenv DevShard binary and invokes the same runner as the direct command.

To run a scenario directly, change to `devshard/testenv`:

```bash
cd devshard/testenv
go run ./cmd/loadtest \
  -scenario loadtest/scenarios/normal-load.yaml
```

Run artifacts are written under
`devshard/testenv/loadtest/results/<timestamp>/`. Use `-output` to select a
different directory and `-keep-stack` to leave the Docker stack running for
post-run inspection.

## External gateway

Run client traffic against an existing gateway without starting Docker:

```bash
cp devshard/testenv/.env.remote-load.example devshard/testenv/.env.remote-load
# Set GONKA_API_KEY and GONKA_BASE; GONKA_MODEL overrides a single-model scenario.
make -C devshard/testenv loadtest-remote SCENARIO=normal-load
```

The Make target sources the trusted `.env.remote-load` file when present and
exports its values; otherwise it uses exported environment variables. The API
key is not saved in artifacts, and the local env file is ignored by Git.
For single-model YAML, `GONKA_MODEL` or the explicit `-model` CLI flag selects
the target model. For `request.mix.models`, IDs and weights come from YAML;
`GONKA_MODEL` is ignored and an explicit `-model` override is rejected.

Every remote run performs the environment preflight described below. It checks
all selected models before sending inference requests and does not provision
or change escrows. Preflight is always part of the load-test run. Host faults and
scenario events are rejected. Local topology, settlement, accounting, and host
state assertions are not evaluated by the remote client runner.

Duration, concurrency, traffic and request settings normally come from YAML.
The direct CLI also supports `-duration`, `-concurrency`, `-stream` (common
synthetic request setting), `-request-timeout`, and `-report-interval` overrides.
Only explicit overrides change YAML values. `workload.request_timeout` is
supported for compatibility and takes precedence over `request.timeout`;
without either, the entire HTTP exchange defaults to a 30-second timeout.
Report windows default to five seconds when the scenario does not set one.
Requests already in flight can finish after the workload window. Interrupting
a run saves partial results and exits nonzero.

For the two-model JSONL fixture, from the repository root:

```bash
make -C devshard/testenv loadtest-remote \
  SCENARIO=qwen-two-models-smoke \
  LOAD_DATASET=loadtest/resources/qwen-two-models-250.jsonl
```

Both local and remote Make targets accept `LOAD_DATASET`; paths are relative
to `devshard/testenv`, or absolute. The generator selects a model using YAML
weights, then selects a complete row from that model's samples. It preserves
the row's model, messages, temperature, max_tokens and stream settings. Every
configured model must have samples. Extra dataset models are ignored, and
row counts do not change YAML weights. Samples are selected deterministically
with replacement, so a run need not send every row. Original sample indices
and fingerprints are saved in `requests.jsonl`.

Remote datasets may omit `response`: fixture responses are not sent or
compared to real model answers. Local Mock ML replay still requires response
fixtures. Model IDs are not rewritten to a single target when using the remote
CLI. The legacy `GeneratorConfig.ReplayModel` API remains available for callers
that explicitly need the older single-target dataset override.

By default, remote requests validate JSON response structure or successful
SSE completion, as well as HTTP status. For legacy HTTP-status-only checks,
pass `-http-status-only` to `cmd/remote-loadtest`. In that opt-in mode the body
is still consumed for timing; read errors are recorded separately and do not
turn an expected HTTP status into a failure. Such timings can end at a read
error rather than a complete response. A passing client verdict requires at
least one successful request and error/drop rates within scenario bounds.

The incoming `remote-long-load` scenario remains available: ten minutes,
two concurrent requests, a three-minute request timeout and thirty-second
report windows. Use it with a single deployed model selected by `GONKA_MODEL`.
Dataset rows, if supplied, must contain that exact model ID. Large prompts
and output limits are not silently rewritten or tokenized by the runner.

Artifacts in a fresh `loadtest/results/remote-<timestamp>/` directory include
`run.yaml`, `environment.json`, `summary.json`, `requests.jsonl`,
`assertions.json`, failure bundles, Markdown `report.md` and plain-text
`report.txt`. JSON latencies are nanoseconds. The console and text report
show the per-model comparison described below. Success latency excludes
failed requests; drops remain separate from request errors. Repeated runs may
hit gateway caches and do not measure uncached model performance.

Remote runs also collect `GET <GONKA_BASE>/metrics` at 0%, 10%, ..., 100% of
the configured workload duration, then after final responses. Scrapes are
sequential, each with a five-second deadline; requested progress and actual
timestamps are recorded separately. The baseline completes before traffic
starts. Raw Prometheus responses are saved in `metrics/*.prom`, samples in
`metrics.jsonl`, and baseline/final values and peaks in `metrics-summary.json`.
Collection errors do not change the client verdict.

Process metrics cover the gateway. Model counters are filtered to the target
in a single-model run and aggregated across gateway models in a multi-model
run; the scope is printed and saved. These shared gateway observations may
include other clients and are separate from per-model client request stats.
Counter deltas are omitted after a detected process change; missing metrics
are unavailable, not zero. Collection neither clears nor bypasses the cache.

## The gateway under test

Every scenario runs against `devshard/cmd/gateway` (Docker target `gateway-runtime`). Make it with `make -C devshard/testenv loadtest SCENARIO=normal-load` or `cd devshard/testenv && go run ./cmd/loadtest -scenario loadtest/scenarios/faults-gateway-restart.yaml`.

On an Apple Silicon Mac run Make from a shell whose `PATH` holds `/usr/sbin`: `scripts/blst-portable.mk` detects the host with `sysctl`, and without it builds `devshardd` for linux/amd64 under emulation, which the arm64 stack cannot run.

The Compose service is named `gateway`. What the harness reads from it lives in `gateway_reads.go`:

| Setting, probe or check | How the gateway serves it |
| --- | --- |
| Configuration | `DEVSHARDS_JSON` for every escrow, signed by `GATEWAY_ESCROW_KEY`; rotation off until the scenario's overrides |
| Readiness | `GET /healthz` |
| `gateway.redundancy.secondary_wait_after_winner` | `PUT /v1/admin/settings` `engine_loser_grace_ms`; it must be at least `engine_inter_chunk_stall_ms` (30s) |
| `gateway.escrow_rotation`, per-model `settlement_enabled` | `rotation_*` overrides, models in `rotation_models_json` |
| Refused settings | logged; the run continues |
| Debug inferences (drain check, `no-nonce-left-pending`, `gateway-inferences.json`) | nonce-ordered list per escrow under `/devshard/{id}`; record fields read from `record` |
| Pending view (`pending.jsonl`) | nonce from `/devshard/{id}/v1/state`; open records and their ages from the debug inferences, each started at its `started_at_time_ms` block time |
| Burned nonces (ghost rate, pending age) | `nonce burned for nobody` lines; a burn before any nonce was committed is not counted |
| `no-escrow-falsely-marked-missing` | `escrow gone from chain, taken out of service` lines |
| `no-restarts-or-resource-growth.heap_slope` gateway row | judged; the gateway exports `devshard_gateway_cache_bytes` |
| Accounting (`/api/v1/epochs/current/participants` on the stats port), Prometheus attempt and failure families, `/metrics`, pprof | served on the stats and public ports |

The gateway serves no complete quarantine state. The opt-in `quarantine-only-in-fault-windows` invariant uses the routing journal and related evidence described under [Fault attribution](#fault-attribution).

### Comparing runs

Each run writes `run-summary.json` beside `report.md`, with the same fields every run: scenario, verdict and status counts, client requests and error rates, completed RPS, latency p50/p95, the p95 of completed requests alone and the same figures per `max_tokens` class (`latency_seconds.by_max_tokens`, also a table in section 1 of `report.md`), final inference statuses, burned nonces, per-process CPU seconds and peak RSS, heap and goroutines (`gateway`, each `versiond-N/devshardd`), the FIX checks, and `challenged_at_seal`, the records `devshard.no_orphaned_work` found still challenged on a settled or parked escrow, in total and per escrow (absent without the drain read or `run.yaml`). `-report` and `-recheck` rewrite it. The report's header names the gateway. Compare p95 per class: when the slowest class is about 5% of the mix, as 2048 tokens is in faults-host and prod-like-15m, the overall p95 sits on the boundary between it and the next class, and four requests moved it from 33 s to 56 s in faults-host with every class's own p95 unchanged.

Its `spend` block compares GNK spent and nonces used. Spend comes from the mock chain's `/testenv/escrows` and `/testenv/txs?type=settle`, read after drain. Per escrow it gives the deposit, whether it was settled, the settle tx count, `spent_ngonka` (the latest settle's `sum(host_stats.cost) + fees`, split into `host_cost_ngonka` and `fees_ngonka`), `max_nonce` (the settled nonce), `nonces_used` and `inferences_completed`. `nonces_used` is the settled nonce for a settled escrow; for an unsettled one it is the highest nonce the gateway reported for it, from `pending.jsonl` (the pending poller reads `/v1/state` every 10 s while the escrow is resident) or from `/v1/admin/devshards` after drain if the escrow is still resident. `inferences_completed` counts finished, validated and challenged records on the escrow's `/v1/debug/inferences`, since the chain keeps no inference count. That list is the one read after drain, or, for an escrow the gateway no longer serves one for by then, such as a settled escrow it pruned, the last one the pending poller read while the escrow was resident (saved as `last_live_inferences` in `run-inputs.json`), so it can miss what finished in the escrow's last seconds. It is informational: an escrow records more completed inferences than the client sees succeed, so no ratio divides by it. `totals` gives `spent_ngonka`, `spent_gnk` (1 GNK = 10^9 ngonka) and `settled_nonces_used` over the settled escrows, and `nonces_used` over every escrow. Both ratios divide by `completed_requests`, the client's completed requests (`requests.completed`). `nonces_per_completed_request` is `nonces_used / completed_requests`; it needs no settle. `ngonka_per_completed_request` is `spent_ngonka / completed_requests` when every escrow settled. Otherwise only the settled escrows have a spend, so it prices every escrow's nonces at the settled escrows' rate, `spent_ngonka / settled_nonces_used * nonces_used / completed_requests`, and `partial` marks it estimated, names the unsettled escrows and gives the rate. A field that has no value is null, with the reason under `unavailable`: an escrow not yet settled has no spend, and a run without invariants reads no inference lists and no nonces. `partial` names the escrows a present total leaves out: the unsettled escrows for the spend, and an unsettled escrow whose nonce was never read for `nonces_used` and both ratios. Mock pricing is `DefaultTokenPrice` in `config/config.go`.

## Catch-up scenario

`catch-up` runs three participants at 16 RPS for five minutes. At 90 seconds
it freezes `versiond-2` for 60 seconds, then resumes it:

```bash
make -C devshard/testenv loadtest SCENARIO=catch-up
```

```yaml
topology:
  participants: 3

workload:
  host_faults:
    - host: versiond-2
      mode: pause
      start_after: 90s
      duration: 60s
```

Put this configuration alongside the other topology and workload fields in a
complete scenario. Three participants create four containers: `versiond-0/1` share one
identity and database; `versiond-2/3` are independent participants. The target
must be a generated versiond service and `participants` must be explicit.

The runner uses Compose `pause`/`unpause`, freezing every process in the target
container while traffic and the mock chain continue. This retains memory,
connections, and storage; it models a stalled host. Start times are relative to
the workload start. Pauses must finish within the workload. Faults for one host
must be ordered and not overlap; different hosts run independently.

`host_faults` is an alias for `pause` entries of `workload.events` (see
[Event timeline](#event-timeline)); entry N becomes event `host_faults-N`.
Both forms accept an optional `recovery` duration, default `60s`, which bounds
the exclusion of throttled/catching-up burns after the actual unpause time.
Use `recovery: 0s` to count those burns immediately after resume. Invalid or
negative durations are rejected. This bound is independent of protocol sweep
grace and does not extend other invariant windows. Keep workload time after
recovery so a participant that stays behind can exceed the ghost-rate limit;
`missrate-catch-up` uses `recovery: 30s` to leave a 20s observation tail.
Each event produces an `events.<id>.<action>.<target>.applied` assertion
checking that the action and its revert succeeded. Host catch-up validation is
separate from fault injection and is not performed here.

`events.json` records planned windows, real start and end timestamps, and
command failures. Cancellation and error paths run the revert with a separate
cleanup context, including when `-keep-stack` is set.

Every step logs `stage=applied`, `stage=reverted` or `stage=error step=...`
when it happens. Docker steps (pause, throttle, kill, restart, tripfile) get
90 s; mock HTTP steps get 15 s. At the end the runner logs
`stage=events fired=N/M` and a `stage=not_fired` line per event that never
applied, and the run fails.

The trial scenario permits a 5% client error rate to account for requests that
hit the frozen participant. Adjust this assertion separately from the
fault schedule when testing stricter availability requirements.

The catch-up scenario collects concurrent CPU profiles of gateway and every
host at 45–75s (baseline), 85–205s (pause and resume), and 240–270s (later
steady state). The middle profile starts before the 90s pause so the target's
profiler is already running when it freezes and can capture work immediately
after unpause at approximately 150s. A frozen process produces no CPU samples;
its middle profile combines roughly five seconds before pause and fifty-five
seconds after resume. Other targets remain active throughout that window.
Compare hot functions and sample proportions across windows; total CPU sample
counts cover different amounts of active time. The middle window includes
both the pause and resumed activity rather than isolating catch-up alone.

## Event timeline

`workload.events` schedules faults relative to the workload start:

```yaml
cases:
  - {id: receipt-then-empty-stream, title: receipt then empty stream}
  - {id: host-under-poc-challenge, title: host under PoC challenge, known_bug: "#1823"}

workload:
  events:
    - {id: receipt-then-empty-stream, case: receipt-then-empty-stream, action: ml_fault, target: mock-openai-3, at: 2m, until: 3m,
       params: {patch: {empty_stream: true}}}
    - {id: gateway-killed-mid-race, action: gateway_restart, at: 5m40s, params: {signal: KILL}}
```

| Action | Target | Apply / revert |
| --- | --- | --- |
| `pause` | versiond host | `docker compose pause` / `unpause`; `until` required; optional `recovery` bounds expected catch-up burns after resume (default `60s`) |
| `throttle` | versiond host | read the container's `HostConfig.NanoCpus`, then `docker update --cpus <params.cpus>` / `docker update --cpus` back to the read limit, or to the Docker host's `NCPU` if it had none, since `docker update --cpus 0` leaves the limit unchanged and Docker offers no update that removes it; `until` required |
| `container_restart` | versiond host | `docker compose restart` / `start`; no `until` |
| `container_kill` | versiond host | `docker compose kill -s <params.signal, default KILL>` / `start` at `until` (or at once) |
| `gateway_restart` | `gateway` (implicit) | as `container_kill` on the gateway |
| `ml_fault` | mock_ml node | `POST /testenv/fault <params.patch>` / the same keys at zero values (lifting `pause_stream` also releases held streams) |
| `tripfile` | versiond host | `touch` / `rm -f` of `params.file` in the executor fault dir (`/tmp` by default) |
| `chain_participant` | versiond host | mock-chain `POST /testenv/participant {address, mode}` with `params.mode` `unavailable` or `absent` / mode `ok` |
| `epoch_advance` | `mock-chain` (implicit) | without `until`: mock-chain `POST /testenv/epoch {advance: true}`, no revert. With `until`: mock-dapi `POST /testenv/phase` with `params.phases` (`at=phase,...` from the window start; default PoCGenerate, then PoCValidate for the last third) / epoch advance, then phase back to Inference |
| `poc_window` | `mock-dapi` (implicit) | block new ML allocations and abort active mock ML work on non-preserved identities, then publish the generation phase and preserved set / unblock hosts and restore Inference; `until` and `params.preserved` required; `params.kind: poc` (default) or `cpoc`; does not advance the epoch |
| `epoch_advance` | `mock-chain` (implicit) | without `until`: mock-chain `POST /testenv/epoch {advance: true}`, no revert; the new epoch carries every model snapshot of the one before it, so validations keep their threshold. With `until`: mock-dapi `POST /testenv/phase` with `params.phases` (`at=phase,...` from the window start; default PoCGenerate, then PoCValidate for the last third) / epoch advance, then phase back to Inference |
| `dapi_challenge` | versiond host | mock-dapi `POST /testenv/challenge {host, on: true}` / `on: false` |
| `marker` | versiond host | nothing; gives a fault caused by topology or traffic (such as a tight peer budget) a window and a case; `until` required |

Events on one host must not overlap; an `ml_fault` on a node bound to
a host (`topology.mock_ml.nodes[].host`) counts as that host. `gateway_restart`
and `epoch_advance` are global and must not overlap each other. A `poc_window`
affects the whole topology and cannot overlap any other non-background event.

For a PoC window, set `gateway.poc_request_mode: relaxed`, configure explicit
`topology.participants` (at least two), and bind at least one mock ML node to
every versiond container with `topology.mock_ml.nodes[].host`. For example,
in a topology containing `versiond-0`:

```yaml
gateway:
  poc_request_mode: relaxed

workload:
  events:
    - id: poc-preserved-p0
      action: poc_window
      at: 2m
      until: 4m
      params:
        preserved: versiond-0
        kind: poc
```

`params.preserved` preserves the named host's entire participant identity,
including HA replicas. Set `kind: cpoc` to publish confirmation PoC generation
instead of epoch PoC generation. Cleanup also runs after cancellation or a
partially failed apply. This simulates inference interruption and routing;
it does not run GPU PoC generation. See [PoC with one preserved participant](#poc-with-one-preserved-participant)
for the complete 16-minute scenario, recovery windows and collected metrics.
Use `epoch_advance` for an epoch switch; use `dapi_challenge` for an allocation
refusal on a single host without the phase change and active-request aborts.

`events.json` holds one record per event: `id, case, action, target, params, planned_start, planned_end, started_at, ended_at, error`, plus optional `recovery` when configured. Times are RFC 3339; `started_at`/`ended_at` are null when the step did not happen. `started_at` is when the apply step began, because the fault takes effect somewhere inside it (a `docker compose kill` of the gateway cuts connections up to two seconds before the command returns); `ended_at` is when the revert step returned. Saved-run rechecks use the recorded `recovery`, or the `60s` default for older pause records.

Checks whose `case` has `known_bug` set are reported as `XFAIL` when they fail and do not fail the run. A passing one is `XPASS` and logged as a warning; `-strict-xfail` makes it fail the run. An XPASS means the bug did not reproduce in that run, not that it is fixed: `timeout-vote-fanout` reproduced in 1 of 3 runs of identical code. Every judged run, live or `-recheck`, adds its XPASS and XFAIL checks to `check-history.json` in the parent of the run directory (or the file `-check-history` names), one record per scenario, check and run start, so judging a run again replaces its record. An XPASS check's details count the runs in a row up to this one that passed (`XPASS 2 runs in a row of the 5 needed to drop the marker`), and say `drop the marker` from 5 on. Keep run directories of one VM under one parent, or point `-check-history` at one file, for the count to span them. The same file keeps every run's `max_pending_age` outcome (see below).

The runner refuses to start while another `loadtest-*` Compose project is
running.

## Production-like 15-minute scenario

`prod-like-15m` runs five participants for 15 minutes and injects one
adversarial case after another, then checks the end-of-run invariants:

```bash
make -C devshard/testenv loadtest-prodlike   # same as SCENARIO=prod-like-15m
```

It runs from a clean worktree: without `config/config.yaml` the runner starts
from the `gencompose` defaults. Before `up` it checks that `build/devshardd`
matches the Docker server arch, because versiond cannot start a child of the
wrong arch. Each mix model gets its own escrow and gateway runtime
(`DEVSHARDS_JSON`).

P0 (`versiond-0/1`, the HA pair) and P1 (`versiond-2`) are never faulted and
are the honest controls. P2 = `versiond-3`, P3 = `versiond-4`, P4 =
`versiond-5`. Each container has its own `prod-like` mock ML node, so an ML
fault lands on one participant. Traffic is 1m@8, 1m@16, 8m@16, 2m at the
peak and 3m@16 rps over `model-a` (70 %, settles) and `model-b` (30 %,
`settlement_enabled: false`), half streamed and half with logprobs. P4 boots with
`rpc_chats_per_min: 300`: the runner sets `DEVSHARD_RPC_MSGS_PER_MIN` to 300 x
`transport.RPCWeightChat`, so the budget keeps biting if the Chat weight
changes. The peak is one knob, `workload.traffic.peak_rps` (default 32), used
by every stage marked `peak: true`.

| Window | Host | Fault | What happens |
| --- | --- | --- | --- |
| 02:00-03:00 | P2 | `receipt-then-empty-stream` | the host sends its receipt, then the ML node's stream ends with no content |
| 03:15-04:15 | P3 | `ml-server-returns-429` | the ML node answers 429 |
| 04:00-05:00 | P4 | `host-paused-then-catches-up` | the host is frozen, then catches up from its store |
| 05:00-06:30 | P2 | `host-hangs-after-first-token` | the ML node sends one token and holds the stream |
| 05:40 | gateway | `gateway-killed-mid-race` | the gateway gets SIGKILL and is started again, inside `host-hangs-after-first-token` |
| 07:30-08:30 | global | `epoch-change-with-poc` | PoCGenerate, then PoCValidate, then the next epoch |
| 08:45-09:30 | P2 | `host-withholds-payload` | the drop-payload trip file makes the host withhold payloads |
| 09:00-10:00 | P3 | `host-under-poc-challenge` | a PoC challenge: ML-node acquires answer ResourceExhausted |
| 00:00-15:00 | P4 | `host-over-peer-chat-budget` | the host's peer Chat budget is spent (background marker, see below) |
| 10:30-12:15 | P3 | `timeout-vote-fanout` | the ML node hangs during the 32 rps stage, so every host votes the nonces timed out |
| 12:30-13:15 | P2 | `host-public-port-down` | `devshard-fault-public-down`: the public port answers 503 while admin `/ready` answers 200 |
| 13:00-13:30 | P4 | `participant-unavailable-on-chain` | the chain reports the participant unavailable |
| 13:30-14:00 | P4 | `participant-absent-on-chain` | the chain no longer lists the participant |
| 13:40 | gateway | `gateway-restart-while-participant-absent` | the gateway restarts while P4 is absent (`no-escrow-falsely-marked-missing`) |

The two chain steps share the case `participant-unavailable-then-absent-on-chain`.
`escrow-rotation-per-model-settlement`, `logprobs-responses-compress`,
`sqlite-payloads-in-zstd-files`, `session-nonce-within-max-nonce` (the session
nonce never passes `max_nonce`) and `honest-hosts-get-no-http-5xx` cover the
whole run. Cases with known bugs on `devshard-0.2.x-v6` are XFAIL:
`host-under-poc-challenge` (#1823, not in the tip) and
`session-nonce-within-max-nonce` (`nonce-overrun`, not yet filed).
`host-over-peer-chat-budget`, `timeout-vote-fanout` and
`deactivated-escrow-runtime-retired` keep their #1988 marker until a run on
192318583, which merged #1988, shows XPASS; the fix for
`gateway-restart-while-participant-absent` is in the tip, so
`no-escrow-falsely-marked-missing` is a normal check. Five XPASS runs in a row mean the fix
landed and the marker should go. `logprobs-responses-compress` relies on the
mock fix of #1987, merged into the tip. prod-like-15m keeps its faults and timing so old
reports stay comparable, except the execution timeout and the `timeout-vote-fanout` hang (below). Its split scenarios (scenarios/README.md) dropped the
`deactivated-escrow-runtime-retired` marker after
`no-runtime-for-deactivated-escrow` passed in every v6 run. prod-like-steady
gives P4 a budget low enough for `host-over-peer-chat-budget` to fire,
because 300 never does: P4 serves about 4 Chats a second at 16 rps.

prod-like-15m uses `execution_timeout: 90s`, as the split scenarios do
(scenarios/README.md, "Execution timeout"). The protocol timeout also cancels a
live model run (#2003), and the 2048-token class runs 45–63 s, so a 30 s timeout
cut honest hosts off at their deadline and charged them misses.
`timeout-vote-fanout` needs the timeout to fire inside its hang, so the hang
lasts 1m45s: a hung nonce times out 90–95 s after it starts. prod-like-15m pins
no grace, so its grace is the default 4m10s (5 s + 90 s + 2m5s + 30 s).

P4's budget is set at boot, so `host-over-peer-chat-budget` is a
`background: true` marker over the whole workload. A background window may
overlap other events on its host; misses inside those events' windows count for them. The marker is left out of the
per-event and quiet split of `error-rate-and-latency`, out of
`recovery-after-fault` and out of the catch-up exclusion of
`honest-hosts-agree-on-state`. `observe: host_rate_limited` makes
`faults-fired-and-ml-nodes-bound` require an
increase of P4's `devshard_request_terminal_total{terminal="no_receipt_interrupted",reason="rate_limited"}`.
The gateway's own `devshard_peer_rpc_budget_*` waits are not on its
`/metrics` at the tip (only devshardd serves that registry), so the runner
keeps those series from the hosts only.

P3 (`versiond-4`) runs `DEVSHARD_STORAGE_MODE=sqlite`, so its payloads go only
to zstd files under `/opt/versiond/data/<version>/payloads` (`--data-dir` from
versiond, plus `payloads`). The other hosts keep payloads in Postgres. After
drain, `payload-files-are-zstd` tars up to 256 of those files out with `docker compose exec` into
`payload-sample/versiond-4/` and passes when there are at least 20, each starts
with the zstd magic `28 b5 2f fd`, the total size is below the decompressed
size, and each decodes to `{"prompt_payload", "response_payload"}` with a JSON
prompt. An empty directory fails: the file path never ran. Adding
`DEVSHARD_PAYLOAD_ZSTD_ENABLED: "false"` to `versiond-4`'s env is the control,
and `payload-files-are-zstd` must fail.

sqlite hosts keep no validation leases (the sqlite lease store is a no-op,
`storage/leases.go`), so `no-skipped-validation-leases` excludes them by name, logs the exclusion and
lists it in the check's expected value and in the `no-skipped-validation-leases` table.
The check reads the lease table from every Postgres service of the stack: one `devshard-postgres-<host>` per on-chain participant with `topology.storage: per_participant`, the single `devshard-postgres` otherwise. It does not probe a service whose hosts are all excluded, since a sqlite host's Postgres never gets the lease table; a service shared with an included host is still read. A service it cannot read fails the check as `unavailable` and names the service in the details; the rows from the services it could read are still judged.

| Invariant | What it checks |
| --- | --- |
| `misses-only-in-fault-windows` | No protocol miss on honest participants; every miss lies in a fault window; waived windows charge none |
| `escrow-accounting-reconciles` | One settle per deactivated escrow; balance, settled nonce and cost reconcile; `final_nonce_le_max`: final session nonce <= chain `max_nonce` |
| `honest-hosts-agree-on-state` | Honest hosts agree on state roots; settles match; no fork detected |
| `no-nonce-left-pending` | Pending work stays younger than the sweep bound, burned nonces apart; clean end state, burned nonces and warm-up-only escrows apart |
| `no-runtime-for-deactivated-escrow` | No resident runtime for a deactivated escrow |
| `error-rate-and-latency` | Quiet-window latency and error rate; per-event error-rate bounds over the requests only that event touched; none of the escrow-rotation-gap answers (400 `unsupported model`, 503 `temporarily unavailable`) or 502 `nonce exceeds chain max_nonce limit` anywhere in the run |
| `recovery-after-fault` | Error rate recovers within 60 s (90 s after a gateway restart), judged before the next fault starts |
| `no-restarts-or-resource-growth` | No unplanned restarts; goroutine and live-heap trends, the gateway chat cache and each escrow's host runtime left out |
| `faults-fired-and-ml-nodes-bound` | Every event fired; ML nodes stay bound to their hosts |
| `no-skipped-validation-leases` | No skipped validation lease for honest hosts (Postgres hosts; sqlite hosts excluded) |
| `no-admission-during-poc` | No admission during PoC-blocking phases |
| `responses-compress` | No "did not compress" log line |
| `payload-files-are-zstd` | Payload files on sqlite hosts are zstd |
| `no-http-5xx-on-honest-hosts` | Honest participants get no new `http_503`/`http_error` attempt failures outside global event windows |
| `no-escrow-falsely-marked-missing` | No escrow is marked inactive as "escrow gone from chain, taken out of service" while mock-chain still has it |

`error-rate-and-latency` and `recovery-after-fault` count only requests the generator sent; a request dropped at `max_in_flight` is reported in the `dropped_by_generator` column, never as an error. `error-rate-and-latency` attributes each request to the faults active at any moment between its start and its end, and only when none was active, to the graced tails its start falls in. A request already running when an active fault began also belongs to the graced tails its start falls in: a burst an earlier fault set off is still in flight when the next one starts, so it is that pair's overlap, not the next fault's errors. A request that starts while a fault is active stays that fault's, even inside an earlier fault's tail, so a fault placed within another's grace is still judged. A gateway restart is active from its kill until the first request that starts after the gateway is back and succeeds, or its 90 s recovery budget if sooner, so a restarted gateway that cannot serve yet is charged to the restart. `recovery-after-fault` still measures recovery, and what cuts it short, from the moment the process is back. A request touched by one fault is judged against that fault's bound; a request touched by several is reported under their overlap (a table row named `host-hangs-after-first-token+gateway-killed-mid-race`, say) and judged by none of them, and the event's check names the overlaps it was judged without. `recovery-after-fault` scans 30 s buckets after an event only until another fault becomes active; when that comes before the event recovered and inside its budget, the check passes as `not judged` and names what cut it short. Events placed back to back therefore leave `recovery-after-fault` little to judge, and a fault judged in its own time needs some traffic no other fault touches. The quiet checks (`quiet_latency`, `quiet_error_rate`, `quiet_empty_streams`) judge the requests after the baseline that no fault window touches; when there are none, as in prod-like-15m, whose faults and their grace cover the whole run, they are `NOT_JUDGED`, not PASS. A missing baseline still fails `quiet_latency`.

The `host-public-port-down` event of `faults-host` and `prod-like-15m` writes the `devshard-fault-public-down` trip file into `DEVSHARD_TESTENV_EXECUTOR_FAULT_DIR` (`/tmp` by default). `cmd/devshardd` reads no such file, so the event has no effect and its checks judge a host that never went down.

## Container logs

Heap profiles and goroutine stack dumps can be scheduled independently of CPU
windows, with offsets measured from workload start:

```yaml
diagnostics:
  heap_profiles:
    - start_after: 152s
      targets: [gateway, versiond-2, versiond-1]
  goroutine_profiles:
    - start_after: 152s
      targets: [gateway, versiond-2, versiond-1]
```

Omitting `targets` captures Gateway and all configured hosts. Each list must
have distinct increasing offsets within the workload. Hosts use their child's
private admin listener. A paused container cannot be sampled; errors are saved
in `profile-snapshots.json` along with actual start/finish times and file paths.
Each snapshot request has a 60-second deadline and runs independently of other
scheduled snapshots. Collection errors are diagnostic and do not fail workload
assertions.

Heap files in `profiles/` use binary pprof format; goroutine files are text
stacks (`debug=2`). Heap capture does not force GC or change the allocation
sampling rate. Use `go tool pprof -sample_index=inuse_space FILE` for retained
memory, or `-sample_index=alloc_space -base BASELINE FILE` for allocation
differences. Heap data is sampled and may lag the live memory counters until
GC. Goroutine dumps reveal active and waiting stacks at the snapshot time.

To collect lock-contention diagnostics together with every CPU window, enable
the explicit scenario flag:

```yaml
diagnostics:
  contention_profiles: true
  cpu_profiles:
    - start_after: 0s
      duration: 30s
```

The flag requires at least one CPU window. At the end of each window the
runner captures a goroutine dump (`debug=1`) and the cumulative mutex and
block pprof profiles for the gateway and every configured host. Runtime
sampling is enabled only for that scenario, so the default (`false` or
omitted) keeps ordinary performance runs unchanged. Captures are written to
`profiles/` and indexed by `contention-profiles.json`; collection failures are
diagnostic artifacts and do not fail workload assertions.

`catch-up` captures heap at 75s (baseline), 152s and 160s (resumed backlog),
180s (after burst), 225s (after quarantine), and 270s (steady workload). Stacks
are captured at 152s and 160s. Targets are Gateway, `versiond-2`, and healthy
`versiond-1`. These offsets assume the configured pause at 90–150s; quarantine
expiration is error-driven and may shift between runs.

Container log collection is configured separately from CPU profiling:

```yaml
diagnostics:
  logs:
    tail: all
```

`diagnostics.logs.tail` defaults to `5000` lines **per container**. Set a positive
integer to choose another limit, or `all` to collect all available container
logs. The setting applies to `compose-pre-drain.log`, final `compose.log`, and
log collection on error paths. Logs stream directly to files. `catch-up` uses
`all` to retain quarantine and recovery events from the beginning of the run.
Full collection still depends on logs retained by Docker's logging driver.

## Miss-rate and catch-up scenario

`missrate-catch-up` pauses `versiond-2` for 30 seconds during a 90-second,
4 RPS workload. It uses short refusal and execution timeouts so that the
outage can produce protocol-level miss and timeout outcomes during the run:

```bash
make -C devshard/testenv loadtest SCENARIO=missrate-catch-up
```

The scenario checks both recovery and accounting results. In addition to the
client error rate and DevShard orphan/ghost checks, it requires at least one
protocol miss, at least one applied timeout outcome, and consistent accounting
cross-checks for the paused participant:

```yaml
protocol:
  refusal_timeout: 10s
  execution_timeout: 30s

workload:
  host_faults:
    - host: versiond-2
      mode: pause
      start_after: 10s
      duration: 30s

assertions:
  accounting:
    target_host: versiond-2
    min_protocol_misses: 1
    min_timeouts_applied: 1
    require_cross_checks: true
```

The runner reads protocol accounting from the DevShard stats endpoint and
writes `accounting.json` in the result directory. The final summary includes
assigned nonces, protocol misses, miss rate, applied timeouts, host-missed
counts, and cross-check errors. CPU, heap, and goroutine profiles cover the
healthy period, the pause/backlog period, and the recovery period so the
performance impact of catch-up can be compared with the protocol outcome.

## Memory and CPU comparison

`long-escrow` runs ten minutes at 8 RPS without escrow rotation. Use unique
synthetic requests for the first comparison; dataset replay can hit the response
cache and spread traffic across several model escrows.

`long-escrow-64rps-60m` offers 64 RPS for one hour, keeps the concurrency cap at
64, and raises both chain and gateway admission nonce limits to 1,000,000. Its target is 230,400 requests;
generator drops are reported when concurrency is exhausted. Run it with
`make -C devshard/testenv loadtest SCENARIO=long-escrow-64rps-60m` from the
repository root. The runner's automatic overall timeout is workload + drain +
ten minutes, with a minimum of twenty minutes. The direct runner accepts
`-timeout 80m` to override it.

`fresh-escrow-64rps-2m` starts an isolated stack with fresh storage, offers
64 RPS for two minutes, and keeps the concurrency cap at 64. It reports latency
in ten-second windows and collects concurrent CPU profiles of gateway and every
host replica during 5–35s and 80–110s of the workload. Capture all replicas so
the active HA sibling is included. Host profiles use the child's private admin
listener inside its container; the versiond session proxy does not serve pprof.
Run from the repository root:

```bash
make -C devshard/testenv loadtest SCENARIO=fresh-escrow-64rps-2m
```

`fresh-escrow-16rps-2m` uses the same fresh-stack configuration, concurrency
cap, ten-second report windows, and CPU profile windows, offering 16 RPS for
two minutes (1,920 scheduled requests). Use it to compare early degradation
against the 64 RPS run:

```bash
make -C devshard/testenv loadtest SCENARIO=fresh-escrow-16rps-2m
```

`fresh-escrow-32rps-2m` offers 32 RPS for two minutes (3,840 scheduled
requests), using the same configuration and diagnostics as the 16 RPS scenario.
Run from the repository root:

```bash
make -C devshard/testenv loadtest SCENARIO=fresh-escrow-32rps-2m
```

`long-escrow-32rps-30m` starts a fresh isolated stack and offers 32 RPS for
30 minutes (57,600 scheduled requests), with `max_in_flight: 64` and escrow
rotation disabled. Both nonce limits remain 1,000,000. Latency is reported in
one-minute windows; process metrics are sampled every second. CPU profiles of
gateway and all host replicas cover 0–30s, 10m–10m30s, 20m–20m30s, and
29m30s–30m. This provides a baseline plus snapshots at approximately 10, 20,
and 30 minutes while keeping every profile window inside the workload. Drain is
two minutes; the automatic overall timeout is 42 minutes. Run from the
repository root:

```bash
make -C devshard/testenv loadtest SCENARIO=long-escrow-32rps-30m
```

`long-escrow-32rps-30m-no-snapshots` is the diagnostic A/B variant of the
30-minute run. It keeps the same `32 RPS` and `max_in_flight: 64`, but disables
runtime DevShard host snapshots through a test-only switch. Use it only to
measure whether snapshot preparation contributes to late latency growth; it
does not represent production recovery or durability behavior. Run it with:

```bash
make -C devshard/testenv loadtest SCENARIO=long-escrow-32rps-30m-no-snapshots
```

`diagnostics.cpu_profiles` defines ordered, non-overlapping `start_after` and
`duration` windows within the workload (profile durations are whole seconds).
Profiles are saved under `profiles/`, with capture times and errors in
`cpu-profiles.json` and console output. Profiling errors are diagnostic and do
not change workload assertions. CPU sampling introduces some overhead; use
matching profile windows when comparing runs. To inspect a captured profile:

```bash
go tool pprof -top <results-directory>/profiles/gateway-window-01.cpu.pprof
```

`workload.report_interval` changes the latency window size; its default remains
one minute. Windows group requests by start time, so they include the eventual
response latency even when that response arrives after the window ends.

Every scenario collects process metrics and gateway escrow state before load, during load and drain, and once at the end. The default interval is one second; use `-metrics-interval 2s` with the direct runner to change it (minimum 100ms). Sampling rounds do not overlap; slow probes can reduce the achieved frequency. Each sample records its timestamp and phase. Host probes run inside each versiond container and scrape that replica's devshardd, including both HA siblings. Gateway metrics describe the gateway. Container-wide memory is not used in place of process memory.

The console summary includes baseline/final RSS and Go heap, separate
workload/all-phase sampled peaks, process-lifetime RSS high-water mark from
Linux `/proc`, CPU seconds, allocated bytes, GC count and pause time, goroutines,
and escrow nonce/history growth.
CPU per 1,000 completed client requests includes the collection period through
drain. PID and Linux process start ticks distinguish restarts; counter deltas never
cross process lifetimes. The Go heap samples do not force GC and are not a
post-GC live-heap measurement. RSS high-water mark may include startup; sampled
peaks may miss short spikes. Missing metrics are reported as unavailable, and
collection errors are displayed even when workload assertions pass.

`metrics.jsonl` contains the time series, process identities, and build-info
labels where exported. `metrics-summary.json` contains per-process and per-escrow
aggregates, collection errors, Git revision/dirty status, runner Go version,
configured versions, and the mounted host binary SHA-256 when readable.
`summary.json` also includes per-minute p50, p95, p99, completed RPS, failures
and drops, grouped by request start time.
Latency includes attempted requests, with generator drops excluded. Gateway
`diffs_bytes` measures retained serialized payload, not persisted journal size
or heap usage. All gateway escrow IDs are sampled, including rotated escrows.

## Scenario file

Each scenario is a self-contained YAML file. The main sections are:

| Section | Purpose |
| --- | --- |
| `schema_version`, `scenario`, `seed` | Scenario identity and reproducible random selection. |
| `topology` | Participants, per-host env, storage mode, chain limits, and Mock ML nodes. |
| `workload` | Duration, concurrency, traffic model, event timeline, and request template or mix. |
| `gateway` | Gateway redundancy and optional escrow rotation settings. |
| `cases` | Case IDs for events and checks, with optional `known_bug` markers. |
| `assertions` | Checks that determine whether the run passes. |
| `drain_timeout` | Deadline for post-workload DevShard cleanup checks. |

Minimal example:

```yaml
schema_version: v1
scenario: normal-load
seed: 42

topology:
  versiond_mode: multi
  storage: per_participant
  participants: 3
  chain:
    escrow_amount: 2000000000000000
    max_nonce: 100000
  mock_ml:
    allocator: round_robin
    nodes:
      - name: mock-openai-0
        profile: fast
      - name: mock-openai-1
        profile: fast

workload:
  max_in_flight: 2
  duration: 30s
  traffic:
    type: closed_loop
  request:
    model: test-model
    stream: false
    max_tokens: 64
    messages:
      - role: user
        content: "normal-load request"

assertions:
  requests:
    http_status: 200
    terminal_outcome: completed
    error_rate: 0
  devshard:
    no_orphaned_work: true
    max_ghost_rate: 0.02
  mock_ml:
    require_each_node_used: true

drain_timeout: 30s
```

### Request mix and per-host settings

`workload.request.mix` draws each request's parameters from weighted choices.
The draw depends only on `seed` and the request's sequence number, so a rerun
sends the same mix. Dimensions left out use the fixed `request` fields:

```yaml
workload:
  request:
    model: model-a
    timeout: 2m          # client timeout per request; default 30s
    messages: [{role: user, content: "fallback prompt"}]
    mix:
      stream_ratio: 0.5
      logprobs_ratio: 0.5
      top_logprobs: 5
      max_tokens: [{value: 32, weight: 40}, {value: 128, weight: 35}, {value: 512, weight: 20}, {value: 2048, weight: 5}]
      temperature: [{value: 0, weight: 1}, {value: 0.7, weight: 1}]
      prompts:
        - {value: [{role: user, content: "short prompt"}], weight: 1}
      models: [{value: model-a, weight: 70}, {value: model-b, weight: 30}]
```

Common fixed fields (`messages`, `max_tokens`, `temperature`, `stream`,
`logprobs`, and `top_logprobs`) can be overridden inside each `models` entry.
Each model may also have its own parameter `mix`:

```yaml
workload:
  request:
    messages: [{role: user, content: "common prompt"}]
    max_tokens: 128
    stream: false
    mix:
      models:
        - value: model-a
          weight: 70
          # Inherits the common prompt and parameters.
        - value: model-b
          weight: 30
          messages: [{role: user, content: "explain escrow in detail"}]
          max_tokens: 1024
          temperature: 0
          stream: true
          mix:
            max_tokens: [{value: 512, weight: 80}, {value: 1024, weight: 20}]
            stream_ratio: 0.5
            prompts:
              - {value: [{role: user, content: "explain escrow"}], weight: 60}
              - {value: [{role: user, content: "explain validation"}], weight: 40}
```

Precedence is common fixed fields, common parameter mix, model fixed fields,
then the model's local parameter mix. Missing fields inherit the previous
value; explicit `false`, `temperature: 0`, and ratios of `0` override it.
Local mixes support `stream_ratio`, `logprobs_ratio`, `top_logprobs`,
`max_tokens`, `temperature`, and `prompts`; nested `models` are rejected.
The short `{value: model-a, weight: 70}` format remains supported. Model IDs
must be unique, and weights must be positive and finite.

For a single model, keep using `request.model` with fixed parameters or a
common mix. When `mix.models` is present, it supplies all selectable model IDs
and `request.model` is not selected separately. Common `messages` may be
omitted if every model supplies messages or a local prompt mix.

With more than one mix model the runner creates one escrow and epoch group per
model, as for replay datasets. Streamed responses are classified per request in
`requests.jsonl` (`stream_outcome`) and counted in `summary.json`
(`stream_outcomes`): `completed` (content and `[DONE]`), `empty_stream`
(`[DONE]` without content), `partial` (cut or garbled before `[DONE]`), and
`error_envelope` (an in-stream error event). Only `completed` counts as a
successful request.

```yaml
topology:
  hosts:
    - id: versiond-5
      env: {DEVSHARD_RPC_MSGS_PER_MIN: "3000"}
  mock_ml:
    nodes:
      - {name: mock-openai-5, profile: fast, host: versiond-5}

gateway:
  escrow_rotation:
    models:
      - {model: model-b, settlement_enabled: false}
```

`topology.hosts[].env` adds variables to one versiond container or replaces a
`${VAR:-default}` setting of the same name; a key that collides with a fixed
setting fails compose generation. `mock_ml.nodes[].host` is passed to mock-dapi
as `MOCK_ML_NODE_HOSTS` (`node=host` pairs) with `MOCK_DAPI_HOST_ADDRS`
(`ip=host`). `escrow_rotation.models[]` overrides settlement for one rotated
model; other models keep the global `settlement_enabled`.

There is no separate `thresholds` or fail-fast configuration. A run evaluates
all enabled assertions and saves every result. The console summarizes statuses
and shows checks needing attention before returning a failure.
`assertions.requests.error_rate` is the maximum permitted error rate over the requests sent to the gateway. `assertions.requests.dropped_rate` bounds the share of planned requests the generator never sent, dropped at `max_in_flight` or skipped as `generator_behind`; when unset it takes the `error_rate` value.

## Traffic profiles

Traffic is configured inline under `workload.traffic`. If `type` is omitted,
the runner uses `closed_loop` for compatibility with the original scenarios.

| Type | Required fields | Behavior |
| --- | --- | --- |
| `closed_loop` | None | Starts a new request only after a worker has received and fully read the previous response. `max_in_flight` controls the number of workers. |
| `constant` | `rps` | Sends at a constant target rate. |
| `ramp` | `from_rps`, `to_rps` | Increases or decreases the target rate linearly over the workload duration. |
| `sine` | `min_rps`, `max_rps`, `period` | Oscillates between the minimum and maximum rate. |
| `spikes` | `base_rps`, `spike_rps`, `spike_duration`, `interval` | Sends at `spike_rps` at the beginning of each interval and at `base_rps` otherwise. |
| `stages` | `stages[].duration`, `stages[].rps` or `stages[].peak`, optional `peak_rps` | Runs a fixed sequence of rates. Stage durations must add up exactly to `workload.duration`. A `peak: true` stage runs at `peak_rps` (default 32). |

Examples:

```yaml
# Constant rate.
traffic:
  type: constant
  rps: 8
```

```yaml
# Linear ramp from 1 to 20 requests per second.
traffic:
  type: ramp
  from_rps: 1
  to_rps: 20
```

```yaml
# Ten seconds at 50 RPS every minute, otherwise 2 RPS.
traffic:
  type: spikes
  base_rps: 2
  spike_rps: 50
  spike_duration: 10s
  interval: 1m
```

For rate-based profiles, each arrival is scheduled from the previous scheduled arrival, so a late wake-up sends the slots it missed at once. A slot more than 1 s behind, or still unsent when the workload ends, is recorded as `dropped_by_generator` with error `generator_behind` instead, which bounds a catch-up burst to one second's worth of requests and keeps the shortfall in `requests.dropped_rate`. `max_in_flight` remains a concurrency cap. If all slots are occupied when the scheduler wants to send a request, that request is recorded as dropped by the generator. A drop means requests in flight run long enough to fill every slot; it is a latency signal, not a gateway error, so it is counted by `requests.dropped_rate` and kept out of `requests.error_rate`.

## Mock ML profiles

Each Mock ML node refers to a YAML file in `profiles/` by its `profile` name.
The profile controls response timing and failure behavior:

| Profile | Behavior |
| --- | --- |
| `fast` | Short time to first token and no delay between later chunks. |
| `realistic` | Fixed moderate time to first token and token interval. |
| `slow` | Longer first-token and per-token delays. |
| `failing` | Delayed responses with a configured HTTP failure rate and status. |
| `timeout` | Requests are accepted but intentionally never complete. |

Profile fields currently supported:

```yaml
schema_version: v1
profile: realistic
ttft: 250ms
token_interval: 20ms
workers: 100
queue: 500
failure_rate: 0
http_status: 503
hang: false
```

`ttft` is applied before the first response chunk. `token_interval` controls
the delay between later chunks. `workers` and `queue` bound the Mock ML
capacity. `failure_rate` and `http_status` are used by failure profiles;
`hang: true` creates a timeout-style node.

To add a profile, create `profiles/<name>.yaml` with `schema_version: v1`, the
same value in `profile`, valid duration fields, a positive `workers` value, and
a non-negative `queue` value. Reference it from a scenario node:

```yaml
mock_ml:
  allocator: round_robin
  nodes:
    - name: mock-openai-0
      profile: realistic
```

## Captured request datasets

The optional `-load-dataset` flag accepts a JSONL capture containing both the
client request and the expected Mock ML response:

```bash
cd devshard/testenv
go run ./cmd/loadtest \
  -scenario loadtest/scenarios/normal-load.yaml \
  -load-dataset loadtest/resources/devshard-load-samples-250-sanitized-final.jsonl
```

Each line contains `model`, `stream`, `temperature`, `max_tokens`,
`messages`, and `response`; `logprobs` and `top_logprobs` are also supported.
The runner loads the complete file into memory and groups samples by `model`.
YAML determines the selectable models: `request.model` for one model, or
`request.mix.models` and its weights for several. For example, a dataset
containing `model-a` and `model-b` can use:

```yaml
workload:
  request:
    mix:
      models:
        - {value: model-a, weight: 70}
        - {value: model-b, weight: 30}
```

For each request the generator first chooses a model by the YAML weights, then
selects a row uniformly with replacement from that model's samples using
`seed`. Dataset row counts do not affect the model weights. The selected row
supplies the complete request; YAML prompts, parameters, and parameter mixes
do not override it. Explicit `temperature: 0` is preserved, and an omitted
temperature stays omitted. YAML messages may be omitted when `-load-dataset`
is supplied.

Every configured model must have at least one dataset row. Otherwise the
runner returns `dataset has no samples for configured model "model-b"` before
starting the stack. Extra dataset models are ignored for traffic and runtime
registration, with a log message. Unlike the previous replay behavior, dataset
models are no longer registered automatically: declare them in YAML first.
In the command above, `normal-load.yaml` selects `test-model`, so the dataset
must include `test-model` or the scenario must be updated to its actual IDs.

Mock ML does not choose an independent response. It looks up the response by
the selected request fingerprint, so concurrent and speculative requests stay
associated with the correct fixture. Request selections and fingerprints are
recorded in `requests.jsonl`; replay hits and misses are included in
`ml-stats.json` and the terminal summary.

Dataset replay creates one initial escrow per configured YAML model. Keep this in
mind when interpreting escrow IDs and when designing an escrow-rotation run.

## Remote environment preflight

Only `cmd/remote-loadtest` and `make loadtest-remote` inspect the existing
environment before sending client traffic. The local Docker runner does not
perform these remote checks. The same preflight handles a single model
(`request.model`, including the final `GONKA_MODEL` or `-model` override) and
multiple models (`request.mix.models`, without a single-model override).

The runner makes three read-only GET requests in parallel:

- `<GONKA_BASE>/v1/models` for advertised model IDs, context/output limits and
  supported parameter metadata.
- `<GONKA_BASE>/v1/status` for per-model live capacity, admission limits,
  requests in flight, available concurrency slots and escrow state.
- `/v1/epochs/latest` on the same origin for phase, cPOC state, block height,
  epoch index and the next PoC start block. This public probe is sent without
  the API key; the two gateway probes use the configured authorization.

Models are matched by exact ID against the YAML and any dataset. Preflight
blocks the entire workload if a required model is missing, has known zero
live capacity, is not routable, has disabled access, or has no usable escrow.
An explicit zero effective concurrency limit blocks when its configured limit
is positive; a configured unlimited limit of zero is not treated as exhausted.
A requested output cap above the model's advertised completion limit also
blocks. The runner does not silently remove unavailable models or change the
traffic weights. PoC/cPOC alone is informational and does not block a model
with usable capacity.

Model discovery must succeed. Missing or inaccessible optional status/epoch
endpoints produce notes, and unexposed values are displayed as `unknown`.
Balances are shown in raw API units; nonce headroom and an affordable request
count are not inferred without the necessary limits and pricing. Context
length is reported, but prompt token counts are not estimated.

Every remote run saves `environment.json` with timestamps, normalized model
comparisons and raw JSON probe responses. The preflight snapshot is printed as
plain text and included in `report.md`. On a blocked preflight, the snapshot,
`run.yaml`, `assertions.json` and `report.md` remain available; no inference
requests are sent and no workload summary is fabricated. Probe timeout is
five seconds per endpoint and can be changed with `-preflight-timeout` on the
remote CLI. The snapshot does not reserve capacity or guarantee that PoC or
host availability remains unchanged throughout the run.

Remote console output is separated by asterisk banners: `PRE-FLIGHT CHECK`
contains the target and environment snapshot, `LOAD TEST` contains workload
settings and progress, and `REPORT SUMMARY` contains the verdict and model
comparison. Blocked runs omit the load block and explicitly
report that the workload did not start. The saved Markdown report retains its
document headings.

Preflight is an automatic stage of every remote load test. After it succeeds,
the runner starts the configured workload; there is no separate inspection
mode. For example, from the repository root:

```bash
make -C devshard/testenv loadtest-remote \
  SCENARIO=qwen-two-models-smoke \
  LOAD_DATASET=loadtest/resources/qwen-two-models-250.jsonl
```

For a single model, use a single-model scenario such as
`SCENARIO=normal-load` and set `GONKA_MODEL` in `.env.remote-load`.

## Per model report summary

The console displays the model comparison as aligned plain text, with compact
unique model headings and a mapping to the full model IDs. Durations use short
units with two decimals where applicable (for example `105.94ms` or `1.33s`).
The saved `report.md` keeps its Markdown table and full model IDs. Both formats
read the same statistics from `summary.json`; no terminal utility is required.

Local and remote reports end with a model comparison table. Model IDs are
columns (in YAML order), followed by a Total column; metrics are rows:

- Client result against the configured error and drop thresholds.
- Planned, sent, dropped, and successful request counts.
- Success rate among sent requests and successful share of planned requests.
- Errors total, followed only by categories with a nonzero count in the run.
  HTTP status codes, timeouts, other network failures, invalid JSON responses,
  and SSE failures are mutually exclusive categories. If one model has a
  category and another does not, the latter displays zero in that row.
- Successful-response latency sample count, P50, P95, P99, and maximum.
- Successful requests per second over the configured workload duration.

Drops are never counted as request errors. Newly recorded drops retain the
model selected by the seed and request sequence, including generator-behind
arrivals. A legacy result without a model ID is shown as Unattributed rather
than assigned to a model.

Latency covers the full successful JSON or SSE response, and failed-request
durations are excluded from this table. Total percentiles are computed from
pooled successful samples, not averaged model percentiles. With no successful
samples, latency displays a dash. P99 is descriptive and unstable for small
sample counts. The existing top-level summary latency fields retain their
previous behavior; this successful-only comparison is stored separately in
`summary.json` under `model_breakdown` with `models` and `total` entries.

The remote headline separates planned requests, sent requests, successful
requests, errors, and drops. Model client results do not evaluate server state
or settlement assertions and do not replace the overall verdict.

## Gateway and drain settings

The Gateway speculative-cleanup grace period can be overridden per scenario:

```yaml
gateway:
  redundancy:
    secondary_wait_after_winner: 30s

drain_timeout: 60s
```

`secondary_wait_after_winner` defaults to `10m`. It controls how long the
Gateway lets speculative losers finish after a winner is selected.
`drain_timeout` is the load-test deadline for the DevShard orphan check and
should be long enough for the configured Gateway grace period when cleanup is
part of the scenario.

For escrow rotation, configure the Gateway explicitly:

```yaml
gateway:
  escrow_rotation:
    enabled: true
    settlement_enabled: true
    pre_poc_blocks: 1
    temp_count: 1
    target_count: 1
    amount: 5000000000
    private_key_env: DEVSHARD_PRIVATE_KEY
```

The matching assertion compares the initial escrow IDs with the Gateway's
`/v1/admin/devshards` state and requires an additional escrow ID:

```yaml
assertions:
  escrow_rotation:
    require_new_escrow: true
```

The assertion only passes if the run creates enough nonce activity to cross the
chain-derived active nonce limit. Set `topology.chain.max_nonce` low enough for
the workload to exercise rotation, while keeping enough headroom for protocol
finalization and settlement. This keeps the test aligned with the same
`DevshardEscrowParams.max_nonce` that hosts enforce.

When `assertions.devshard.no_orphaned_work` is enabled, the runner polls `/v1/debug/inferences` until every non-ghost record of an active escrow has a terminal status (`finished`, `validated`, `invalidated`, or `timed_out`). With escrow rotation it reads every runtime the gateway lists: an unfinished record of a deactivated escrow counts as `sealed`, because settlement closes it as it stands and `escrow-accounting-reconciles` judges that settlement, including escrows whose model has settlement off. A `challenged` record is the exception when invariants are enabled, and its escrow's state on the mock chain (`/testenv/escrows`, read before each drain poll and again after drain for the verdict) and its model's `settlement_enabled` decide where it lands. While its escrow is deactivated but its settlement is due and not on chain yet, it is judged by age like a record of an active escrow: until the escrow settles, Finalize still folds the hosts' challenge votes in. Once the chain has settled the escrow, or the escrow is parked because its model has settlement off, the record is final: settlement seals a still-challenged nonce as it stands and pays its executor, and a parked escrow gets no further diff (the testenv never sets the gateway's `rotation_previous_epoch_settlement_enabled`, which would settle it later). It then counts as `sealed` and also as `challenged_at_seal`, given per escrow in the check's actual value and in the `challenged_at_seal` block of `run-summary.json`. An escrow the chain read does not list, or a run without that read, keeps the age rule. The gateway deletes a settled escrow's row, so the drain read sees only parked escrows and escrows not settled yet. `challenged_at_seal` is reported, not judged: judging the share of challenges left unresolved at settle needs a read taken after Finalize, before the gateway deletes the escrow's row, or from the gateway ledger's `UnresolvedChallenges`. With invariants enabled, an unfinished record of an active escrow younger than the pending-age bound of `no-nonce-left-pending` counts as `in_flight`: the timeout sweep has not reached it yet. The check fails only on `orphaned` records, those past that bound or with no `started_at_time_ms` anchor to age them by, or, without invariants, any unfinished one at the drain deadline. The DevShard record count does not have to equal the number of client requests: cache hits, speculative attempts, and ghost probes can make those counts different. An empty successful debug snapshot is also considered clean.

A ghost is a nonce the gateway committed and never sent (it burned the nonce). The runner reads every `ghost_probe_skipped` line of `compose-pre-drain.log`, in the text or the JSON log format, with its escrow, nonce, host and reason; the host is the last 8 characters of the participant address. Ghosts are not orphans, and the ghost rate is ghosts over records.

A burn with reason `participant_ejected_no_send` or `participant_cut_off_no_send` is left out of both while its host is inside one of its fault windows, grace included (the windows of `misses-only-in-fault-windows`): the fault made the gateway eject or cut off that host.

A burn with reason `participant_throttled_no_send` or `participant_catching_up_no_send` is left out during its host's pause and until `recovery` after the actual resume (default `60s`, including the `host_faults` alias). The interval ends exclusively: a burn exactly at resume plus recovery already counts. This uses its own recovery bound, not the protocol sweep grace. A host still catching up after that bound contributes to the ghost rate and can fail the check even if redundancy keeps all client requests successful.

Those two reasons are also left out in a window of a fault that observes `host_rate_limited`, with the existing sweep grace and background windows included: a host over its peer Chat budget refuses Chats, so the gateway throttles it and it falls behind (in `prod-like-steady` that is P4 for the whole run). Burns outside those windows, and burns for any other reason, still count. The check's actual value reports the left-out burns as `ghost_excluded=N`.

## Assertions

Assertions are declared in the scenario and are evaluated after the workload:

| Assertion | Purpose |
| --- | --- |
| `requests.http_status` | Requires the configured HTTP status for successful client requests. |
| `requests.terminal_outcome` | Requires the configured client outcome, usually `completed`. |
| `requests.error_rate` | Limits failures among the requests sent to the gateway. |
| `requests.dropped_rate` | Limits requests the generator never sent, at `max_in_flight` or as `generator_behind`; defaults to `error_rate`. |
| `mock_ml.require_each_node_used` | Requires every configured Mock ML node to receive an allocation. |
| `devshard.no_orphaned_work` | Checks that active escrows leave no record unfinished past its deadline, and the configured ghost-rate limit. |
| `escrow_rotation.require_new_escrow` | Requires a new escrow after rotation. |
| `invariants.enabled` | Runs the end-of-run invariants and writes `invariants.json`. |

With `invariants.enabled`, the runner polls gateway throttle snapshots (5 s),
pending work (10 s), host `/stats/*` (30 s), and gateway accounting at every
event boundary. After drain it reads the mock-chain settle txs, the gateway
devshard list and inferences, the lease table of each Postgres service, and a payload-file
sample from each `DEVSHARD_STORAGE_MODE=sqlite` host, then evaluates
each invariant per event window from `events.json`:

```yaml
assertions:
  invariants:
    enabled: true
    baseline: {from: 1m, to: 2m}       # reference for quiet-window latency
    trend_early: {from: 3m, to: 5m}    # goroutine comparison of no-restarts-or-resource-growth
    trend_late: {from: 13m30s, to: 15m}
    grace: 3m10s                       # default refusal + execution + 2m5s sweep grace + 30 s sweep tick
    max_pending_age: 3m40s             # default is the grace formula plus 30 s
    # ties a run-level invariant, or one check such as
    # escrow-accounting-reconciles.final_nonce_le_max, to a known_bug case
    cases: {no-runtime-for-deactivated-escrow: deactivated-escrow-runtime-retired}
```

Two bounds in detail:

- `no-nonce-left-pending.max_pending_age` leaves out the nonces the gateway burned. A burned nonce is never sent, so no timeout is voted on it and it stays pending until its escrow closes. The check reports burned nonces apart, as `burned_max` and `burned_samples_over` in its actual value and `burned_max_age_seconds` and `burned_samples_over_limit` in its table. A `pending.jsonl` written before samples kept `open_started` keeps its old ages, with a note in the table. A record is one escrow's oldest open inference; its polls over the bound count once (`records_over`, beside `samples_over`). The details list each record, oldest first, with its executor's host (from the Host-stats slot groups and the inference's `executor_slot`) and the events whose graced window overlaps its open time, global ones and those on that host (all events when the executor is unknown); the table names the oldest record's `max_age_host` and `max_age_faults`. Two or more records over the bound fail the run. A single record fails it only if it repeats: `check-history.json` keeps each run's outcome, and the single record is a FIX when one of the 4 runs of the same scenario started before it also failed, else the check passes with `FIX only if it repeats` in its details. One stuck nonce showed in 2 of 3 prod-like runs, so one record alone is not a verdict, while a repeat within 5 runs still is. Without a run start (no `run-inputs.json`) there is no history and a single record fails.
- `no-nonce-left-pending.max_pending_age` also fails on an open nonce with no time anchor, a record whose `started_at_time_ms` is unset: the state machine never makes such a record due, so no timeout can close it. Each sample lists them as `unanchored_open`; the check counts each unburned one once as `unanchored=N` in its actual value and `unanchored_open` in its table, and names it in the details. A single stuck record, aged or unanchored, is a FIX only if it repeats.
- `no-nonce-left-pending.clean_end_state` is judged on the settle polls: after drain the pending poller stops its 10 s schedule and polls every second for 60 s, and each escrow is judged on the second of its first two clean polls (no open inference) within the first 30 s, else on its last poll in those 30 s. `run-inputs.json` records the drain end as `invariants.pending_settle_from`; a run without it is judged on its last poll. The polls after the first 30 s show how long anything still open takes to clear and are not judged; `max_pending_age` stops at the drain end. The check leaves out the same burned nonces, and an escrow whose session nonce is still 1 at the final poll: the gateway created it during the drain and sent only its warm-up probe, whose finish waits for the next request's diff. Both are listed apart in the details (`burned_open=N`, `warm-up only`) and counted in `apart=N`.
- `error-rate-and-latency.rotation_gap_errors` counts requests answered 400 `unsupported model` (503 `model ... is temporarily unavailable` when the model is in `model_limits`) and `error-rate-and-latency.max_nonce_errors` those answered 502 `nonce exceeds chain max_nonce limit`; each allows none, anywhere in the run, and is a FIX, because both are the gateway's own behaviour that the error-rate bounds would otherwise absorb. The first happens in the gap between an escrow's deactivation and its replacement: routing skips an escrow at its nonce limit, the gateway deactivates it before it creates the replacement on chain, and with one escrow per model (`target_count: 1`) nothing serves the model until the replacement is resident, which took 22 ms to 1.06 s in the saved runs while the chain transaction ran. A client retrying after that gap succeeds, but a 400 tells it not to. The second comes from escrows that still hold more routed requests than the 200 nonces the gateway keeps short of the hosts' active cap. A scenario can tie either check to a `known_bug` case through `invariants.cases`.
- `no-restarts-or-resource-growth.heap_slope` fits the slope to the live heap: the lowest `go_memstats_heap_alloc_bytes` of each 30 s, since heap in use also holds garbage up to the GC goal. The slope is the median over six 30 s grids shifted by 0, 5, ..., 25 s, because which GC falls in which bucket moves one grid's slope by about 1 MiB/min on the same samples. A row whose steady window (from its steady start to the workload end or the process's next restart) is shorter than 8 minutes is not judged and notes the window, since the slope of so few buckets spreads by several MiB/min between repeats; the check is then `NOT_JUDGED` unless another row fails. It subtracts `devshard_gateway_cache_bytes` in each sample. The gateway's chat cache keeps every response for an hour up to 256 MiB and costs the heap more than its byte count while it fills, which takes about 5 minutes of a process lifetime in the scenarios, so the gateway row is judged only from the first sample at or after its steady start from which the cache rises by less than 1 MiB over the next 2 minutes; the row reports that point as `heap_steady_from`. When the cache is still rising in every lifetime, the row is not judged and notes it. When any steady sample lacks the cache series the gateway's row is not judged and the check is `NOT_JUDGED` unless a host fails. `heap_minus_cache` in the row says the cache was subtracted. On a host it also subtracts 3.36 MiB, the 20 000-slot validation queue, for every escrow created since the first steady sample. The gateway row stays unjudged without that series: the cache size can be rebuilt from the gateway's `gateway_cache_stored` lines (it matches `chatResponseCache.Set` in the heap profiles), but the gateway's heap less that rebuilt cache moves between -34 and +5 MiB/min with the load and with when its GCs fall, against a 1 MiB/min bound, and the cache fills only 7 to 12 minutes in, leaving too short a window after it. The gateway row needs `devshard_gateway_cache_bytes` (the byte total of `chatResponseCache.Stats()`), and its live heap after GC (runtime/metrics `/gc/heap/live:bytes`) to judge growth this small under changing load.
- `no-restarts-or-resource-growth.goroutines` allows a host 20 more goroutines for every escrow created between the early and the late window. A host keeps a runtime with 20 validation workers per escrow until the epoch is evicted, and the scenarios rotate an escrow every few minutes, so this is growth by design; the row reports `escrows_created_between_windows`.
- Both trends start a host's steady samples 2 minutes after its first finished request (`devshard_request_terminal_total` above 0), and move its early window as far, when that is later than the run's own warm-up: the second replica of P0's HA pair can get no traffic for the first minutes. The row reports `steady_from` then.

Event params can set `waive_misses: true` and `max_error_rate`. A `dapi_challenge` event waives misses by default. `faults-fired-and-ml-nodes-bound` checks that each event fired; it never becomes XFAIL, because a fault that did not fire makes the run invalid.

### Fault attribution

Select the three attribution checks by name under `assertions.invariants.checks`. They use full JSON Compose logs (`diagnostics.logs.tail: all`) and save their evidence in `run-inputs.json` for `-recheck`. A passing check requires its qualifying events and independently attributable evidence. Missing, truncated or ambiguous required evidence produces a failing or unjudged result, with a reason in the report. The client-error known-bug case applies only to positively established violations of the documented client-refusal behavior. The result table includes these in `violations` and identifies the subset in `known_client_violations`. When both established client-refusal violations and unresolved evidence or unrelated violations occur in `client-error-answered-4xx`, its main verdict covers the established client-refusal violations and a separate `.unavailable-or-unexpected` check fails the run. Without an established violation, missing or conflicting evidence prevents XPASS. Established client-refusal consequences found by the quarantine check are reported in its `.client-refusal-consequences` row under the client-error case. The quarantine check still judges all other restrictions.

- `quarantine-only-in-fault-windows` uses the gateway journal's entry and recovery edges for outlier withholding, transport cut-off, crown denial and the block after the last state-divergence rewind. Crown denial delays a host's claim and can still let it win if no rival can serve. A restriction must be attributable to the participant's applied execution fault window or its trailing grace. Restrictions proven to follow from the known client-refusal defect are judged under the client-error case; independent restrictions and uncertain origins still fail the quarantine check. The empty-execution positive control requires an actual matching empty execution and a corresponding restriction. Replay-only failures grant no execution fault allowance. The ordinary rewind before a divergence block, congestion or chat budgets, warm-up, trust and shadow settings, request-scoped capability filters, and PoC or confirmation-PoC availability are routing conditions. Chain absence bars a host from the escrow; a burn can show the bar, but the journal has no entry edge for it, so its start is unjudgeable. Host admin views and gauges show current state. The journal's timestamp records rendering, so attribution also needs evidence of the event's occurrence and cause.
- `client-error-answered-4xx` reconciles the selected malformed-prompt cohorts with ML HTTP 400 or 422 observations and requires the client to receive the corresponding status. Both configured variants must occur. It checks the attempts of those requests for negative validation, challenge, invalidation, missed work and routing restrictions attributable to the malformed prompt. A timeout status alone cannot establish a miss because settlement can refund open work. A separate genuine host failure on a redundant attempt is distinct from a client-caused penalty. Where the final penalty totals, request identity or restriction cause cannot be established, the result stays unresolved and fails the run, even if other items reproduce the known bug.
- When the client-error case is configured, `misses-only-in-fault-windows` reconciles participant totals from accounting snapshots with charged escrow/nonce records and the committed settlement or observed resident slot totals. The snapshot intervals remain in the result table as times of observation. For a missed no-send nonce, the active routing restriction establishes its cause. The `client_error_misses_gateway` and `client_error_misses_chain` rows carry the client-error case only for misses with established client-refusal evidence or burns caused by those restrictions. The independent miss checks retain missing evidence and other violations.
- A resident escrow can have a latest heartbeat nonce ahead of its signature quorum. When the current signed-state read fails for that reason, a complete inference list and matching slot counters from distinct participants covering the list can establish penalty accounting. This requires the observed slot weight to reach quorum and the inference costs, miss counts and invalid counts to reconcile. The exact state root remains a separate observation.
- `replay-fault-gives-no-vote` expects at least one attributable replay failure in every configured replay window. A transport failure or HTTP 5xx lets v7 try another ML node. An exhausted replay returns an error without a verdict and a successful retry can vote valid. The check rejects negative votes, challenges and invalidation and uses per-nonce state and an unambiguous executor-slot reconciliation with the committed mock-chain settlement to judge credit. If a last-live inference list is incomplete or later work can conceal a penalty in the slot's aggregate totals, the credit remains unresolved. An escrow still awaiting settlement cannot establish credit. Mock-chain records the settlement transaction and does not transfer funds to host balances. Gateway `.` warm-up and skipped-nonce probes have no client request; their fault scope is checked, and they provide no qualifying client replay or client-nonce payment evidence.

#### Mock ML fault evidence

`topology.mock_ml.client_errors: true` sets `DEVSHARD_MOCK_OPENAI_CLIENT_ERRORS_ENABLED=true` for every Mock ML node. The default is disabled (`false` or unset). A user message containing `[client-error:400]` or `[client-error:422]` selects that response independently of the node or attempt; the markers are inert when disabled. Use `ml_fault` with `params.patch.empty_execution_stream: true` for an empty streaming execution carrying a nonempty upstream `X-Request-Id` other than the validator's `validate-<seed>` ID. Enforced-token validation replays, sentinel validation calls carrying their validation ID and anonymous requests (including anonymous sentinel retries) are excluded from this execution fault; `false` clears it. Use `params.patch.replay_fault: delay` to wait two seconds and return HTTP 504 if the request stays connected, `disconnect` to abort the HTTP connection without a reply, or `http_503` to return HTTP 503. These replay modes require `enforced_tokens`. The empty string clears the replay patch. A cancelled request does not establish a delayed HTTP 504 outcome. The delay mode exercises an HTTP error after a delay; the caller's own deadline-expiry path needs separate coverage.

The mock's `/testenv/stats` JSON includes `client_faults`, `replay_faults` and `empty_execution_faults`, all omitted at zero, counting fault decisions per node. The matching `mock ML attribution fault` journal records carry `kind` (`client`, `replay`, `empty_execution`), `started_at` (fault selection), `time` (record emission), `load_request` (generator marker), `request_id` (upstream header, when present), `seed` (v7 nonce), and optional `gateway_probe`, `mode`, `status` and `error`. A successful injection has the configured HTTP status, or a disconnect outcome with no HTTP reply; cancellation or write errors record an error rather than establishing the configured outcome. The empty execution emits HTTP 200 without content. The counters are reconciled with the journal records and only records with the required outcomes establish fault-window hits.

The generator's prompt marker joins the mock observation to its client result, the gateway response ID joins that result to the journal, and the ML request's seed together with a uniquely matching attempt supplies its escrow and executor slot. The runner saves the request count and rejects a truncated or duplicate-ID request artifact. Current bound-node allocations, process identity, gateway journal coverage, and validator vote publication evidence are relevant to the verdict.

At the evidence cutoff the runner submits a chat request for a uniquely named unsupported model that receives HTTP 400 without assigning an inference. The gateway does not return `X-Request-Id` on this refusal path. The runner waits up to 20 seconds for a rendered `request refused` line naming that model with status 400 and reason `unsupported_model`, and for each host log to cover the cutoff. It recovers the gateway-generated request ID from the marker and judges the gateway prefix through the same ID in the full capture. The marker establishes delivery of the preceding FIFO entries. Gateway loss counters additionally cover refused, dropped and late journal entries. Render times alone do not establish when an asynchronous restriction occurred. A preceding request establishes journal publication order only. A restriction linked to a unique committed request can be bounded by that request's start and its journal render time. For crown denial and outlier withholding, the runner bounds an anonymous transition by matching host/model attempts and actual ML fault timestamps. Consecutive-failure withholding uses the published streak; rate-based withholding uses the published decayed failure and success masses as lower bounds on the observed sample population. The sample times and exact membership of the decayed counters are not published, so all potentially contributing failures must be attributable to the execution fault window or to established client-refusal consequences. A rate-based withholding uses the current host and model cohort, beginning at the previous withholding’s logged expiry when confirmed by a return, the last epoch reset, or the start of the covered workload. A race that reaches the boundary can still contribute, including the first sample published before the return. A missing reset boundary leaves the restriction unavailable. An older saved run recovers the rate aggregates and withholding durations from matching transitions in the raw journal through its original barrier. Cut-off origins are bounded by the launch intervals of all potentially contributing attempts, including those whose terminal was rendered after the cut-off. Transitions with insufficient causal evidence remain unavailable. The collector reconciles hot-path `validation tx published` lines with each host's `devshard_validation_total{stage="vote_published",status="ok"}` counter and checks that sources cover the judged interval. Stale validation retry publications use a separate log message without that counter. Their coverage relies on the host log and final inference evidence. The raw `compose.log` capture is preserved for inspection. The metrics writer is closed and write and close errors are retained before attribution is evaluated. The collector bounds the combined retained fault, restriction, attempt, burn and negative-vote evidence at 500,000 records and reports excess as incomplete. See [the attribution scenarios](scenarios/README.md#faults-attribution).

For settled escrows, the runner first reads `GET /devshard/<id>/v1/finalize`, `/devshard/<id>/v1/debug/state` and `/devshard/<id>/v1/debug/inferences`. Once the gateway logs `settled escrow record dropped`, those routes may return 404 because the registry key is gone. In that case the runner rehydrates a private copy of the retained testenv gateway session storage using the gateway's normal local recovery path. Both paths compare identity, nonce, root, protocol version, fees, rest hash and unique slot statistics to the committed mock-chain settlement and require a complete sealed list with no live records. It saves the records and read provenance for recheck. For a resident escrow the runner reads the inference list and stats between matching `/v1/debug/state` nonces after the journal cutoff. `/v1/debug/signatures` must report a verified quorum at that same nonce; advancing heartbeat nonces are retried within the collection budget. The host stats endpoint's `state_root_and_protocol_version` field supplies a version string. Legacy host-stat evidence requires actual state hashes. The finalization, current state and mock statistics HTTP reads limit each JSON response to 16 MiB, and the sealed inference collection is limited to 500,000 records. A failed, inconsistent or missing read leaves the corresponding attribution evidence unavailable.

The full file report includes every check with its expected value, actual value,
and diagnostic details. All checks are also listed in `assertions.json`.

### Run report

Every run saves a complete Markdown `report.md` in its directory, built from `summary.json`, `assertions.json`, `events.json` and `invariants.json` only. Its template does not change between runs: a verdict line counting every status, the run's stalled share (`harness_health.invalid_fraction`) right under it, then (1) client traffic with the error and drop bounds and the quiet window, (2) one row per fault with its own requests, errors, bound and recovery, (3) the overlaps several faults touched at once, (4) the end state (orphans, settlement, pending age, resident runtimes), and (5) every check sorted by status. Each check carries one status:

| Status | Meaning |
| --- | --- |
| `FIX` | A bound was broken; the gateway or the host needs a fix. |
| `XPASS` | A `known_bug` case passed in this run; its details count the runs in a row it passed, and its marker goes after 5. |
| `INVALID` | A harness stall covers every window the check judged. |
| `XFAIL` | A `known_bug` case failed as expected. |
| `NOT_JUDGED` | The run left no data for the check, such as a fault every request of which another fault also touched. |
| `PASS` | The bound held. |

The console uses plain text with aligned columns, short duration values and
wrapped diagnostics. It shows client traffic, load/PoC windows, nonempty overlap
windows, end state, and details for checks needing attention; successful checks
are counted rather than repeated individually. Live runs also print ML-node,
process memory/CPU and profile diagnostics once. The per-model comparison is
printed once as aligned plain text alongside the PoC summary. Markdown tables
and the full check listing remain in `report.md`.

`go run ./cmd/loadtest -report <run directory>` rebuilds `report.md` and
`timeline.html`, and prints the console summary of an earlier run without
starting a stack. `-recheck` uses the same output format.

Each live run, `-report` and `-recheck` also generates an offline `timeline.html`
in the run's results directory. The page has English labels and descriptions,
with aligned charts for successful/scheduled RPS, generator drops/request errors,
RSS and Go heap for the gateway and each devshardd process. Hovering shares a
cursor across charts; click/tap pins it, Escape releases it, and legend buttons
toggle individual series. Actual applied event windows are shaded; events that never applied are
omitted. PoC/CPoC windows are numbered separately in chronological order
(`PoC 1`, `PoC 2`, `CPoC 1`). Affected node names appear on the bands when
space permits, and full names plus preserved HA replicas appear in descriptions
and tooltips. These node roles come from host-state samples inside the applied
window; when samples are unavailable, the report keeps only the known preserved
host instead of inferring affected nodes from service numbering.

The HTML embeds data, styles and chart code, so it opens locally without network
access or a server. The final console report prints a clickable file link using
OSC 8 in supporting terminals, or a plain escaped `file://` URL in redirected
logs. On macOS, open it directly with `open <run directory>/timeline.html`.

Traffic is grouped by request start, using 10-second bins; final short bins use
their actual duration. Scheduled RPS includes generator drops. Errors divide by
sent requests, while drops divide by scheduled requests. These drops do not
measure TCP/IP packet loss. Memory is the median of available samples per
5-second bin in MiB; missing metrics remain unavailable. For long runs the bins
automatically widen to limit file size. Memory includes drain samples where
available. If requests are unavailable, the page uses summary traffic windows
and displays a note; missing memory data is also stated explicitly. Malformed
inputs produce a diagnostic without failing the existing text report.

To create charts for a saved run:

```bash
cd devshard/testenv
go run ./cmd/loadtest -report loadtest/results/<run directory>
```

`go run ./cmd/loadtest -recheck <run directory>` judges every check of an earlier run again without a stack, from the files in its directory, and rewrites `assertions.json`, `invariants.json` and `report.md` there; copy the directory first to keep the run's own result. It exits 1 when a check fails. A live run judges its checks the same way: it writes what it read from the stack after the workload to `run-inputs.json`, then evaluates from the directory with the same code, so `-recheck` on a run made by the same binary gives the same `assertions.json`. A run saved before `run-inputs.json` existed is judged from what its other files hold. Its host-to-participant map comes from `host-stats.jsonl`, its allocations from `ml-stats.json` and its burns from `compose-pre-drain.log` (decompress `compose-pre-drain.log.gz` first). The drain check, the escrow-rotation check and the checks that need the gateway devshard list, the chain ledger or the lease table report `unavailable`, and the runner logs a `recheck:` line for each of these gaps.

#### Old codes

Reports written before checks, cases and events got descriptive names use short codes. A check named `invariants.I7.c1-empty-stream.error_rate` there is `invariants.error-rate-and-latency.receipt-then-empty-stream.error_rate` now; the bounds and the logic behind each name are unchanged. `-report` looks checks up by the new names, so rebuild an older run's report with the binary that wrote it.

| Old code | Kind | Name |
| --- | --- | --- |
| `I1` | invariant | `misses-only-in-fault-windows` |
| `I2` | invariant | `escrow-accounting-reconciles` |
| `I3` | invariant | `honest-hosts-agree-on-state` |
| `I4` | invariant | `no-nonce-left-pending` |
| `I5` | invariant | `no-runtime-for-deactivated-escrow` |
| `I7` | invariant | `error-rate-and-latency` |
| `I8` | invariant | `recovery-after-fault` |
| `I9` | invariant | `no-restarts-or-resource-growth` |
| `I10` | invariant | `faults-fired-and-ml-nodes-bound` |
| `I11` | invariant | `no-skipped-validation-leases` |
| `I12` | invariant | `no-admission-during-poc` |
| `I13` | invariant | `responses-compress` |
| `I14` | invariant | `payload-files-are-zstd` |
| `I15` | invariant | `no-http-5xx-on-honest-hosts` |
| `I16` | invariant | `no-escrow-falsely-marked-missing` |
| `C1` | case | `receipt-then-empty-stream` |
| `C2a` | case | `ml-server-returns-429` |
| `C2b` | case | `host-over-peer-chat-budget` |
| `C3` | case | `host-hangs-after-first-token` |
| `C4` | case | `host-under-poc-challenge` |
| `C5` | case | `host-paused-then-catches-up` |
| `C6` | case | `gateway-killed-mid-race` |
| `C7` | case | `escrow-rotation-per-model-settlement` |
| `C7-I5` | case | `deactivated-escrow-runtime-retired` |
| `C8` | case | `epoch-change-with-poc` |
| `C9` | case | `host-public-port-down` |
| `C10` | case | `participant-unavailable-then-absent-on-chain` |
| `C11` | case | `timeout-vote-fanout` |
| `C12` | case | `logprobs-responses-compress` |
| `C13` | case | `host-withholds-payload` |
| `C14` | case | `sqlite-payloads-in-zstd-files` |
| `N1` | case | `session-nonce-within-max-nonce` |
| `N7` | case | `gateway-restart-while-participant-absent` |
| `B22` | case | `honest-hosts-get-no-http-5xx` |
| `c1-empty-stream` | event | `receipt-then-empty-stream` |
| `c2a-ml-429` | event | `ml-server-returns-429` |
| `c2b-budget` | event | `host-over-peer-chat-budget` |
| `c3-hang` | event | `host-hangs-after-first-token` |
| `c4-challenge` | event | `host-under-poc-challenge` |
| `c5-pause` | event | `host-paused-then-catches-up` |
| `c6-gateway-kill` | event | `gateway-killed-mid-race` |
| `c8-epoch` | event | `epoch-change-with-poc` |
| `c9-public-down` | event | `host-public-port-down` |
| `c10-unavailable` | event | `participant-unavailable-on-chain` |
| `c10-absent` | event | `participant-absent-on-chain` |
| `c11-vote-fanout` | event | `timeout-vote-fanout` |
| `c13-drop-payload` | event | `host-withholds-payload` |
| `n7-restart-absent` | event | `gateway-restart-while-participant-absent` |

## Artifacts

Each run writes a timestamped directory containing the scenario copy, request
records, summaries, state snapshots, and logs:

| Artifact | Contents |
| --- | --- |
| `run.yaml` | Exact scenario used for the run. |
| `summary.json` | Client workload counts, latency, duration, and per-minute windows. |
| `metrics.jsonl` | Process memory/CPU/GC and per-escrow state time series. |
| `metrics-summary.json` | Sampled peaks, counter deltas, initial/final state, and collection errors. |
| `events.json` | Planned and real windows of every scheduled event, and command errors. |
| `invariants.json` | Invariant results, honest set, fault windows, and per-invariant tables. |
| `payload-sample/<host>/` | `payload-files-are-zstd` copy of up to 256 payload files from each sqlite host. |
| `accounting-snapshots.jsonl`, `pending.jsonl`, `host-stats.jsonl`, `dapi-host-stats.jsonl` | Invariant inputs sampled during the run. Each `pending.jsonl` sample keeps every open nonce's start time (`open_started`). |
| `run-inputs.json` | What the checks read from the stack after the workload: the drain check's last read, burned nonces, allocations, escrow IDs, accounting, the gateway devshard list and inferences, the chain ledger, leases, payload sample stats, log-derived counts, and how much of `metrics.jsonl` was judged. `-recheck` reads it. |
| `cpu-profiles.json`, `contention-profiles.json`, `profiles/` | Optional CPU, goroutine, mutex, and block profile manifests and captures. |
| `requests.jsonl` | One record per generated request and response outcome. |
| `assertions.json` | All evaluated assertions and `failed_assertions`. |
| `report.md` | The run report in its fixed template; see [Run report](#run-report). |
| `timeline.html` | Offline interactive RPS, drop/error, RSS and Go heap charts with recorded event windows. |
| `run-summary.json` | One flat record of the run; see [Comparing runs](#comparing-runs). |
| `ml-stats.json` | Per-node allocations, responses, failures, timeouts, and replay counters. |
| `gateway-inferences.json` | Gateway inference records collected for diagnosis. |
| `compose-pre-drain.log` | Container logs captured before the drain check. |
| `compose.log` | Final container logs captured after the drain check. |
| `failures/` | Individual failed-request bundles, subject to the runner's artifact cap. |

The two Compose log snapshots are intentional: the pre-drain snapshot shows
the state at the point where cleanup begins, while the final snapshot shows
what happened during and after the drain.

## Layout

| Path | Purpose |
| --- | --- |
| `scenarios/` | Runnable YAML scenarios. |
| `profiles/` | Mock ML behavior profiles. |
| `resources/` | Optional captured request datasets. |
| `traffic.go` | Traffic-profile validation and request scheduling. |
| `results/` | Local artifacts from completed and failed runs; not committed. |

## Preserved snapshots in mock-chain

`poc_window` publishes a preserved snapshot before enabling the PoC/cPoC phase. The gateway reads it through the existing `PreservedNodesSnapshot` gRPC query; its normal participant cache stays enabled. Model IDs and ML-node IDs are stable from stack startup, and `active_participants.epoch_id` identifies the cached epoch.

The internal admin endpoint accepts a ready snapshot:

```http
POST /testenv/preserved-snapshot
Content-Type: application/json

{
  "snapshot": {
    "episode_anchor_height": 150,
    "model_preserved_nodes": [{
      "model_id": "test-model",
      "participants": [{
        "participant_id": "<participant address>",
        "node_ids": ["<participant address>-node"]
      }]
    }]
  }
}
```

The runner uses the current mock-chain block height as the episode anchor and passes the same value to the phase schedule as `episode_anchor_height`. It remains fixed while blocks advance: PoC reports it as `poc_start_block_height`, and cPoC as `trigger_height`. A snapshot with a different anchor does not describe the current episode.

`{"snapshot": null}` clears the override; the gRPC query then returns `found: false`. An explicit snapshot with an empty `model_preserved_nodes` list returns `found: true` and preserves nobody. Cleanup returns the phase to Inference before clearing the snapshot. If the phase reset fails, cleanup keeps the snapshot so the still-active phase can continue to read it.

## PoC with one preserved participant

`poc-preserved-load` runs four participant identities at a constant 32 RPS for
16 minutes, with 128-token streaming responses and seeded `prod-like` ML timing:

```bash
make -C devshard/testenv loadtest SCENARIO=poc-preserved-load
```

| Workload offset | State |
| --- | --- |
| 0–2m | All four participants serve; baseline |
| 2–4m | P0 (`versiond-0/1`, one HA identity) preserved; P1/P2/P3 in PoC |
| 4–10m | All four serve; six minutes of recovery |
| 10–12m | P1 (`versiond-2`) preserved; P0/P2/P3 in PoC |
| 12–16m | All four serve; four minutes of final recovery |

The `poc_window` event requires `gateway.poc_request_mode: relaxed` and one
bound mock ML node per container. `params.preserved` names a versiond service;
its whole identity, including HA replicas, is preserved. `params.kind` is `poc`
(default) or `cpoc` (confirmation generation). Change both events to `cpoc` for
the corresponding experiment. Windows cannot overlap other injected events.

On entry the runner blocks new ML allocations on the other participants,
interrupts their active mock ML requests with the one-shot `abort_active` fault,
and publishes PoC generation plus the per-model preserved set to the gateway.
On exit (also on cancellation or a partially failed apply), it unblocks all
affected hosts and restores Inference. It does not advance the epoch. The
second PoC window is followed by four minutes of traffic with all hosts
available, before drain.

This simulates the inference interruption and routing lifecycle, without doing
GPU PoC generation or implementing the proposed signed CPoC skip protocol.
Small gateway probes and protocol/state traffic to non-preserved hosts remain
permitted; new ML requests and allocations must stop. Checks require positive
ML traffic on every identity in baseline/recovery and on the preserved identity
during PoC, zero new ML work on the other three in the sampled interior, and
positive aborted work on each affected identity at entry. A transition without
active work fails rather than claiming cancellation was exercised. HA standby
replicas are not required to serve individually.

`report.md` and `invariants.json` (`tables.poc-load`) show all five windows:
completed cohort RPS, p95/p99, failures, generator drops, sampled nonce growth,
approximate nonces/completion, all unsent burns, and per-participant assigned
nonces, protocol misses, host missed, ML requests and abort counts. Misses are
measured without an assumed zero-miss requirement for PoC. Missing/reset counters
are unavailable, not zero. Counter deltas cover interior samples; accounting
sample timestamps are included in JSON. RPS uses eventual completions of
requests started in each window, so requests can finish after the window.
Generator drops are client admission losses, not TCP/IP packet-loss measurements.

Raw evidence: `accounting-snapshots.jsonl` (10s throughout the workload, including final recovery, plus event boundaries),
`dapi-host-stats.jsonl` (10s, also includes ML stats), `metrics.jsonl`,
`requests.jsonl`, `events.json` and container logs. CPU profiles of the gateway
and all host containers are collected at 1m, 3m, 5m, 9m, 11m and 15m for 30s each. Late
misses can appear in recovery/drain; the normal pending/accounting checks still
run, with the full 4m10s protocol grace. Request failures above 10% or unsent
ghost rate above 2% fail the scenario; these bounds do not suppress the observed
counts.

## Standalone gateway from qd/v7/gateway

The additional `gateway-v7-smoke` and `poc-gateway-v7` scenarios use the
prebuilt local image `local/gateway:46ce696a-v2` with protocol `v2`.
See [scenario details and commands](scenarios/README.md#poc-gateway-v7).
Selecting the standalone implementation is explicit:

```yaml
gateway:
  implementation: gateway
  image: local/gateway:46ce696a-v2
  protocol: v2
  poc_request_mode: relaxed
  engine_loser_grace: 30s
  escrow_rotation: {enabled: false}
```

The runner configures the standalone binary, single-escrow seed, native admin settings and scoped diagnostic routes. `assertions.invariants.checks` optionally selects evaluator groups by name; omitting it selects the existing default groups. The three [fault attribution](#fault-attribution) groups require explicit selection. Unknown groups are rejected, and a PoC scenario cannot select a subset without `poc-load`.
Standalone scenarios reject legacy redundancy/throttle settings and currently
require rotation disabled. A supplied `-build` must name the same protocol as the scenario.
The gateway image selection order is `-gateway-image` > `-build` > scenario YAML.

Override the standalone image without editing the scenario:

```bash
make -C devshard/testenv loadtest \
  SCENARIO=poc-gateway-v7 \
  GATEWAY_IMAGE=local/gateway:46ce696a-v2
```

`GATEWAY_IMAGE` is passed as the runner's `-gateway-image` flag. It selects
only the standalone image; implementation and protocol stay in the scenario.
The effective image is saved in `run.yaml`, and its actual ID in
`gateway-image.json`. The source scenario and build manifest are not modified.

For a complete set of prebuilt artifacts:

```bash
make -C devshard/testenv loadtest \
  SCENARIO=poc-gateway-v7 \
  BUILD=/absolute/path/build.yaml \
  GATEWAY_IMAGE=local/gateway:46ce696a-v2
```

With `BUILD`, Make skips `build-devshardd` and uses the manifest's `devshardd`
binary plus the versiond/router images. Relative manifest paths are resolved
from `devshard/testenv`; relative binary paths inside a manifest are resolved
from the manifest's directory. The manifest protocol must match the scenario.
`devshardd` is mounted into versiond containers as a separate binary, so
changing a host container image alone does not replace the tested DevShard.

Reuse an already built testenv DevShard binary while changing only Gateway:

```bash
make -C devshard/testenv loadtest \
  SCENARIO=poc-preserved-load-gateway-v7 \
  GATEWAY_IMAGE=local/gateway:46ce696a-v2 \
  SKIP_DEVSHARDD_BUILD=1
```

This skips only the Make prerequisite that rebuilds `build/devshardd`.
The binary must already exist and match the testenv host architecture and
protocol; scenario-required testenv hooks must also be present. Runner checks
still apply. Other stack images may still be built by Compose. Omit the flag
to rebuild DevShard after source changes, or use `BUILD` for a complete
prebuilt artifact manifest (which already skips this prerequisite).

## Run duration and cancellation

Preparation and workload have no overall timeout by default. Pass `-timeout` to bound preparation and workload together. Traffic duration is controlled by `workload.duration`; individual requests use the scenario's request timeout. Ctrl+C cancels preparation or workload.

Final diagnostics use a separate internal budget of the scenario drain timeout
plus 2 minutes, at least 5 minutes, so partial results can still be collected
after cancellation. Stack removal has a separate two-minute limit. These
internal limits are not configurable through Make or CLI flags.

The Make prerequisite that builds `devshardd` happens before the runner starts;
`SKIP_DEVSHARDD_BUILD=1` reuses that binary.

An interrupted workload keeps `summary.json`, `requests.jsonl` and its partial
result. Its reason is saved in `run-inputs.json` as `run_error` and displayed
in the report; `run.completed` prevents a later recheck from declaring an
interrupted run successful. Failures after traffic starts are no longer
reported as "workload did not start". Final HTTP reads and Compose log
collection use the independent diagnostics context.
