# Wrapper update under load

**Status:** not implemented. Nothing on `devshard-0.2.x-v6` runs `deploy/join/update-devshard.sh` while `devshardd` is serving raced chat traffic.

The script is the v6 wrapping replacement: public `proxy` (`proxy-router` image), the nginx policy workers (`proxy` image), then `versiond`. It does not publish a new `devshardd`. See [release-0.2.16-v6.md](./release-0.2.16-v6.md), “Switching the wrapping”.

This note is the scenario that measures one host going through that script while two other hosts keep serving.

## What exists today

Three script tests. None of them is a load run, and none of them asks whether the gateway quarantines the host or drops raced chats.

| Test | What it actually does |
| --- | --- |
| `deploy/join/update-devshard_test.sh` | Fake `docker`. Records the command sequence for single and HA, and the refusals (offline database change, missing images, bad topology). No process serves traffic. |
| `deploy/join/update-devshard-regression_test.sh` | Fake `docker`. Failure modes (`UPD-PROOF-HEADERS`, `UPD-PROOF-FATAL`, `UPD-DISCOVERY-SLOTS`, `UPD-POLICY-BOOTSTRAP`, `UPD-OFFLINE-RERUN`, `OPS-MAX-CONNECTIONS`). `--repro` / `--gate` only. Not the green suite. |
| `deploy/join/update-devshard-e2e_test.sh` | Real Docker, real `proxy-router` / policy / `versiond-router` images built from this tree. `versiond` is a Python stub that speaks `/healthz`, `/readyz`, and the storage-proof SQL. Proves the database lineage, fleet admission, one request through the published port, a second run that changes nothing, and a kill mid-replica that the next run finishes. Refuses to start if `versiond`, `proxy`, `api`, or `node` already exist. No gateway, no second participant, no quarantine. |

Nearby tests that are easy to confuse with this one:

| Test | Why it is not this scenario |
| --- | --- |
| `TestVersiondRollingUpdate*` | `versiond` swaps the **child archive** (same version, new sha) inside the testenv stack. The wrapping images stay put. The updater script is not invoked. |
| `TestVersiondHostEvacuation` | `docker compose stop` / `start` of one `versiond` during one SSE. Measures drain and re-admission on the testenv router. Not a wrapping replacement. |
| `devshard/testenv/loadtest/scenarios/prod-like-15m.yaml` | Five participants, 15 minutes, timed faults (pause, public-port tripfile, ML faults, gateway kill, epoch). Quarantine assertions are for those injected faults, and the gateway throttle is overridden to 45s. The updater never runs. |
| `prod-like-steady.yaml` | Same topology with the fault calendar removed. Still no updater. |
| Public-proxy overlay (`TESTENV_PROXY_OVERLAY=1`) | One shared `proxy` in front of the whole stack. Updating it would take every host offline together. The script cannot target it: container names and the Compose model are join’s, not testenv’s. |

`prod-like-15m` stays the mixed-fault run. This scenario is a separate loadtest so the outage has one cause.

## What the script does to a live host

Single topology (the one this scenario runs), in order:

1. **Public proxy.** `compose up` the new `proxy` without waiting, then `proxy-policy2`, `proxy-policy`, then wait for `proxy`. Recreating `proxy` closes every connection that process is holding. The policy workers are replaced one at a time; their `stop_grace_period` defaults to 30 minutes.
2. **`versiond`.** After the proxy is healthy, `compose up --wait` replaces `versiond`. There is no second replica. `stop_grace_period` and `VERSIOND_HOST_SHUTDOWN_BUDGET` default to 30 minutes and 25 minutes. Until the new process answers `GET /readyz?peer-rpc=1` with `peer-rpc-ok`, peer RPC stays on HTTP/1.1.

HA is a different outage. The fleet rolls first, then the same proxy replacement (the public listener still closes), then each `versiond` replica with a reserve check, `VERSIOND_LEGACY_HOST` last. That is a follow-up, not this run. The first measurement is the non-HA host, because that is the host with no second `versiond`.

`service_changed` compares image id and the Compose config hash. A second run against images that are already current is a no-op. The scenario must boot host A on a different image id or a different config hash than the tags in `config.env`, or the script will print the steps and replace nothing.

## Topology

Three participants, three keys, one escrow. The gateway races all three. Only host A is updated.

```
                    mock-chain / mock-dapi / mock-openai
                                   |
                              gateway (devshardctl)
                    /              |               \
                   A               B               C
            join single      testenv solo     testenv solo
         proxy-router         own ingress      own ingress
         proxy-policy x2      versiond         versiond
         versiond + devshardd devshardd        devshardd
```

Why A is a join project and B/C are not:

- `update-devshard.sh` renders the Compose model next to `config.env`, locks that project, and replaces services named `proxy`, `proxy-policy`, `proxy-policy2`, and `versiond`.
- Join pins `container_name: proxy` and `container_name: versiond`. A single-topology run also refuses if a container named `versiond2` or `devshard-postgres` exists on the daemon. One Docker daemon can hold one such project.
- B and C therefore use testenv service names (`versiond-b`, `versiond-c`) and their own published inference ports. They must not create `versiond`, `versiond2`, `proxy`, `api`, `node`, or `devshard-postgres`.

A is a **slim single-host project**, not a full chain node. `COMPOSE_FILE` lists only `versiond`, `proxy`, `proxy-policy`, and `proxy-policy2`, copied from `deploy/join/docker-compose.yml` with the `node` / `api` / `edge-api` dependencies removed. `GONKA_HA` is unset. Storage is sqlite, so `postgres_mode` stays `none` and the storage-proof preflight does not run. Oracle and chain URLs point at the testenv mock-dapi and mock-chain. `devshardd` is the v6 binary already on the host (the script does not replace it).

Before the load starts, `update-devshard.sh --check` against that project must exit 0. If the slim model fails preflight, fix the model. Do not point the script at the shared testenv compose.

B and C are not updated. Their only job is to keep winning races while A is unreachable. Leave `TESTENV_PROXY_OVERLAY` unset. A shared testenv `proxy` in front of B and C would make A’s outage look like a network partition of the whole stack, and the script’s global container name `proxy` can exist only once.

The first landing dials each control at the URL `gencompose` already writes for a solo, `http://versiond-2:8080` and `http://versiond-3:8080`. A per-control `proxy-router` is a later fidelity pass. It is not required to see A’s quarantine or A’s misses, and a second public `proxy` container cannot exist beside A’s.

All three inference URLs are registered on the mock chain before traffic starts. A’s URL is the in-network address the gateway container dials, `http://proxy:80`, after A’s `proxy` is attached to the testenv network. The host-published port is only for the probe loop on the host. B and C use the solo URLs above.

### Images

Boot A on the previous wrapping and point `config.env` at the v6 tags:

| Service | Boot image | `config.env` after checkout |
| --- | --- | --- |
| `proxy` | v5 `proxy-router`, or a locally built `:before` tag | `PROXY_ROUTER_IMAGE` = v6 |
| `proxy-policy`, `proxy-policy2` | v5 `proxy`, or `:before` | `PROXY_POLICY_IMAGE` = v6 |
| `versiond` | v5 `versiond`, or `:before` | `VERSIOND_IMAGE` = v6 |

`make build-baseline-infra` on `devshard-0.2.15-v5` is the preferred “before”, when those images are on the machine. If they are not, build this tree twice under two tags **and** change one harmless env value in the “after” model so the Compose hash differs. Two tags of one image id with the same hash do not recreate anything. Label that fallback in the report as “recreate only, not a v5→v6 cutover”: connection close and quarantine still happen; the HTTP/2 admission change does not.

Pull or build both sides before traffic. The script pulls again and, if the registry is down, continues with what is already local. The run must not depend on a pull during the outage.

### Grace

Production defaults (`VERSIOND_STOP_GRACE_PERIOD` 30m, `PROXY_POLICY_STOP_GRACE_PERIOD` 30m, `VERSIOND_HOST_SHUTDOWN_BUDGET` 25m) are longer than this run. Waiting them out measures Docker’s SIGKILL backstop, not the drain.

This scenario sets the same contract `TestVersiondHostEvacuation` uses, on host A only:

| Knob | Scenario value |
| --- | --- |
| `VERSIOND_HOST_SHUTDOWN_BUDGET` | 90s |
| `DEVSHARD_SHUTDOWN_GRACE` / `VERSIOND_DRAIN_KILL_GRACE` | 15s |
| `VERSIOND_STOP_GRACE_PERIOD` | 2m |
| `PROXY_POLICY_STOP_GRACE_PERIOD` | 2m |
| `UPDATE_WAIT_TIMEOUT_SECONDS` | 210s (above the 2m grace, below the 35m default) |

The report states these values in the first lines. “Offline for Ns” means offline under this contract. A later run can put the production defaults back; that run is not this scenario, and it needs a workload longer than 30 minutes.

B and C keep testenv’s normal stop grace. They are not stopped.

### Gateway throttle

Leave production defaults. Do not copy `prod-like-15m`’s 45s overrides.

| Path | Default | When it fires |
| --- | --- | --- |
| Non-EOF transport error on an inference path | quarantine immediately, 30 min | connection reset, refused, timeout that is not classified as EOF |
| EOF / unexpected EOF on an inference path | 3 strikes, then 30 min | clean close |
| HTTP failure quarantine | 1 hour | HTTP status path, separate from transport |

One reset to A during the proxy recreate is enough to quarantine A for 30 minutes even after `/readyz` is green. The scenario records that. It does not wait out the 30 minutes. Two minutes of traffic after A is healthy show whether the gateway sends anything to A again. If it does not, the quarantine log line is the duration.

## Workload

New scenario file: `devshard/testenv/loadtest/scenarios/wrapper-update-under-load.yaml`.

Not a case inside `prod-like-15m`. No pause, no tripfile, no ML fault, no epoch change, no escrow rotation. Those move misses and quarantines onto other causes.

| Knob | Value |
| --- | --- |
| Participants | 3 (A updated, B and C never faulted) |
| Duration | 10 minutes at a flat rate. The generator stops at `duration` and cannot stretch if the script runs long. 10 minutes covers the 2 minute warmup, the 210s update wait, and the 2 minute tail. |
| Rate | flat 8 rps (`traffic.type: constant`). No peak. |
| Request | one model, `max_tokens` 128. The loader’s `Request` has no mix. |
| In flight | 64 |
| Refusal / execution timeouts | prod-like’s 5s / 90s |
| Models | one model, so quarantine is one bucket |

At 1m45s, open a cohort of 8 long streams (`stream: true`, `max_tokens` large enough that mock-openai is still sending at 2m00s). That cohort is the in-flight sample. It is not part of the 8 rps mix.

At 2m00s, start `update-devshard.sh` on A’s project (no `--check`, no `--dry-run`). The warmup minute is the baseline: A, B, and C each receive attempts.

Client timeout 2m, same as prod-like, so a stream killed by the proxy recreate fails inside the run instead of hanging past it.

## Clocks

The script already prints `Step:` lines and `+` for every command. Save that stream as `update-devshard.log` with timestamps. Everything else is aligned to those lines.

| Clock | Starts | Ends | How |
| --- | --- | --- | --- |
| Script | first line of the script | `Update finished` or non-zero exit | the log |
| Public listener | `Step: public proxy` | first successful `GET /healthz` through A’s published port after that step | probe every 200ms from the host network, recorded whether or not it fails |
| `versiond` accept | `Step: versiond` | first `readyz` 200 on A’s `versiond` loopback, then first successful healthz through the public port | `docker exec` plus the same public probe |
| Gateway quarantine | first `participant_limit_transport_failure` or `participant_limit_eof_transport_quarantine` for A’s key | the `quarantine_until` on that line, or the next successful attempt to A if it returns sooner | gateway log |
| Selected again | A healthy on the public port | first gateway attempt log to A after that, or “none in the 2 min tail” | gateway log |
| In-flight cohort | streams open | each stream’s terminal: `[DONE]`, reset, or client timeout | client log, one line per stream |
| Protocol miss | workload start | workload end, split at the two `Step:` marks | existing stats endpoint, per participant, as `accounting.json` does for a paused host |

“Offline” in the summary is the public-listener gap and the `versiond` gap separately. Quarantine is a third number, and it can be longer than both.

## Full log

One result directory, same place the loadtest runner already uses (`devshard/testenv/loadtest/results/<timestamp>/`):

| File | Contents |
| --- | --- |
| `update-devshard.log` | Script stdout/stderr, every `Step:` and `+` line, exit code |
| `timeline.json` | The clocks above, with absolute timestamps |
| `probes.jsonl` | Every healthz probe: time, status or error, which window |
| `cohort.json` | 8 streams: opened at, terminal, bytes after the script started |
| `compose-A.log` | `docker compose logs -t` for A’s `proxy`, `proxy-policy`, `proxy-policy2`, `versiond` from 30s before the script through 2 min after healthy |
| `gateway.log` | Gateway container log, unfiltered, plus a sliced file of lines naming A’s participant key (`participant_limit_*`, attempt, quarantine) |
| `accounting.json` | Protocol misses, timeouts, host-missed, for A, B, and C, before the script, during each step, and in the tail |
| `summary.md` | The numbers below, plus the grace values and whether the image change was a real v5→v6 cutover |

`diagnostics.logs.tail: all` on the testenv containers (gateway, B, C, mocks), same as `catch-up`.

## Scenario, step by step

1. Build or locate the before and after images. Write A’s `config.env` with the after tags. Export the shortened grace.
2. Boot mock-chain, mock-dapi, mock-openai, gateway.
3. Boot B and C as `versiond-2` and `versiond-3` on the testenv network, each with its own key and the v6 `devshardd`. Confirm each answers healthz on its own URL.
4. Boot A’s slim join project on the **before** images, same Docker network, v6 `devshardd` already in `devshards/bin`. Confirm healthz on A’s published port.
5. Register A, B, and C on the mock chain. One escrow, all three in the participant set.
6. `update-devshard.sh --check` on A. Exit 0, and the printed images are the after tags. Do not continue if `--check` would replace nothing (`service_changed` false for every service).
7. Start the load at 8 rps. For 1m45s record the baseline share: each host has at least one successful attempt. If A has none, the race is not reaching the host that is about to disappear; stop and fix the URL.
8. Open the 8 long streams. Wait until each has delivered a first token.
9. Start `update-devshard.sh`. Keep the 8 rps running. Keep probing.
10. Wait until the script exits. On non-zero, save the rollback output and fail the run. Do not start a second update to “finish”.
11. Keep probing until A’s public healthz returns, or until `UPDATE_WAIT_TIMEOUT_SECONDS` after the script’s versiond step. The rest of the 10 minutes is the tail.
12. Stop the load. Write `timeline.json` and `summary.md`.

B and C’s healthz is probed on the same 200ms loop. A failure there fails the run: the controls were not controls.

## Pass, fail, and record

Recorded, not failed, because they are the question:

- Public listener down, seconds, from `Step: public proxy` to the next public healthz.
- `versiond` not accepting, seconds, from `Step: versiond` to loopback `readyz` and to the next public healthz.
- Quarantine: yes/no, log reason (`transport_failure_quarantine` or `eof_transport_quarantine`), strikes, expiry. Whether any attempt landed on A in the 2 min tail.
- Cohort: how many of the 8 streams finished, reset, or timed out, and whether the reset lines up with `Step: public proxy`.
- Protocol misses and timeouts on A, B, and C during each window.
- Client error rate during the update window and over the whole run.
- After the new `versiond` is up: one explicit peer RPC through A’s public port, and whether it negotiated HTTP/2 (`peer-rpc-ok` on `readyz?peer-rpc=1`, and the proxy’s `show sess` listing the session under `rpc_h2` when the socket is back). HTTP/1.1 for the following ~30 minutes is the documented cache when the peer had already marked this origin H1. Record which one happened; do not treat H1 as a script failure on the first call after the swap.

Failed:

| Condition | Why |
| --- | --- |
| `--check` fails, or the real run exits non-zero | The script did not complete a replacement. Rollback output is the artifact. |
| Script exits 0 but image id and config hash of `proxy` and `versiond` are unchanged | Nothing was updated. |
| A’s public healthz still down `UPDATE_WAIT_TIMEOUT_SECONDS` after the versiond step | The host did not come back inside the grace this scenario set. |
| B or C healthz fails during the run | The other hosts were not a stable race. |
| A received zero attempts in the baseline minute | The outage would be invisible. |
| Client error rate over the whole run above 5% | Two live hosts should hide A. Above 5% means the race did not cover the replacement, which is the production-facing result and a failure of this setup’s expectation. The summary still prints the rate either way. |

5% is a gate for this setup (flat 8 rps, no other faults, two controls), not a copy of prod-like’s 12% budget. Prod-like’s budget pays for a gateway kill and a PoC window that this run does not have.

## Out of scope

- HA fleet roll. Same proxy hole, different `versiond` hole. Separate scenario once the single-host numbers exist.
- Production 30 minute grace. Reported as not waited.
- Replacing `devshardd` itself. That is `TestVersiondRollingUpdate*`.
- Folding the step into `prod-like-15m`.
- Rate-limit scenarios C–F from the v6 release note. Those run after the wrapping is already v6, on a quiet host.

## Implementation plan

Build it in this order. Each step has a check that must pass before the next step starts. The script itself stays as it is. This work adds a fixture, a control stack the script will accept beside it, and a runner hook.

The loadtest loader drops YAML it does not decode. `Workload` has `host_faults` and `traffic`. It has no `events` field, and `Request` has no `mix`. Writing `wrapper-update-under-load.yaml` with those keys does nothing until the steps below teach the runner. `host_faults` only pauses a container. The updater is a separate scheduler, same shape as `startHostFaults` in `devshard/testenv/loadtest/runner.go`.

`configureParticipants` always builds an HA pair plus solos: `participants: 2` is one shared key on `versiond-0`/`versiond-1` and one solo. That is the wrong shape here. Two controls must be two solos, and the testenv stack must not create a container named `devshard-postgres`, `versiond`, `versiond2`, `proxy`, `api`, or `node`. The single-topology script refuses the update when any of those names exist. `versiond-2` and `devshard-postgres-versiond-2` are fine.

`RunScenario` always creates its own compose project and tears it down. There is no attach mode. Host A is started from that same run, after the testenv stack is up, and removed in the same cleanup.

### Step 1. Refuse a dirty daemon

Add `devshard/testenv/wrapperupdate/preflight.sh`.

It exits 1 when `docker inspect` finds any of `versiond`, `versiond2`, `devshard-postgres`, `proxy`, `proxy-policy`, `proxy-policy2`, `api`, `node`. It prints the offending name. Every later script calls it first.

Done when: on a daemon with a normal testenv project (`versiond-0`, `devshard-postgres-versiond-0`) the script exits 0, and with a container named `proxy` it exits 1.

### Step 2. Before and after images

Add `devshard/testenv/wrapperupdate/images.sh`. It builds, from this tree:

| Tag | Images |
| --- | --- |
| `:before` | `proxy-router`, `proxy`, `versiond` |
| `:after` | the same three Dockerfiles, tagged again |

A second tag of one image id is not enough. After the `:after` build, `images.sh` writes `images.env` with the six references and runs `docker image inspect` to record ids. If the two `proxy-router` ids match, it still writes the file and sets `WRAPPER_UPDATE_CUTOVER=recreate`. The replacement in step 4 must then also change the Compose hash (step 3). If a v5 baseline is already loaded, point `:before` at those ids and set `WRAPPER_UPDATE_CUTOVER=v5-to-v6`.

Done when: `images.env` exists, both tags resolve, and the cutover line is one of those two values. No container is started.

### Step 3. Slim join project

Add `devshard/testenv/wrapperupdate/join/`:

| File | Role |
| --- | --- |
| `docker-compose.yml` | Services `versiond`, `proxy`, `proxy-policy`, `proxy-policy2` only. Copy the service bodies from `deploy/join/docker-compose.yml`. Drop `depends_on` for `node`, `api`, `edge-api`, `explorer`, `proxy-ssl`. `GONKA_HA` unset. No `devshard-postgres` service. |
| `config.env.before` | `:before` image tags, grace from the table in this note, `COMPOSE_FILE` pointing at this compose file, oracle URL left as a placeholder. |
| `config.env.after` | Same file with `:after` tags. One extra env on `proxy` when `WRAPPER_UPDATE_CUTOVER=recreate`, so the Compose config hash changes even when the image id does not. |

`versiond` keeps `container_name: versiond`. `proxy` keeps `container_name: proxy`. The policy services stay un-named so Compose prefixes them with the project.

Boot uses `config.env.before`. The script is invoked with `GONKA_CONFIG_ENV` set to `config.env.after`. One file cannot do both: the script renders whatever `config.env` it sources, and `service_changed` compares that render to the running container.

Done when: `docker compose --env-file config.env.before config` renders four services, and `config.env.after` renders a different image or a different config hash for `proxy` and `versiond`. Still no containers.

### Step 4. Replacement with no traffic

Add `devshard/testenv/wrapperupdate/replace-nottraffic.sh`. It is the gate for the slim model. No gateway, no mock chain.

1. `preflight.sh`.
2. `images.sh` if `images.env` is missing.
3. Create a temporary project directory, copy `join/`, write a keyring directory and a `devshardd` binary path the `versiond` service bind-mounts. The binary can be the testenv `devshardd`. This step does not require it to finish a chat. It does require `/healthz` and `/readyz` once the child is up. If the real child cannot boot without mock-dapi, point `VERSIOND_ORACLE_URL` at a tiny static file server started in this script. Do not start the full load stack here.
4. `docker compose --env-file config.env.before up --wait`.
5. `GONKA_CONFIG_ENV=config.env.after deploy/join/update-devshard.sh --check`. Exit 0. The printed image lines are the `:after` tags.
6. Capture container ids of `proxy` and `versiond`.
7. Run `update-devshard.sh` with the same `GONKA_CONFIG_ENV`. Save stdout to `update-devshard.log`.
8. Exit 0. New container ids differ. Public healthz on the published port returns. `docker inspect` image ids match `:after`.

On any failure, leave the project up only when `WRAPPER_UPDATE_KEEP=1`. Otherwise `compose down --volumes` and `docker rm -f` the fixed names.

Done when: one run replaces both containers and the log contains `Step: public proxy`, `Step: versiond replicas`, and `Update finished`. A second run against `config.env.after` with the stack already on `:after` prints no replacement. That second run is the no-op check. Put the stack back on `:before` before step 5.

### Step 5. Two solo controls

Teach the loader a layout that does not create the HA pair.

In `devshard/testenv/loadtest/scenario.go`, add `topology.control_layout` with one accepted value, `two_solos`. `configureParticipants` in `runner.go`, when that value is set:

- Hosts are `versiond-2` and `versiond-3` only. Each has its own `KeyName`.
- `cfg.Escrow.Slots` is 3. The third slot is filled in step 6.
- `cfg.Postgres.PerParticipant` is true even if the scenario omits `storage`, so the Postgres services are `devshard-postgres-versiond-2` and `devshard-postgres-versiond-3`.

`gencompose`’s `applyVersiondMode` pads a multi-mode file up to three hosts and turns the first two into a pair. Skip that pad when `control_layout` is `two_solos`. Add a `gencompose` test next to `TestAssignSlots_MultiFourHostsHAPlusTwoSolos`: two hosts, two identities, inference URLs `http://versiond-2:8080` and `http://versiond-3:8080`, and the compose text has no service named `devshard-postgres`.

The scenario file is not added yet. A Go test that loads a fixture YAML and runs `configureParticipants` plus `syncChainSeed` is the check.

Done when: that test passes, and a `docker compose config` of the generated file contains `versiond-2`, `versiond-3`, and no container name on the forbidden list.

### Step 6. Register host A on the mock chain

`syncChainSeed` rebuilds `cfg.Participants` from testenv hosts only. An address appended after that call is overwritten. Add an external host the seed keeps.

On `config.HostCfg`, add `External bool` and `InferenceURL string`. `gencompose` does not emit a compose service for an external host. `syncChainSeed` still appends it to `cfg.Participants` with `InferenceURL`, and `assignSlots` gives it one escrow slot beside the two solos.

`writeRunnerConfig` sets that host when `control_layout` is `two_solos`:

- Address from a key generated with the same helper testenv uses for hosts, saved under the workdir as `host-a-keyring/`.
- `InferenceURL` is `http://proxy:80`.

A unit test on `syncChainSeed` expects three participants and three slots, one of them that URL.

The running `versiond` on A must use that same key. `replace-nottraffic.sh` already has a keyring directory. The orchestrator in step 7 copies this generated keyring into A’s project before A boots, and sets `KEY_NAME` to it.

Done when: the unit test passes. No Docker yet.

### Step 7. One hand run

Add `devshard/testenv/wrapperupdate/run.sh`. This is the first run that produces `summary.md`. It does not go through `go run ./cmd/loadtest` yet. The runner would boot a second stack and tear A down with it.

Sequence:

1. `preflight.sh`. Result directory `devshard/testenv/loadtest/results/<timestamp>/`.
2. Start a testenv stack with the step 5 layout: mock-chain, mock-dapi, mock-openai, gateway, `versiond-2`, `versiond-3`. `TESTENV_PROXY_OVERLAY` unset. Reuse `writeRunnerConfig` / `gencompose` by a small Go helper or by calling the same commands `RunScenario` calls, with `control_layout: two_solos` and the external host. Project name must not be `gonka`. Record the testenv network name.
3. Boot A from step 4’s procedure on `:before`, with the keyring from step 6 and `VERSIOND_ORACLE_URL` pointed at this stack’s mock-dapi. `docker network connect` the testenv network to `proxy` and `versiond` so the gateway resolves `proxy` and A’s child resolves `versiond-2` and `versiond-3`.
4. `update-devshard.sh --check` with `config.env.after`. Stop if it would not replace `proxy` and `versiond`.
5. Probe loop, 200ms, from the host, against A’s published port and against B and C’s published ports. Append `probes.jsonl`. A failure of B or C exits the run.
6. Start traffic at 8 rps for a fixed 10 minutes. Use the existing generator (`TrafficProfile` type `constant`, `RPS` 8, `max_in_flight` 64, one model, `request.timeout` 2m). Ten minutes covers the 2 minute warmup, the 210s update wait, and the 2 minute tail without extending the generator mid-run. The generator has one request shape. The 8 long streams are a sidecar client in this script, started at 1m45s, not a second mode inside `RunGenerator`.
7. At 1m45s the sidecar opens 8 streams and waits for a first token. At 2m00s it starts `update-devshard.sh`, streaming stdout to `update-devshard.log` with timestamps. Traffic and probes keep going.
8. On a non-zero script exit, copy the rollback lines into the result directory and exit 1. Do not rerun the script.
9. After `Update finished`, keep probing until public healthz returns or `UPDATE_WAIT_TIMEOUT_SECONDS` elapses from the `Step: versiond` line.
10. Let the generator finish the remainder of the 10 minutes. That remainder is the tail.
11. `docker compose logs -t` for A’s four services into `compose-A.log`. Gateway log into `gateway.log`. Slice A’s participant key into `gateway-A.log`.
12. Write `timeline.json`, `cohort.json`, `accounting.json`, `summary.md` from those files. `summary.md` starts with the grace table and `WRAPPER_UPDATE_CUTOVER`.

The baseline check reads gateway logs at 1m45s, before the script: A, `versiond-2`, and `versiond-3` each have at least one attempt. Zero attempts to A exits 1 before the script starts.

Done when: one result directory contains every file in the “Full log” table, `summary.md` has both outage lengths and the quarantine line (or “no quarantine log”), and `update-devshard.log` ends in `Update finished`. Keep that directory. It is the sample the assertions in step 8 are written against.

### Step 8. Runner hook and scenario file

Only after step 7’s directory exists.

Add `devshard/testenv/loadtest/scenarios/wrapper-update-under-load.yaml` using keys the loader decodes:

```yaml
topology:
  versiond_mode: multi
  storage: per_participant
  control_layout: two_solos
  participants: 3
workload:
  duration: 10m
  max_in_flight: 64
  traffic: {type: constant, rps: 8}
  wrapper_update:
    at: 2m
    cohort_at: 1m45s
    cohort_streams: 8
gateway: {}   # throttle keys omitted; production defaults stay
assertions:
  requests:
    error_rate: 0.05
diagnostics:
  logs: {tail: all}
```

`participants: 3` with `control_layout: two_solos` means two solos plus the external host, not the HA-pair formula.

Add `wrapper_update.go` beside `host_faults.go`. `RunScenario` starts it where it starts `startHostFaults`: wait until `at`, run the cohort sidecar, run the script, fail the run on the “Failed” table. The report writer from `run.sh` moves here and writes the same files into `opts.OutputDir`. `run.sh` becomes a thin caller of `RunScenario` plus the image and preflight steps, or it stays as the documented hand path and the Make target calls `RunScenario`. One of the two is the supported entry. Do not keep two copies of the timeline parser.

Assertions, as `AssertionResult` rows next to the host-fault rows:

| Name | Pass |
| --- | --- |
| `wrapper_update.exit` | script exit 0 |
| `wrapper_update.replaced` | `proxy` and `versiond` container ids changed |
| `wrapper_update.ready` | public healthz within `UPDATE_WAIT_TIMEOUT_SECONDS` of `Step: versiond` |
| `wrapper_update.controls` | B and C probes stayed up |
| `wrapper_update.baseline` | A had an attempt before `at` |
| `requests.error_rate` | whole-run client error rate ≤ 0.05 |

Quarantine, both outage lengths, the cohort terminals, and HTTP/2 versus HTTP/1.1 are fields in `summary.md` and `timeline.json`. They are not assertion failures.

A Go test of the scheduler uses a fake command, the same way `host_faults_test.go` uses `hostFaultOps`, and checks that a non-zero exit becomes a failed `wrapper_update.exit` row.

Makefile target, from `devshard/testenv`:

```bash
make loadtest SCENARIO=wrapper-update-under-load
```

The target runs `preflight.sh` and `images.sh` before `RunScenario`. It does not run inside the default `make loadtest` list.

Done when: one `make loadtest SCENARIO=wrapper-update-under-load` writes a result directory that matches step 7’s files, and the six assertion rows are present in the runner’s assertion output.

### Step 9. Leave these alone

- `deploy/join/update-devshard.sh` and its three existing tests. The fixture adapts to the script.
- `prod-like-15m.yaml` and `prod-like-steady.yaml`.
- Production grace defaults. They stay in the release compose files. Only A’s `config.env.before` / `config.env.after` set the short values.
- HA. A second scenario waits until this one has a `summary.md` from a real run.
- The per-control `proxy-router`. Add it only if a result shows the direct solo URL hiding a failure the race would hit in production. That is a new step, with container names other than `proxy`.
