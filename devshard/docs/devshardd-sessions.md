# devshardd — sessions

`HostManager` (`devshard/cmd/devshardd/session`) owns the per-escrow sessions of one `devshardd` process: it creates them lazily, recovers them from the shared store, serves payloads for them and wires height-sync into them. This document records who may create a session, what is cached and for how long, and the ordering rules of recovery. Process lifecycle is in [devshardd.md](./devshardd.md).

## Binding

A session is bound to the process's protocol version, so who may create one is restricted:

- The escrow creator (owner chat, and the height-sync seed) may create a session through `sessionForOwner`. Slot members on that path get nothing.
- `ChallengeReceipt`, `VerifyTimeout` and `VerifyErrorMiss` may create one through `sessionForStartProof`, only from a creator-signed `MsgStartInference` in the diffs whose `protocol_version` matches, so a peer cannot choose the version of a cold host. The request is held to the page limits before a session exists, because any group peer can send it.
- Gossip, repair and observability reads use existing sessions only (`SessionServerExisting`). A miss returns `ErrSessionNotFound`.

A live session is preferred, then recovery from the store, then creation. `SessionServerExisting` checks the store before it enters the recovery gate, so a miss does not add to the demand set or park cold recovery. Chat's Connect read cap is `DefaultMaxBodySize` and applies to the decompressed envelope, before `sessionForOwner`.

An execution-timeout vote challenges the executor once and sends no diffs, so a host that never bound the escrow stays unbound and the timeout stands.

Tests: `TestBindGroupPeerFromBody_BoundsTheStartProof`, `TestExecutionTimeout_ColdExecutorStaysUnbound`.

### Settlement racing creation

`storeSessionIfAbsent` rechecks the settled tombstone under `sessionsMutex` before installing a session, because settlement can land after `create` read an open escrow.

Keep: the recheck and the install stay under one lock. Settlement marks the session inactive and drops its server so recovery cannot resurrect it, and a stored row that is not active is never rebuilt.

Tests: `TestStoreSessionIfAbsent_RejectsSettlementRacingCreate`, `TestHandleSettlementFinalized_DoesNotResurrect`, `TestRecoverStoredSession_RejectsSettledStatus`.

## Attach and payload epochs

Without a stored session, only the current and previous epochs admit `Attach` and `GetPayload`: a validator attaches on the same escrow it fetches from, so the previous epoch must admit the handshake. The epoch before those stays cached and admits neither, and it is refused before any warm-key query. A clock of zero (tests, a store without an epoch) leaves the door open. With a session, membership alone decides.

When no session exists, `GetPayload` is served from the chain roster (`payloadRoster`): the handshake peer must hold a slot or a warm key of a slot, and no session is created. A slot address needs no warm-key query. Other peers get one warm-key scan per escrow and peer, shared by concurrent callers through `rosterPeerSF` (a separate group from session creation, whose keys are escrow ids). A deny is cached only if no query failed during the scan. A denied peer is a refusal, not a chain-lookup failure.

## Lookups of unknown escrows

Eligibility is on the escrow record, so the chain must be asked before it is known whether the caller belongs. Unique unknown or ineligible ids are therefore charged to a per-peer budget and a process-wide one before the query ([limits](./grpc-transport-connection.md#per-peer-child)), and refunded when the peer turns out to be the creator or a slot member; a `GetPayload` served from the roster also refunds a warm key. A signer that already owns a session here or proved creatorship earlier (`knownCreators`, bounded, longest unseen dropped first) is charged only per signer, so the process-wide budget never refuses its first chat. Recovery marks owners as known too. Recovery, and creation with a prefetched escrow, charge nothing.

Keep: do not key this budget on the origin IP. Hop-stamped addresses would collapse all clients into one slot; `versiond` applies that cap after it sees a bind miss.

Escrows inside retention (current epoch and the two before it) are kept in a roster; a pruned one returns `ErrEpochPruned` and a settled one is returned for the caller to reject, and neither is stored. A fresh `escrow_cache` row stands in for a query, so the first attach of a warmed escrow is not a cold miss. For owner chat (`ownerEscrow`), a row naming another creator refuses without a query; a row naming the caller takes the uncharged path but still reads the chain, so that settlement and slot changes are seen, and skips a not-found cached before the row landed.

Tests: `TestRecoverSessions_NotesOwnerAsKnownCreator`.

## Failure cache

Failed resolutions are remembered so that retries do not repeat the work.

| Failure | Remembered for |
| --- | --- |
| a miss another replica may fill | 5s |
| other failures | 30s |
| settled, pruned or inactive escrow; version or epoch conflict | 10 minutes |

The map is capped at 1024 entries. Settlement events arrive for every escrow this host holds a slot in and each parks a live tombstone, so sweeping expired entries cannot hold the bound: when it is exceeded the map is trimmed below the cap, nearest expiry first. Dropping a live tombstone only costs one repeated resolution.

Keep: trim below the cap, not to it. Trimming sorts the map under the `sessionsMutex` write lock that every lookup contends on, and stopping at the cap would sort on every insert.

A miss recorded by a read that cannot create must not block a later bind that can, so `getOrCreate` ignores it (`cachedCreateBlockingFailure`).

A client whose nonce is behind the shared store (a warm overlap) gets its session dropped and recovered once (`ReloadStaleSession`); if it is still wrong the mismatch is cached briefly (`RememberStaleNonce`), so a bogus client cannot force eviction and recovery on every request.

Tests: `TestRememberResolutionFailure_BoundsMapUnderLiveTombstoneBurst`.

## Recovery

`StartRecovery` runs the backlog in the background; a session asked for before its turn is recovered on demand. The returned function waits for the backlog and is safe to call after the context is cancelled.

### Settled check before replay

The background pass asks the chain about each locally active session first and finalizes a settled one instead of replaying it, because a missed settlement event would otherwise leave it serving work the chain will refuse to pay. Query errors and a missing bridge fail open. The settled mark is persisted and final, on the word of this host's own chain node: an in-memory tombstone alone would expire and let the next bind revive the row. `GetEscrow` takes no context, so the checks are bounded at 5s each and 30s in total; past the budget the remaining sessions recover without the check.

Tests: `TestRecoverSessions_DoesNotReviveChainSettledEscrow`, `TestRecoverSessions_HungChainDoesNotBlockStartup`, `TestRecoverSessions_RecoversWhenChainUnreachable`.

Sessions below the retention cutoff are skipped, so recovery does not rebuild a host that `EvictBefore` would close at once.

### Snapshot restore

A session restores a host snapshot when one exists and replays only later diffs; a snapshot that cannot be loaded or decoded falls back to a full replay. The store can be shared between hosts and a snapshot is not self-authenticating, so when the journal holds a state hash for the snapshot's nonce, `verifySnapshotRoot` compares the roots. On a mismatch the restored state machine is thrown away and a fresh one replays everything; never replay on top of it. Replay does not wait for header times; they are caught up from the lowest unfinished start height.

Tests: `TestRecoverSessions_SnapshotRootMismatchReplaysFromOne`, `TestRecoverSessions_RejectedSnapshotDoesNotPoisonReplay`, `TestRecoverSessions_ReplaysADiffWrittenBeforeTheMaxTokensFloor`.

### Demand priority

Every escrow that reaches `getOrCreate` during the recovery window is remembered. The queue hands those out first, a worker already recovering one of them is never parked, and a worker about to take a cold session waits while an on-demand load is in flight, so a request waits at most for the cold sessions already running. The mark outlives the request, so a later pass still treats the escrow as warm. The set holds up to 4096 ids, oldest dropped first. `stop` releases parked workers so shutdown cannot block behind the gate, and the gate builds its condition variable lazily so a zero-value `HostManager` works.

Tests: `TestRecoveryGate_DoesNotParkRequestedEscrow`, `TestRecoveryGate_PromotesParkedWorkerWhenItsEscrowIsRequested`, `TestRecoveryGate_RequestedMarkerIsSticky`, `TestRecoveryGate_StopReleasesParkedWorker`, `TestRecoverSessions_AllRequestedBacklogNeverParks`.

### Validation observability and sealed index

Validation observability is durable and written on the live path, so a snapshot already covers its history. It is rebuilt only after a full replay (`ApplyLocal` records none, and clear-then-replay also repairs batches the live path dropped under backpressure) or when the store holds a pending mark from a rebuild that did not finish.

Keep: never re-record a partial nonce range. The drain removes the live row that `RecordValidationsAppliedOnce` deduplicates against, so a tail recorded twice counts twice. Clearing and rebuilding history that a snapshot covers would delete good rows and pay a write transaction per historical seal.

The rebuild (`startObsRepair`) runs after the session is published, behind `ObsRepairGate`, which queues the session's live writes so the two never overlap; it pages the journal from the store, since replay does not retain diffs. The pending mark clears only after the queued writes are flushed, so a restart before that repeats the whole repair. A replica that finds the rebuild lock held leaves rows and mark to the holder. Failures leave counters stale, so only the stats API may depend on them.

`RecoveryComplete` is false while the backlog or a repair in this process is running. It turns true even if a repair failed or another instance holds the rebuild, so it does not prove the sealed-inference index is whole. `RecoverSessions` can return while rebuilds are still writing, so a caller that removes the data directory calls `WaitRecoveryRepairs` first.

Tests: `TestRecoverSessions_SnapshotPathLeavesValidationObsAlone`, `TestRecoverSessions_FullReplayRebuildsValidationObsInBackground`, `TestRecoverSessions_FailedObsRepairRepeatsAfterRestart`, `TestRecoverSessions_ObsRepairSkipsWhileAnotherReplicaHoldsTheLock`.

## Closing and eviction

`CloseHosts` cancels validations and waits for workers to release leases without closing storage. `CloseHeightSync` drops the scheduler but keeps the tip cache, failover oracle and Comet liveness callback, so events still in flight cannot hit a nil pointer. Live epoch changes evict hosts below the retention horizon.

`SessionMemoryCounts` copies the server list under the session lock and reads each host after releasing it. Keep: never hold the session lock across host locks.

A storage failure reported by `StorageFatalErrors` means the process must be replaced, and an observability repair in progress must not delay that notification. `StorageProof` uses the same storage object as traffic, so a deployment check cannot validate a separate pool.

## Peer clients

Each session keeps host-signed clients for the other slots (`wireHostToHost`), used by repair probes and timeout verification: a refused timeout reads the executor tip with `GetState` and `ChallengeReceipt` sends the missing diffs. URLs come from the chain, falling back to `escrow_cache`. Slots are resolved in the background, binding does not wait, and a failed slot is retried on next use rather than failing the session.

The state signature of an inbound nonce gossip is verified before it is accumulated. Chat never uses these clients.

Tests: `TestHostManager_PeerHostInfoErrorStillOpensSession`, `TestHostManager_BlankPeerURLLeavesOnlyThatSlotEmpty`, `TestHostManager_BindDoesNotWaitForPeerLookups`, `TestRecoverSessions_PeerHostInfoErrorStillRecovers`.

## Route order

`Register` mounts the `/stats` routes before the lazy session routes, so that they are not wrapped by the session middleware that `RegisterLazySessionRoutes` applies.

## Height-sync wiring

The latest header comes from the live Comet `NewBlock` cache while the subscription is up and fresh, then from the NodeManager's `GetBlockHeader`, skipped for 15 minutes after `Unimplemented` and on a 1, 5, then 15 minute backoff after other failures, then from a chain client at most once per refresh interval. Heights inside the lookback of the tip are served from the cached window and the same sources. A miss returns a dummy header. The host's own subscription writes the header-time map as verified; the host-event poller writes it too. A failed cache open leaves the map empty.

Runtime parameters overlay only the scheduling knobs; see [heartbeat configuration](./height-sync-implementation.md#heartbeat-configuration).

## Testenv faults

A build with `devshard_testenv` can shift or fabricate the latest tip (`DEVSHARD_TESTENV_ORACLE_*`) and withhold payload responses (`DEVSHARD_TESTENV_PAYLOAD_*`). The oracle overlay changes `Latest` only; `At`, `Prove` and `Subscribe` stay canonical.

Keep: production builds must compile the stubs that ignore these variables. A payload GET fails before authentication, so a stray variable would turn a real executor into a payload withholder that other validators vote against.

Test: `TestPayloadFaultFromEnv_RespectsBuildTag`.

## Serving payloads

A requester must be a group member or a warm key of one, with a signature from any of the member's cold or warm keys. Payloads are looked up under the requested epoch and then the adjacent ones, to absorb the epoch-boundary race, and returned signed. The host's stored-response lookup (`WithStoredResponse`) is the opposite: one epoch per call, because the host probes the neighbouring epochs itself.

## Validation retry

`ValidationRetryLoop` reclaims stale leases (pending or submitted and older than the TTL, 32 minutes by default) for loaded sessions. Its engine must be a `Validator` without lease wrapping, because the loop already holds the lease from `AcquireOneStale`; `SKIP LOCKED` keeps instances apart. SQLite storage keeps no leases, so there the loop reclaims nothing.

- It claims only for a loaded session in which at least one model has validation credit; the claim itself is not filtered by model. A session can unload between that check and the claim, and a retry that fails releases the lease.
- If the session cannot be caught up from the store, only rows the in-memory state already shows as owed are reclaimed. An inference it cannot see would be marked skipped, which is final.
- Retries stop after the lease's epoch plus one: the phase reaches epoch+1 at `poc_start` while escrows of the lease epoch still serve until `set_new_validators`.
- A submitted lease stays retryable, because a mempool transaction is not durable until it is applied in a diff.
- Challenged inferences are released so the vote path can publish them.

Tests: `TestRetryStaleValidationsForEscrow_LeaseAtPhaseEpochPlusOneIsValidated`.

## Stats

The stats API reports sessions of this protocol version that are active and not pruned. The list does not filter by epoch, so unsettled sessions stay visible across epoch boundaries; the detail lookup reads one session by id and must not scan the store. Per-slot validation counters are persisted outside the state root, survive restarts and are not used for settlement.
