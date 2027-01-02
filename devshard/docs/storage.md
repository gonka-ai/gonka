# Storage: contracts and edge cases

What a caller or a backend of `devshard/storage` has to keep. The design, the storage modes and the schema layout are in [storage-design.md](./storage-design.md).

Backends are Postgres, SQLite and an in-memory store for tests, composed behind a router (`HybridStorage`), a retention wrapper (`ManagedStorage`) and the observability repair gate (`ObsRepairGate`). A change of behaviour must hold in all backends, and a wrapper must forward the optional interfaces callers type-assert on the outermost store (`Ready`, `FatalErrors`, `StorageProof`, `CurrentEpochID`, `PruneCutoff`).

## Partitioning and routing

Session data is partitioned by epoch, and pruning an epoch drops its partition (a partition per table in Postgres, a file in SQLite) without touching the others. Escrow-keyed calls resolve the partition through an escrow-to-epoch index built at `CreateSession` and rebuilt at boot. Mainnet pins an escrow to one epoch, so finding two locally is `ErrSessionEpochConflict`, never a silent choice.

A session is also pinned to one versiond runtime version tag (`ErrSessionVersionConflict`), so that a binary that composes the state root differently cannot attach to live state. An empty tag is refused at every storage boundary. The tag is not the state-root protocol version.

### One backend per escrow

`HybridStorage` creates new escrows in Postgres when `PGHOST` is set, otherwise in SQLite, and serves existing ones from whichever backend holds them, so SQLite sessions drain while new ones start in Postgres without a restart. Ownership comes from each backend's own persistent index, not a routing table that could be lost. `CreateSession` picks one backend and never falls back, so a journal cannot fork across backends. If both backends claim an escrow it is quarantined (`ErrEscrowBackendConflict`). While Postgres is configured but unreachable, only already owned escrows are served and new ones fail.

`ListActiveSessions` lists an escrow once even when both backends hold it.

### The `.pg-bound` marker

`.pg-bound` records that Postgres holds sessions, so that a later boot without Postgres refuses to start on the wrong store.

- It is written before the insert that creates a Postgres session, with `markerMu` held across the insert, so that a prune-driven clear cannot see an empty index between the write and the insert.
- It is removed only when Postgres provably holds no session. A backend that cannot report presence counts as non-empty.
- After a failed or timed-out create the in-memory index is not proof, because the insert may have committed server-side. `HasAnySessionsLive` asks the database with a short budget (it runs under `markerMu`), and the marker stays if that fails.
- Boot and promotion reconcile the marker with the freshly rebuilt index.

A session whose status is not `active` must never be recovered or served; callers get `ErrSessionNotActive`. `ActiveSession` carries `EpochID` so that `HostManager.RecoverSessions` routes follow-up reads without another meta lookup. `MarkFinalized` never moves the finalized nonce back. `MarkSettled` for an escrow this host never bound returns an error that `errors.Is` can tell from a failed write; keep the sentinel when wrapping.

A callback registered with `OnPostgresPromoted` after the router has already been promoted runs at once, on its own goroutine.

## Writing diffs

- Writing an identical diff again at the same escrow and nonce is success. A different payload at that nonce is `ErrDiffFork`: counted, returned and never retried. The comparison covers user signature, post-state root, state hash, transactions and warm-key delta, not `CreatedAt` or signatures, which are upserted separately.
- Identical replay relies on the gateway being the only sequencer of an escrow: duplicates from host instances are then byte-identical.
- `AppendDiffBatch` is all or nothing, and a fork or conflict fails the whole batch. In Postgres the caller's context bounds only the wait for a pooled connection; SQLite and Memory check it once, before they start. In Postgres, once writing starts it runs to completion under the store's own budget. A caller that gives up never leaves half a batch.

Test: `Memory_DuplicateNonce_IdenticalReplayOK`, `PostgresDiffBatch_ReplayIsIdempotentAndForkWritesNothing`, `PostgresDiffBatch_CanceledWhileWaitingWritesNothing`.

### Retrying a batch

`PersistDiffBatch` bounds the caller's deadline by `DefaultPersistBudget` and backs off from 50 ms to at most 1 s with jitter.

| Result | Meaning |
|---|---|
| nil | every record is durable |
| `ErrDiffFork`, `ErrSessionNotFound` | returned at once |
| `ctx.Err()` | cancelled; a commit may have raced it, and resending is safe |
| `ErrStorageBusy` | the deadline passed waiting for a connection or retrying transient failures; nothing was applied in memory, resend |
| `ErrPersistExhausted` | `DefaultPersistMaxAttempts` (4) unclassified failures |

A store without `DiffBatchWriter` gets one `AppendDiff` per record, and a retry resumes at the first record that failed, so a prefix can be stored when an error is returned. `IsTransientStorageErr` covers failures that a later identical attempt is expected to clear: no free connection or another resource shortage (Postgres class 53), a dropped or refused connection, a server that is starting or shutting down, a serialization or deadlock abort, a lock or server-side timeout, an escrow index that is still rebuilding, and a busy SQLite writer. `ErrConnWait` means no statement ran.

`AppendDiffWithRetryUnlocked` calls `unlock` before each backoff sleep and `lock` after it, on the cancel path too, so the caller always holds its lock again on return.

Test: `AppendDiffWithRetry_ForkNoRetry`, `PostgresDiffBatch_PoolFullPastDeadlineIsStorageBusy`.

`RequireDurableCommits` sets the SQLite epoch writer to `synchronous=FULL`, so that a resolving diff is on disk before the journal entries it resolves are deleted.

## Reading diffs

- A page (`ReadDiffPages`) holds at most `DiffPageMaxNonces` (64) nonces and `DiffPageMaxBytes` (8 MiB) of stored `txs_proto`; a larger diff is a page by itself. Each page costs one `DiffSizes` read and one `GetDiffs` of exactly that page. `fn` must not retain the slice.
- A hole delivers the contiguous prefix and then returns `*DiffGapError` with the expected and next stored nonce (0 at the end of the range).
- `LoadBoundedDiffs` accepts only a range that fits one page and refuses a wider one with `ErrDiffPageLimit` before decoding anything. The error text names both caps, which is how an HTTP 400 is recognised.
- `DiffSizes`, `DiffStateHash` and `GetDiffWires` do not decode transactions. In Postgres `DiffSizes` uses `octet_length`, read from the TOAST header.
- `GetDiffs` reads diffs and signatures as two statements in one snapshot. Never join them: a join repeats the transaction blob once per signature.
- Legacy `header_times_json` on old rows is decoded and ignored.

Test: `SQLiteStoredDiffReportsDecodeLimitAsCorruption`, `SQLite_HeaderTimesLegacyDecodeOnly`.

`attachDiffSignatureRows` merges two result sets by nonce: the signature rows must be ordered by nonce, and a signature without a diff row is dropped.

## Sealed inferences

A row records the inference id and seal nonce and optionally an observability snapshot outside the state root. A late validation of a sealed id is still refused and does not read it.

- In SQLite and Postgres, multi-row writes are upserts in chunks of `sealedInferenceInsertChunk` (500), small enough for the 5 s statement timeout without a round trip per row. Postgres upserts a chunk per statement, and collapses ids repeated inside a chunk to the last value, because `ON CONFLICT DO UPDATE` cannot touch a row twice in one statement.
- `BulkInsertSealedInferences` is for rows expected not to exist, as after `DeleteSealedInferences`. Postgres uses `COPY` in chunks of `sealedInferenceCopyChunk` (50000); a collision makes that chunk fall back to the upsert, so the result is the same and only the speed differs.
- `SealedInferenceIDs` includes bare rows (`ObsPresent` false), so that gap filling does not rewrite them.

`SealedValidatedBy` is the `ValidatedBy` bitmap, at most 16 bytes.

## Validation observability

Per-slot required and completed counters are not part of settlement. Storage counts each (inference, slot) of an escrow at most once while the inference is live; after it drains, a replayed entry is not deduplicated. Counters are live while the inference is live and drain into sealed storage when it seals; draining is set-at-a-time, and `DrainInferenceValidationObsBatch` gives the same result as draining each id.

### Rebuilding

A rebuild replays the whole diff journal: clear both tables, record page by page, drain the sealed ids.

- Only the clear makes it safe to repeat, because the drain deletes the live rows that deduplicate a replay. Never pass a partial journal: it double-counts.
- `RunValidationObsRebuild` sets the durable pending mark on the session row before anything is cleared and removes it only on success, so a recovery that finds the mark repeats the rebuild instead of trusting the rows. SQLite-to-Postgres migration copies the mark even when no rows exist, which is the state left by a rebuild that died after its clear.
- `LockValidationObsRebuild` does not wait; it reports `acquired=false` to a second holder, which `RunValidationObsRebuild` returns as `ErrValidationObsRebuildBusy`. In Postgres it is a session advisory lock on a connection taken out of the pool, released by closing it, so a dead holder releases it and a stale row cannot.

Test: `RebuildValidationObsFromDiffs_Idempotent`, `RecordValidationsAppliedOnce_NotDedupedAfterDrain`, `Postgres_ValidationObsRebuildLockIsExclusiveAcrossPools`.

The rebuild flushes accumulated entries once they reach `validationObsRebuildChunk` (500), checked after each whole diff, so one record write can exceed it. Postgres drains ids in transactions of that size. Entries accumulate across diffs before a flush; the result equals per-nonce writes because the insert ignores conflicts on `(inference_id, slot_id)`.

### Rebuilding while serving

`ObsRepairGate` queues the escrow's observability writes that arrive during a rebuild and applies them in arrival order afterwards. Their diffs are past the nonce the rebuild covers, so nothing is counted twice. Writing through instead would double-count, and blocking would stall apply. Every other method, reads included, passes through.

- The rebuild receives the underlying store, so that its own writes bypass the queue.
- Lock order is gate, then queue.
- A bulk insert during a repair is queued as an upsert, because "these rows do not exist yet" does not survive being deferred past the rebuild that writes them.
- The queue is flushed even when the rebuild fails: it is the only record of what the live path did.
- The queue holds `maxQueuedObsOps` (8192) and drops the newest, like the live path under backpressure. A repair that dropped writes reports an error, and the next repair recovers them.
- Draining stops after `maxObsDrainRounds` (64), so a busy escrow cannot hold the gate open; the rest is applied with writes already passing through. Closing happens under the gate lock.
- A concurrent repair of the same escrow is rejected, not queued.

Test: `ObsRepairGate_QueuedWriteSurvivesTheClear`, `ObsRepairGate_FlushesAndClosesAfterRebuildFailure`, `ObsRepairGate_QueueOverflowIsReported`, `ObsRepairGate_RejectsConcurrentRepairForSameEscrow`.

`ImportValidationObs` (used by the HA migration) writes the live and sealed rows it is given: Postgres upserts them in one transaction and leaves the escrow's other rows in place, while the memory backend replaces them.

## Validation leases

Leases stop instances that share a database from validating one inference twice.

- A holder is the participant address plus a per-process instance id. The hostname is diagnostic and never matched. In Postgres and memory an empty instance id owns nothing.
- A pending lease blocks everyone. A submitted lease blocks the same participant (duplicate suppression) but not another one, so that `VoteThreshold` stays reachable.
- A pending or submitted lease older than its time-to-live can be reclaimed, because the transaction may have lived only in a volatile mempool. `AcquireOneStaleAmong` with no ids claims nothing; the retry loop uses it when catch-up failed.
- In Postgres, `SetResult` acts only on a pending lease the caller owns in that epoch (`ErrLeaseNotOwned`). `Release` of a lease that is not owned and pending does nothing.
- `DescribeLease` is a separate read after a refused `Acquire`, so it can see a row committed by a concurrent insert. It is diagnostic only: never gate behaviour on it.
- SQLite is single-instance: `Acquire` always grants, `OwnsPendingLease` is always true, the stale-lease calls claim nothing, `DescribeLease` finds nothing, `SetResult` and `Release` do nothing, and its epoch schema has no lease table. Several instances require Postgres.

Test: `PostgresLease_Identity`, `PostgresLease_AcquireOneStale_PicksStaleSubmitted`, `SQLiteLease_Release_NoOp`.

Tests compare the database `now()` with the host clock and allow `leaseClockSkew` for drift of the container clock.

## Validation credits

The balance is per participant, not per epoch, so a replica can spend a credit its sibling earned and epoch pruning does not drop it. `Reserve` holds the oldest live credit and a second replica cannot take it. The holder renews the hold while its model call runs, then spends or refunds it; `Renew`, `Spend` and `Refund` act only while its hold token is on the row. An unrenewed hold lapses, so a dead replica's credit becomes spendable again. Only Postgres has the table; with SQLite the budget is local to the process. Design: [validation-credits.md](./validation-credits.md).

## Escrow cache

Chain escrow metadata cached ahead of binding creates no session, stamps no version and does not register the escrow. A row older than `EscrowCacheMaxAge` (1 hour), dated in the future, or with no `CachedAt`, is stale, so a host that missed the settlement event does not serve an old open escrow while the chain is unreachable. The cache is advisory: under `HybridStorage` writes fan out to every backend, and `PutEscrowCache` returns nil even when a backend write fails. `SlotURLs` is local directory data, not state.

## Retention

`ManagedStorage` keeps `DefaultEpochRetain` (3) epochs: the current one and two before it. It learns the epoch from `CreateSession` and, when wired, from the chain's epoch clock, and prunes only when asked: once at `Start`, before recovery (so recovery never lists rows retention dropped), and on each epoch change. It runs no timer. The gateway must use the same horizon so that it stops heartbeating escrows hosts have pruned.

`RetentionCutoff` is 0 until `current + 1` exceeds `retain`; every epoch below it may be pruned. `HostManager` evicts in-memory sessions with the same `PruneCutoff`. `PruneOnceAsync` recovers and logs a panic so that a driver fault does not stop later pruning. `PruneEpoch` of an unknown or already pruned epoch returns nil, and the backends allow the same epoch number and escrow id to be created again. `ManagedStorage` refuses, with `ErrEpochPruned`, any epoch below the cursor its retention pruning has reached.

## Postgres backend

- Connecting and rebuilding the session index are separate. Boot paths call `WaitReady`. Session calls that go through `waitReadyForOp` wait within the per-operation budget and otherwise return `ErrStorageIndexRebuilding`, which callers surface as 503. A failed rebuild must not be promoted.
- The index is published under the lock. A miss in memory is looked up in the durable index, because another instance may have created the session.
- `postgresOpTimeout` (8 s) is the client-side bound of the operations that use `opCtx`, including their wait for a pooled connection, which `statement_timeout` cannot bound; lease operations run under the caller's context. The pool is capped by a fixed default, not the CPU count, because one host runs several devshard processes.
- Readiness follows a dedicated health connection outside the pool. It is always pinged, right after connecting too: a handshake can succeed on a session that is already dying. Pool saturation does not make the replica unready.
- A session advisory lock fences the pool to the writable database chosen at startup; replication cannot copy it to a promoted fork. Losing it is fatal (`FatalErrors`) and versiond starts a new process. The fence check has a wider budget than readiness probes, so that a database stall does not replace every process.
- `ensurePartition` is the only place that may issue `CREATE TABLE ... PARTITION OF`. Write paths call it. Concurrent creators are expected and "already exists" (42P07) is ignored.
- `AppendDiffs` takes only new nonces.
- A deployment preflight proves through `StorageProof` that processes share one live writable database. Identity alone proves nothing, since snapshots and replicas keep it.

Test: `Postgres_HAPeerCreateAfterBootIndex_StalesMemoryAndBackfills`, `PostgresFenceSessionLossIsTerminal`, `EnsurePartition_CreatesAllParentPartitionsOnce`, `StorageProofRejectsClonedIdentityOnIndependentDatabase`.

- The connect timeout (`postgresConnectTimeout`) is longer than `pgtimeouts.DefaultConnectTimeout` because opening the store rebuilds the escrow index.
- The health probe owns one connection outside the application pool; the monitor is its only caller, so it needs no locking.
- The index repair deletes rows with no matching session or a wrong epoch, inserts missing ones and leaves matching rows alone.
- The dedicated fence session sets `idle_session_timeout = 0`: it idles while other connections work, and the server must not drop it.

## SQLite backend

One file per epoch plus `_meta.db`, which holds only the escrow-to-epoch index. Boot reads it, then reconciles it against the epoch files, removing proven-stale rows and adding sessions that a crash left out. One process owns a data directory. `HasSQLiteArtifacts` never creates `_meta.db`.

- Each epoch file runs in WAL mode with separate writer and reader pools, so an open write transaction does not block readers. The migrator sets the same pragmas.
- `_meta.db` uses one connection.
- `openOrLoadPool` takes the store lock itself; do not call it with `s.mu` held.
- A table name put into a query with `fmt.Sprintf` must be a fixed identifier from the caller, never input.
- `HasSQLiteSessions` is false only when `_meta.db` is missing or its index is empty, and returns read or schema errors.

## Migrations

- Steps are forward-only, one SQL statement per entry, so that nothing parses SQL. Use `IF NOT EXISTS` so a retried step is safe.
- Postgres runs all pending steps in one transaction under one advisory lock per database, with `lock_timeout = 0` because waiting behind another migrator is normal. The ledger is created separately so it survives a rollback. A statement that cannot run in a transaction needs another mechanism.
- SQLite runs each step in its own transaction.
- Step ids increase and are never reused or removed, including retired ones. Postgres 12 was used by an unreleased prototype and stays unused; 15 to 17 are recorded on earlier releases; 18 and 19 are unused but remain so that ids stay stable. Postgres skips any id in the ledger, while SQLite applies only ids above the highest recorded one, so a step inserted below it never runs there. [check-storage-ddl.sh](../../scripts/check-storage-ddl.sh) rejects drop, rename and column-alter statements.
- In `postgres` storage mode boot copies every SQLite escrow into Postgres before serving traffic. The copy is safe to repeat and aborts on a conflicting destination row. In `hybrid` mode SQLite escrows drain in place.

Test: `PostgresMigrationSteps_V6IDsStayPut`, `MigrateSQLiteSessions_RoundTrip`.

When a step has `SQLiteRun`, SQLite runs it instead of the step's `Statements`.

## Test Postgres

`pgtest` starts one container per call, serialised across test processes by a file lock, because parallel starts overload the Docker daemon. A test is skipped only when Docker's absence is recognised from a testcontainers panic; a returned connection error fails it after three attempts.

The container is always isolated: do not honour `PGHOST` or `PGPORT` from the shell, because a developer database leaves `schema_migrations` rows that break the migration tests.
