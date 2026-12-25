# `heights` — carrying mainnet height into the escrow's log

The `heights` package carries mainnet height into each escrow's log, through the courier and the optional follower. Read this before you change how sessions learn the chain height.

Mainnet height is the escrow's logical clock. Every host and the sequencer keep a signed `(height, hash)` inside the log itself, so a verifier replaying the diffs recomputes the same time — which is what later releases need to fold timeouts and seal windows onto heights instead of wall clocks.

The protocol lives in the session (`user/heartbeat.go`, `user/heightsync_seed.go`) and the transport envelope. This package is the gateway's two decisions about it: what the clients carry, and when the cadence opens.

## What it owns

- **`BuildCourier`** — the `transport.ClientConfig` the session's host clients dial with: an anchor scheduler and the peer-tip cache it stamps from. `nil` when height sync is off, so the gateway dials exactly as it does without height sync.
- **`StartCadence`** — starts the session's heartbeat loop, which also starts its seed loop. The session's `Close` stops both. What interval it runs at is the runtime-params feed's answer, not this package's.

- **`NewOracle`** — the gateway's own follower of mainnet, over node-manager, the chain RPC feed and a direct gRPC read, behind a failover and a tip cache. `nil` when it is off or has nothing to follow, and it owns a live subscription, so shutdown closes it.
- **`StartFeed`** — the one `GetHostEvents` loop shared with devshardd. It writes `BLOCK` into the header-time map and warm-key events into the process warm-key copy. When the height follower is on, warm-key queries ride that follower's Comet socket; the feed does not open a second subscription. Comet commit verification wins the first tip. If that seed fails and node-manager is dialled, dapi's latest header is stored as trusted and later dapi blocks are trusted. `GET /v1/debug/heightsync` includes `header_time` (`high_water`, `tip_height`, `tip_origin`, `tip_verified`, `block_feed_live`).
- **`NewHeaderTimes`** — the header-time map a session reads, filled through a CometBFT read over the RPC endpoint the chain client resolves (`DEVSHARD_CHAIN_RPC`, or the one derived from the gRPC host when empty) when one exists and is usable (`CommitVerifiedOracle`), independent of the follower, that checks each header against the commit signatures of the validator set that node reports and trusts the node's tip once, at the first lookup after the process starts; it keeps working while the chain gRPC is unreachable. Without a resolvable endpoint, or when its client cannot be built, it logs a warning and reads the follower when it is on, otherwise a direct gRPC read over the chain client the gateway already dialled, which takes the hash and the time as separate fields and is not signature-verified. The choice is made once at construction, after one read of the latest header with a 3-second timeout through the verifying client: a derived endpoint that does not answer (a deployment that serves no RPC on the gRPC host's default port) logs a warning and takes the unverified read, as with no endpoint; an endpoint set in `DEVSHARD_CHAIN_RPC` that does not answer logs a warning and stays the verified source, so lookups stay pending until it recovers instead of silently downgrading. The warnings never carry the endpoint URL, and there is no per-read fallback. It is never `nil`, and both session kinds get it. The floor and the timeout anchors do not come from it: they are the times hosts sign into the escrow's log ([`docs/escrows.md`](../docs/escrows.md), "Height sync").

## Proof targets

The gateway takes the target height and hash from the live follower when enabled. Without a follower, the Comet verifier reads the latest `/header` on each proof request. Its ordinary `Latest` can still hold the startup header. This path works during a chain gRPC outage. A failed RPC read leaves the proof pending.

The target is a hint. The session checks the light blocks against its pinned checkpoint and matches the advertised hash. Historical reads and proof blocks stay with the verifier even when the follower supplies the target. Without a verifier the follower supplies both. Direct gRPC alone can report headers but cannot supply light blocks.

## What it does not own

**The follower is not what the gateway stamps from.** The scheduler's height source is `NewPeerTipOracleSource` over the same peer-tip cache the clients ingest host anchors into — the gateway carries what the hosts told it. The follower goes to `HeightSyncLogOracle`, which is the trust label on a carried tip: how far the gateway's own reading sits from the one it is passing on. It cannot become the escrow's floor, because a sequencer-composed stamp never raises the floor `F` and never counts toward a turnover, and the heartbeat's own stamp is read from the log's floor (`referenceStampLocked`), not from any oracle.

## Boundaries

- **The scheduler and the clients must share one cache.** A scheduler built over a second, empty cache stamps nothing, and the fault shows only as a quiet escrow that never syncs. `BuildCourier` returns both halves together for that reason, and `user/httpsession.go` passes the cache to every client of the session.
- **Only a signed tip counts.** The cache refuses to serve an entry with no origin blob and signature (`RequireVerifiedBlob`), so an unattributable height never reaches the log. It also refuses one whose originator timestamp is stale.
- **Only the user side can open a turn.** A busy escrow pays nothing — a host's own stamp on `confirm`/`finish` discharges the cadence. A quiet one has no such traffic, and if nobody opens a heartbeat turn it never syncs while its hosts count the silence toward arming close-ready.
- **The cadence is on unless the fleet is told it is not.** A deployment must not go quiet because nobody set a flag. `GATEWAY_HEIGHT_SYNC_ENABLED=false` is for the fleet whose hosts do not carry height sync, which would otherwise skip a heartbeat every interval and log it.
- **A nil follower must stay unset, not stored.** A nil `*Oracle` placed into the config's interface field is not nil, and the transport would call it on every carried tip.
- **The seed breaks the bootstrap.** The floor is raised only by host-signed claims, and a heartbeat needs a floor to stamp; the session-open seed fills the cache from the hosts' own anchors, which is what lets the first turn open at all.

## Knobs

`GATEWAY_HEIGHT_SYNC_ENABLED` (on), `DEVSHARD_REQUIRE_HEIGHT_SEED` (on), `DEVSHARD_GATEWAY_CHAIN_ORACLE` (off), `DEVSHARD_HEIGHTSYNC_K` (10), `DEVSHARD_HEIGHTSYNC_SLOTS` (1). The follower dials node-manager at the address the runtime-params feed resolved (`DEVSHARD_NODE_MANAGER_ADDR`, then `NODE_MANAGER_ADDR`, then `localhost:9400`). The cadence's own schedule is not a knob here: it comes from governance through [`app/runtime_params.go`](../app/runtime_params.go). See [`docs/operations.md`](../docs/operations.md).

## Read next

- [`docs/escrows.md`](../docs/escrows.md), "Height sync" — where the cadence sits in an escrow's life.
