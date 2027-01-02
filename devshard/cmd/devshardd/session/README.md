# devshardd sessions

`HostManager` owns the per-escrow sessions of one `devshardd` process: it creates them lazily, recovers them from the shared store, serves payloads for them and wires height-sync into them.

## Binding

A session is bound to the process's protocol version, so who may create one is restricted:

- The escrow creator (owner chat, and the height-sync seed) may create a session. Slot members on that path get nothing.
- `ChallengeReceipt`, `VerifyTimeout` and `VerifyErrorMiss` may create one only from a creator-signed `MsgStartInference` in the diffs whose `protocol_version` matches, so a peer cannot choose the version of a cold host.
- Gossip, repair and observability reads use existing sessions only. A miss returns `ErrSessionNotFound` and does not occupy the recovery gate.

A live session is preferred, then recovery from the store, then creation. The settled tombstone is rechecked under the session lock before a session is installed.

## Attach and payload epochs

Without a stored session, only the current and previous epochs admit `Attach` and `GetPayload`, because a validator attaches on the same escrow it fetches from; the epoch before those stays cached and admits neither. With a session, membership alone decides.

When no session exists, `GetPayload` is served from the chain roster: the handshake peer must hold a slot or a warm key of a slot, and no session is created. A slot address needs no warm-key query. Other peers get one warm-key scan per escrow and peer, shared by concurrent callers; a deny is cached only if no query failed during the scan.

## Lookups of unknown escrows

Eligibility is on the escrow record, so the chain must be asked before it is known whether the caller belongs. Unique unknown or ineligible ids are therefore charged to a per-peer budget and a process-wide one before the query ([limits](../../../docs/grpc-transport-connection.md#per-peer-child)), and refunded when the peer turns out to be the creator or a slot member; a `GetPayload` served from the roster also refunds a warm key. A signer that already owns a session here or proved creatorship earlier is charged only per signer, so the process-wide budget never refuses its first chat. Origin IPs are not keyed here, because hop-stamped addresses would collapse all clients into one slot; `versiond` applies that cap.

Escrows inside retention are kept in a roster, and a fresh `escrow_cache` row stands in for a query, so the first attach of a warmed escrow is not a cold miss. Owner chat still reads a warmed id from the chain, without a charge and reusing a result for up to a minute, so that settlement and slot changes are seen.

## Failure cache

Failed resolutions are remembered so that retries do not repeat the work: 5s for a miss another replica may fill, 30s for other failures, 10 minutes for settled, pruned or inactive escrows and version or epoch conflicts. The map is capped at 1024 entries and trimmed below the cap, nearest expiry first, because settlement events park a tombstone for every escrow. A miss recorded by a read that cannot create does not block a later bind that can.

A client whose nonce is behind the shared store (a warm overlap) gets its session dropped and recovered once; if it is still wrong the mismatch is cached briefly, so a bogus client cannot force evict and recover on every request.

## Recovery

The background pass first checks each locally active session against the chain and finalizes a settled one instead of replaying it, because a missed settlement event would otherwise leave it serving work the chain will refuse to pay. Query errors fail open. The settled mark is persisted and final; the host trusts its own chain node. The checks are bounded at 5s each and 30s in total.

A session restores a host snapshot when one exists and replays only later diffs. When the journal holds a state hash for the snapshot's nonce, the snapshot's root is compared with it, as the store can be shared between hosts; a mismatch discards the restored state and replays everything. Replay does not wait for header times; they are caught up from the lowest unfinished start height.

Sessions a caller asks for jump the cold backlog, and workers about to take a cold one wait while such a request is in flight. Up to 4096 requested ids are remembered, oldest dropped first.

Validation observability is durable and written on the live path, so it is rebuilt only after a full replay (or when an earlier rebuild was interrupted). The rebuild runs after the session is published, behind a gate that queues live writes, and its pending mark clears only after they are flushed. `RecoveryComplete` is false while the backlog or a repair in this process is running. It turns true even if a repair failed or another instance holds the rebuild, so it does not prove the sealed-inference index is whole. Failures leave counters stale, so only the stats API may depend on them. `RecoverSessions` can return while these rebuilds are still writing to storage, so a caller that removes the data directory calls `WaitRecoveryRepairs` first.

## Closing

`CloseHosts` cancels validations and waits for workers to release leases without closing storage. `CloseHeightSync` drops the scheduler but keeps the tip cache and liveness callback, so events still in flight cannot hit a nil pointer. Settlement marks the session inactive and drops its server so that recovery will not resurrect it. Live epoch changes evict hosts below the retention horizon.

## Peer clients

Each session keeps host-signed clients for the other slots, used by repair probes and timeout verification. URLs come from the chain, falling back to `escrow_cache`; slots are resolved in the background and a failed slot is retried on next use rather than failing the session. No gossip instance is wired to the host, so nothing is broadcast and inbound gossip transactions are dropped; the state signature of an inbound nonce gossip is still verified and accumulated. Chat never uses these clients.

## Height-sync wiring

The oracle is wired before recovery so that recovered sessions get it. The latest header comes from the live Comet `NewBlock` cache while it is connected and fresh, then from the NodeManager, then from a chain client at most once per refresh interval; heights inside the lookback of the tip are served by the same chain of sources. A miss returns a dummy header so that L6 does not mark. The host's own subscription writes the header-time map as verified; the host-event poller writes it too. A failed cache open leaves the map empty.

Runtime parameters overlay only the scheduling knobs; see [height-sync configuration](../../../heightsync/README.md#configuration). A testenv build (`devshard_testenv`) can shift or fabricate the latest tip (`DEVSHARD_TESTENV_ORACLE_*`) without changing `At`, `Prove` or `Subscribe`, and can withhold payload responses (`DEVSHARD_TESTENV_PAYLOAD_*`). Production builds ignore those variables.

## Serving payloads

A requester must be a group member or a warm key of one, with a signature from any of the member's cold or warm keys. Payloads are looked up under the requested epoch and then the adjacent ones, to absorb the epoch-boundary race, and returned signed.

## Validation retry

A retry loop reclaims stale leases (pending or submitted and older than the TTL, 32 minutes by default) for loaded sessions, using the inner validator because it already holds the lease. `SKIP LOCKED` keeps instances apart. It claims only for a loaded session in which at least one model has validation credit; the claim itself is not filtered by model. A retry that fails releases the lease. SQLite storage keeps no leases, so there the loop reclaims nothing. If the snapshot cannot be caught up, only rows the in-memory state already shows as owed are reclaimed, because an inference it cannot see would be marked skipped, which is final. Retries stop after the lease's epoch plus one. A submitted lease stays retryable because a mempool transaction is not durable until it is applied. Challenged inferences are released so the vote path can publish them.

## Stats

The stats API reports sessions of this protocol version that are active and not pruned; the list keeps unsettled sessions across epoch boundaries and the detail lookup reads one session by id. Per-slot validation counters are persisted outside the state root, survive restarts and are not used for settlement.
