# devshardd

`devshardd` is the standalone devshard host process. `versiond` starts it with `--port <N>` and `--data-dir <PATH>`; everything else comes from environment variables. It verifies, executes and validates for the escrows it holds a slot in. Related pages: [session lifecycle](session/README.md), [execution and validation](inference/README.md), [chain bridge](bridge/README.md), [chain events](events/README.md), [high availability](../../docs/high-availability-architecture.md), [parameter flow](../../docs/params-dataflow.md).

## Identity and version

`Version` is the devshard protocol name that `versiond` binds (`approved_versions.name`), set at build time and `dev` by default. `BinaryVersion` identifies the build for logs only, since one protocol can ship several binaries. `DEVSHARD_BINARY_LOG_VERSION` must match the link-time stamp; the governance slot name is also accepted on the legacy path where the binary lacks `--print-binary-version`. Text log lines carry a `[binary-version]` prefix, JSON lines a `binary_version` field, and `DEVSHARD_LOG_LEVEL` picks the level.

The process uses the same split identity as dapi: `ACCOUNT_PUBKEY` is the cold participant account on chain and `KEY_NAME` selects the signing key (the warm key on joins). Without `ACCOUNT_PUBKEY` the signer's own key is used. The chain variables are the ones dapi's `init-docker.sh` already exports (`NODE_HOST`, `KEY_NAME`, `KEYRING_BACKEND`, `KEYRING_PASSWORD`, `KEYRING_DIR`), so a dapi environment configures `devshardd` too; the defaults are the production file keyring under `/root/.inference`. It sets the SDK address prefixes but no coin type, because it opens existing keys and derives none. With a file keyring the key file is watched and re-read when it changes; other backends keep the key decrypted at startup for the life of the process.

## Startup

The order matters:

1. The dial-time SSRF guard is wired before anything can dial. Peer and executor URLs are participant-controlled, so private addresses are refused unless `DEVSHARD_ALLOW_PRIVATE_ADDRESSES` is set for local, compose or end-to-end runs.
2. The epoch is read from the chain and seeds the phase, because the initial runtime-config snapshot does not fire the epoch-change callback. Failing to read it fails startup: phase 0 would store payloads under an epoch no validator asks for.
3. Old epochs are pruned before recovery, so recovery never rebuilds rows that retention already dropped.
4. Session recovery runs in the background so the listener opens at once.
5. The latest header is seeded before the Comet `NewBlock` subscription starts.

Exporter or resource failures in observability degrade it and never block startup.

Epoch changes (runtime-config long-poll, or chain polling as fallback) advance the phase and the retention horizon, prune the database and old payload epochs, and evict in-memory hosts of those epochs. Height-sync still needs Comet headers; prune and evict follow the epoch callback only.

The host-event poller always runs, feeding blocks, warm keys and the directory warm-up. `DEVSHARD_HOST_EVENTS_ENABLED` only removes the escrow event kinds. The warm-up never starts a host or stamps a runtime version.

## HTTP surface

The session listener serves h2c, which is what `versiond` dials, and binds loopback only. `devshardd` serves session traffic; the read-only public `/v1/` routes belong to `edge-api`.

- `GET /ready` answers "can this process serve": chain reached at least once, storage open, not draining. Session recovery is not part of the status code, because a host with a long journal would be restarted by the `versiond` ready timeout before it ever served. The body reports `recovery_complete` and the counts, which only a version cutover with a healthy old generation waits on.
- `GET /clock` exists for the gateway's clock probe; `versiond` strips the version segment. A testenv fault can make it return 503 without affecting `/healthz` or inference.
- `POST /rpc/release` is called by `versiond` on a retired generation: it stops signing as this host and ends inbound Watch. Requests already accepted keep running; it does not start a drain.
- `/debug/pprof/` is bound only when `DEVSHARD_ADMIN_ADDR` is set.
- The memory debug endpoint serves the latest stored snapshot and never takes one, so a scrape cannot stop the world.

A lost chain connection does not mark the process unready. Every replica sees it at once, the process can still serve its shard, and storage readiness is a separate gate.

## Shutdown

After the HTTP servers drain, closing the hosts cancels validations and releases pending leases while the database pool is still open. `POST /rpc/release` is gentler: lease taking stops before peer connections close, and a validation that already holds the payload keeps its context and may still vote. `ClosePeerRPC` and `CloseHosts` are registered on their own rather than `HostManager.Close`, because the header-time cache and the store already have their own closers.

## High availability

A multi-instance deployment needs fail-closed Postgres (`DEVSHARD_STORAGE_MODE=postgres` and `PGHOST`). When the HA deployment variable (`mode.EnvHADeployment`) is true, startup refuses to boot without it, and a request-time middleware rejects requests that the router marks `Devshard-Ha` if the process lacks it, because a partial rollout can leave a process that started before the deployment became HA. An empty header value means true, and an unrecognised value is treated as HA.

## Host-event warm-up

The host-event sink prefetches escrow metadata into `escrow_cache` when an escrow is created, so a first attach or receipt can be admitted without a request-time chain query; owner chat still reads the escrow from the chain. Settlement drops the cache row and finalizes any live session.

When dapi reports that the host's cursor can no longer be served, events were lost, so every locally active session is rechecked (the same sweep runs when the poller starts, when dapi lacks the feed and when an event is given up on) against the chain and the settled ones are finalized, and warm-key copies reload on next use. Each query is bounded at 5s, the sweep at 30s (it runs on the event loop), and sweeps are at least a minute apart so a reset loop cannot hammer the chain. The sweep fails open: a chain error leaves the session and clears the throttle for the next reset.

## Devshard-host

`cmd/devshard-host` is the single-session host of the end-to-end stack. It mounts Connect on one pre-bound session and mirrors the gateway's escrow config (`DEVSHARD_HEIGHTSYNC_TIMEOUT_CLOCK` unset means legacy). Private peer addresses are refused unless `DEVSHARD_ALLOW_PRIVATE_ADDRESSES` is set. `GET /health` is the container start probe, not catalog admission.

When it is pointed at a chain it follows the tip itself, as it has no Comet subscription: it backfills up to 2048 headers below the seeded tip within 30s, so that timeout votes can read confirmation heights, then polls every 500ms and fills any gaps. A rejected floor blob degrades to journal replay, and restore fails closed rather than serving L0 from an unverified floor.

## Dispute transactions

`tx` signs and broadcasts dispute state through the shared chain transaction manager, ordered over the keyring; the submitter adapts it to the bridge interface, which has no context.
