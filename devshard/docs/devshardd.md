# devshardd — process lifecycle, chain bridge and events

This document records the rules of `devshard/cmd/devshardd` that a change can break outside a single package: startup and shutdown order, the HTTP surface, the HA guard, the chain bridge, chain events and the host-event warm-up, and the end-to-end `devshard-host`. Sessions are in [devshardd-sessions.md](./devshardd-sessions.md); execution and validation in [devshardd-inference.md](./devshardd-inference.md).

## Identity and version

`Version` is the devshard protocol name that `versiond` binds (`approved_versions.name`), set at build time and `dev` by default. `BinaryVersion` identifies the build for logs only, since one protocol can ship several binaries. `DEVSHARD_BINARY_LOG_VERSION` must match the link-time stamp; the governance slot name is also accepted on the legacy path where the binary lacks `--print-binary-version`.

The process uses the same split identity as dapi: `ACCOUNT_PUBKEY` is the cold participant account on chain and `KEY_NAME` selects the signing key (the warm key on joins). Without `ACCOUNT_PUBKEY` the signer's own key is used. The chain variables are the ones dapi's `init-docker.sh` already exports (`NODE_HOST`, `KEY_NAME`, `KEYRING_BACKEND`, `KEYRING_PASSWORD`, `KEYRING_DIR`), so a dapi environment configures `devshardd` too.

Keep: do not introduce `devshardd`-only names for those variables. The process sets the SDK address prefixes but no coin type, because it opens existing keys and derives none. With a file keyring the key file is watched and re-read when it changes; other backends keep the key decrypted at startup for the life of the process.

## Startup order

1. The dial-time SSRF guard is wired before anything can dial. Peer and executor URLs are participant-controlled, so private addresses are refused unless `DEVSHARD_ALLOW_PRIVATE_ADDRESSES` is set for local, compose or end-to-end runs. Guarded clients read the flag on each dial, so package-level clients built at init are covered too.
2. The epoch is read from the chain and seeds the phase, because the initial runtime-config snapshot does not fire the epoch-change callback. A failed read fails startup: phase 0 would store payloads under an epoch no validator asks for.
3. Old epochs are pruned before recovery, so recovery never rebuilds rows that retention already dropped. At boot no in-memory host is evicted; on a live epoch change they are.
4. Height-sync is wired before recovery, so recovered sessions get the oracle.
5. Session recovery runs in the background so the listener opens at once. Running it inline kept the listener closed and answering 502 for hosts with a large backlog.
6. The latest header is seeded before the Comet `NewBlock` subscription starts.

Exporter or resource failures in observability degrade it and never block startup.

Epoch changes (runtime-config long-poll, or chain polling as fallback) are the single epoch clock: they advance the phase and the retention horizon, prune the database and old payload epochs, and evict in-memory hosts of those epochs. Height-sync still needs Comet headers; prune and evict follow the epoch callback only.

## Shutdown order

After the HTTP servers drain, `CloseHosts` cancels validations and releases pending leases while the database pool and the ML client are still open, so the lease `DELETE` can run. Closers run in reverse registration order: `CloseHosts` is registered before the epoch-change cancel so that epoch callbacks are cancelled first. `CloseHosts` and `ClosePeerRPC` are registered on their own instead of `HostManager.Close`, because the header-time cache and the store already have closers. `WaitRecoveryRepairs` is a closer too: a rebuild interrupted after its clear leaves rows empty until a later recovery repeats it from its pending mark.

Tests: `TestStartRecovery_WaitReleasesParkedWorkers`.

## HTTP surface

The session listener serves h2c, which is what `versiond` dials (`h2cPublicServer` makes `Shutdown` wait for in-flight streams), and binds loopback only: the port is not a published hop. `devshardd` serves session traffic; the read-only public `/v1/` routes belong to `edge-api`.

- `GET /ready` answers "can this process serve": chain reached at least once, storage open, not draining. Session recovery is not part of the status code, because a host with a long journal would be restarted by the `versiond` ready timeout before it ever served, and escrows load on demand anyway. The body reports `recovery_complete` and the counts, which only a version cutover with a healthy old generation waits on. Test: `TestReadyReflectsSessionRecoveryProgress`.
- `GET /clock` exists for the gateway's clock probe and must keep answering while draining; `versiond` strips the version segment, so do not mount it on the `versiond` mux. A testenv fault can make it return 503 without affecting `/healthz` or inference.
- `POST /rpc/release` is called by `versiond` on a retired generation: it stops signing as this host and ends inbound Watch. Requests already accepted keep running; it does not start a drain. Lease taking stops before peer connections close, and a validation that already holds the payload keeps its context and may still vote.
- `/debug/pprof/` is bound only when `DEVSHARD_ADMIN_ADDR` is set, at the canonical paths so that the index links resolve.
- The memory debug endpoint serves the latest stored snapshot and never takes one, so a scrape cannot stop the world. The JSON field names served by `/stats/memory` are fixed (`TestStatsMemoryJSONFields`).

A lost chain connection does not mark the process unready. Every replica sees it at once, the process can still serve its shard, and storage readiness is a separate gate.

## HA guard

A multi-instance deployment needs fail-closed Postgres (`DEVSHARD_STORAGE_MODE=postgres` and `PGHOST`). When the HA deployment variable (`mode.EnvHADeployment`) is true, `requireHADeploymentStorage` refuses to boot without it. The `haStorageGuard` middleware additionally rejects requests that the router marks `Devshard-Ha` if the process lacks it, because a partial rollout can leave a process that started before the deployment became HA. An empty header value means true and an unrecognised value is treated as HA: a Postgres-backed process can serve it safely and any other must fail closed.

Keep: both halves. The middleware reads the storage configuration once, when it is built, because a running process cannot change its own environment.

## Chain bridge

### Escrow cache fallback

`CachingEscrowBridge` wraps only `GetEscrow`: it asks the chain first and, if that fails, serves the `escrow_cache` row written by the host-event warm-up. A row is refreshed only by an escrow-created event and deleted on settlement, so a host that missed the settlement would serve an arbitrarily old "open" row for as long as the chain stays unreachable. A row older than `DefaultEscrowCacheTTL`, or without a cache time, is refused and the live error returned.

The session, bind and payload-authorization lookups read through the cache. Settlement and the warm-up writes use the live bridge, so they reflect chain truth.

Keep: a field added to `bridge.EscrowInfo` must also be added to both `EscrowCacheFromInfo` and `EscrowInfoFromCache`, or to `escrowCacheExclusions` with a reason. The two mappers are hand-written field lists and a missed field silently drops out of cached escrows.

Tests: `TestEscrowCacheRoundTripCarriesEveryField`, `TestCachingEscrowBridge_RefusesStaleCacheRow`, `TestCachingEscrowBridge_RefusesUnstampedCacheRow`.

### Warm keys

The bridge keeps the host's copy of the chain's warm-key log, fed by the process Comet socket and also by dapi when it lists warm keys. The copy is append-only: an entry is only added or ended. A granter's copy older than `HostWarmKeyRefresh` (10 minutes) is reloaded in the background on access, which only bounds staleness when events are lost.

Two checks exist on purpose. `VerifyWarmKey` is local admission (transport membership, unbound payload fetches, repair) and honours expiry. `ConsensusWarmKey` answers from the log alone, so two hosts applying the same diff agree when their clocks differ.

Keep: diff application must use `ConsensusWarmKey`.

Participant lookups (`GetHostInfo`) are bounded at 10s because the interface takes no context, and are cached for a minute.

## Chain events

CometBFT's client keeps one channel per query, so a second subscribe for the same query would silently drop the first handler. `events.Subscribe` therefore shares one subscription and one parse among handlers of a query and runs them in registration order. All registrations, including `OnNewBlock` and `ListenWarmKeys`, must happen before `Start`.

`NewBlock` and the escrow queries are subscribed before the warm-key queries, so that a refused warm-key subscription cannot drop them. A failed warm-key send is logged and skipped; a failed block or escrow send ends the attempt. A refusal from the server arrives later, and the CometBFT client only logs it and resubscribes.

The escrow-created event carries only an id, so the escrow is fetched once and handed to the warm-up handler without creating a session.

The new-block event carries height, hash, header time, chain id and the block's result events, so height-sync uses this feed as its tip and needs no block HTTP endpoint. Warm-key grants and revocations emitted at end of block are read from those result events. A grant's expiry is not an event: nothing is emitted when the time passes, so readers judge it from `expires_at`.

Tests: `TestSubscribe_CoalescesSameQuery`.

## Host-event warm-up

The host-event poller always runs, feeding blocks, warm keys and the escrow warm-up. `DEVSHARD_HOST_EVENTS_ENABLED` only removes the escrow event kinds. The warm-up (`escrowWarmSink`) prefetches escrow metadata into `escrow_cache` when an escrow is created, so a first attach or receipt can be admitted without a request-time chain query; owner chat still reads the escrow from the chain. It never starts a host or stamps a runtime version. Settlement drops the cache row and finalizes any live session, so a missed websocket event cannot leave a settled escrow serving.

### Reset sweep

When dapi reports that the host's cursor can no longer be served, events were lost, so every locally active session is rechecked against the chain and the settled ones are finalized (`RehydrateOpenEscrows`). The same sweep runs when the poller starts, when dapi lacks the feed and when an event is given up on. Warm-key copies reload on next use.

The sweep runs inline on the host-events loop, so it is bounded: 5s per query, 30s in total, and at least a minute between complete sweeps so that a reset loop cannot re-query every open escrow on each poll. It fails open: a chain error leaves the session active, and a failed listing, query or finalize, or an exhausted budget, clears the throttle, so the next reset sweeps again at once. Warm cache rows are not rebuilt here; a later bind falls back to a live fetch.

Tests: `TestEscrowWarmSink_RehydrateFinalizesChainSettledSessions`, `TestEscrowWarmSink_RehydrateThrottlesRepeatSweeps`, `TestEscrowWarmSink_RehydrateRetriesAfterIncompleteSweep`, `TestEscrowWarmSink_RehydrateHungChainDoesNotStallEventLoop`.

## devshard-host

`cmd/devshard-host` is the single-session host of the end-to-end stack. It mounts Connect on one pre-bound session (chat, gossip and receipts resolve it without `CreateSession`) and builds its session config like `bridge.SessionConfigAtBind`, so it agrees with the gateway's escrow (`DEVSHARD_HEIGHTSYNC_TIMEOUT_CLOCK` unset means legacy). Private peer addresses are refused unless `DEVSHARD_ALLOW_PRIVATE_ADDRESSES` is set. `GET /health` is the container start probe, not catalog admission.

When it is pointed at a chain it follows the tip itself, as it has no Comet subscription: it backfills up to 2048 headers below the seeded tip within 30s, then polls every 500ms and fills any gaps. Without this, a timeout vote waits on a header the tip has already passed. A rejected floor blob degrades to journal replay, and restore fails closed rather than serving L0 from an unverified floor.

## Dispute transactions

`tx` signs and broadcasts dispute state through the shared chain transaction manager, ordered over the keyring; the submitter adapts it to `bridge.Submitter`, which takes no context.
