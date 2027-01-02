# citest harness

Docker helpers for the stack scenarios in [citest](../), described in [scenarios](../../docs/scenarios.md).

## Stack lifecycle

A stack is a generated compose workdir under `testenv/`, removed on cleanup. Host ports are random Docker-assigned localhost ports, so runs coexist with other stacks; container IPs and names are resolved from compose. Restarting a service can move its published port. `Up` reuses built images and pulls missing hub images; `TESTENV_CITEST_BUILD=1` adds `--build`.

- The gateway is started only after the router admits the version catalog (`GET /{version}/healthz`). Its height-sync heartbeats begin when the process is up, so an early start quarantines hosts. A router `/health` 200 is not admission.
- `StopService` uses a timeout, because versiond declares a 30-minute stop grace for operator evacuation and a fault injection must not wait it out. `StopServiceGracefully` reports the terminal state; exit 137 means Docker needed SIGKILL.
- Compose paths are rewritten for a workdir outside `testenv/`, including overlay mounts such as the proxy's.

## Compose patching

Patch helpers edit the generated file, either across all versiond services or within one service block (a line indented two or less ends the block), so scenarios can run two child generations side by side. Image pinning drops the `build:` block so compose cannot overwrite the pin.

## Readiness and waiting

Waits assert on observable state rather than sleeping: unchanged gateway ledger with no open holds after a restart, durable nonce paged from host diffs (a mempool length is not a catch-up signal), router pool state from the admin socket, and log or metric presence. Session routes have no `/healthz`, so warm-up uses `/mempool`, which lazy-loads the host; each replica must be warmed separately.

The clock-fault helper touches `ChildClockFaultFile`, which must equal the testenv `devshardd` default `/tmp/devshard-clock-fault`.

Lease scenarios depend on timing: a released lease row may exist only briefly, so sampling polls while traffic is in flight and bounds each query. Paused ML returns 503, which deletes the lease row; use slow ML to hold one. Scenarios must use unique prompts, because the gateway caches responses for an hour and a cache hit never reaches a host.

## Observability

The observability profile (`TESTENV_OBS_PROFILE`, default tempo-alloy) selects the compose fragments, OTLP endpoint and trace backend. Alloy takes one settings file, so base and exporter are merged. Tempo returns unpadded trace ids that are normalised to 32 hex characters; searches that must cover a whole run ask for a large limit. Per-version metrics are scraped from each versiond, never the sticky path, which may hit an idle replica.
