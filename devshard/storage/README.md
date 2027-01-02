# storage

Persists devshard session state: sessions, the diff journal, host signatures, snapshots, sealed inferences, validation observability, validation leases and credits. Storage modes, schema, partitioning and retention are described in [storage-design.md](../docs/storage-design.md); this page holds the contracts a caller or a backend has to keep.

Backends are Postgres, SQLite and an in-memory store for tests, composed behind a router and a retention wrapper. A change of behaviour must hold in all of them.

## Partitioning and routing

Session data (sessions, diffs, signatures, snapshots, sealed inferences, validation observability and leases) is partitioned by epoch, and pruning an epoch drops its partition (a partition per table in Postgres, a file in SQLite) without touching the others. Escrow-keyed calls find the partition through an escrow-to-epoch index built at session creation and rebuilt at boot. The mainnet pins an escrow to one epoch, so local storage finding two is an error and not a silent choice.

An escrow lives in exactly one backend. New escrows go to Postgres when it is configured and to SQLite otherwise; existing ones are served by whichever backend holds them, so SQLite sessions drain while new ones start in Postgres without a restart. Ownership comes from each backend's own persistent index, not a separate routing table that could be lost. Session creation picks one backend and never falls back, so a journal cannot fork across backends; if both backends claim an escrow it is quarantined. While Postgres is configured but unreachable, only already-owned escrows are served and new ones fail.

A session is also pinned to one versiond runtime version tag, so a binary that composes the state root differently cannot attach to live state. An empty tag is refused.

## Postgres-bound marker

The `.pg-bound` file in the store directory records that Postgres holds sessions, so that a later boot without Postgres refuses to start on the wrong store. It is written before the insert that creates a Postgres session, under one lock held across the insert, and removed only when Postgres provably holds no session. After a failed or timed-out create the in-memory index is not proof, because the insert may have committed server-side, so the database is asked with a short budget and the marker is kept when that fails. Boot and promotion reconcile the marker with the rebuilt index.

## Writing diffs

- A second write of an identical diff at the same escrow and nonce is success. A different payload at that nonce is a diff fork: it is counted, returned as an error and never retried. The comparison covers the user signature, post-state root, state hash, transactions and warm-key delta, not the creation time or the signatures, which are upserted separately.
- This relies on the gateway being the single sequencer of an escrow, which is why hosts running as several instances produce byte-identical writes.
- A batch write is all or nothing. The caller's context bounds only the wait for a connection; once writing starts it runs to completion under the store's own budget, so a caller that gives up never leaves half a batch.
- The retrying batch write distinguishes the outcomes: success, a fork or a missing session (returned at once), caller cancellation, "storage busy" when the budget ran out before the write was confirmed (the batch, or a prefix on a backend without batch writes, may already be stored, and resending is safe because an identical diff is success), and "persist exhausted" after four unclassified failures. Backoff doubles from 50 ms to at most 1 s with jitter.
- Transient failures are those a later identical attempt can clear: no free connection, a dropped connection, a serialization or deadlock abort, a server-side timeout, an administrative shutdown, a busy SQLite writer.
- A single-diff write with retry can release the caller's lock during each backoff sleep; it always re-takes it before returning, cancellation included.

## Reading diffs

Large ranges are read in pages of at most 64 nonces and 8 MiB of stored transaction bytes; one diff larger than that is a page by itself. Each page costs one size read and one read of exactly that page. A hole delivers the contiguous prefix and then reports a gap with the expected and next stored nonces. A bounded load accepts only a range that fits one page and refuses a wider one before decoding anything. Encoded reads return the stored transaction blob without decoding it.

Diffs and signatures are read as two statements in one snapshot, never as a join, which would repeat the transaction blob once per signature. Legacy header-time journals on old rows are decoded and ignored.

## Sealed inferences

A sealed-inference row records the inference identifier and seal nonce, and optionally an observability snapshot taken at seal time that is not part of the state root. A late validation of a sealed identifier is still refused; it does not read the snapshot. Writes are upserts in chunks, small enough to stay inside the Postgres statement timeout. After a wipe, a bulk load can skip the conflict check (Postgres uses COPY); if a row does exist, that chunk falls back to the upsert, so the result is the same and only the speed differs.

## Validation observability

Per-slot counters of required and completed validations feed observability only and are not part of settlement. Each (inference, slot) pair of an escrow counts at most once. Counters are live while the inference is live and drain into sealed storage when it seals.

A rebuild replays the whole diff journal: it clears both tables, records page by page and then drains the sealed ids. Only the clear makes it safe to repeat, because draining deletes the rows that deduplicate a replay, so a partial journal must never be passed. The rebuild is marked pending on the session row before anything is cleared and unmarked only on success, so a recovery that finds the mark repeats it. A lock held for the life of the holder (a Postgres advisory lock on its own connection) keeps two replicas from rebuilding one escrow; a second attempt is refused, not queued.

To rebuild while the escrow is serving, writes that arrive during the rebuild are queued per escrow and applied afterwards; their diffs are past the nonce the rebuild covers, so nothing is counted twice. The queue holds 8192 operations and drops the newest on overflow, which matches the live path's own best-effort behaviour, and the next repair recovers them. Draining the queue is limited to 64 rounds so a busy escrow cannot hold it open.

## Validation leases

Leases stop several host instances that share a database from validating the same inference. A lease belongs to the participant address plus a per-process instance identifier; the hostname is recorded for diagnosis and never matched. A pending lease blocks everyone. A submitted lease blocks the same participant but not another one, so the vote threshold stays reachable. A pending or submitted lease older than its time-to-live can be reclaimed, because the transaction may have lived only in a volatile mempool. Releasing a lease that is not owned and pending does nothing.

SQLite is single-instance, so its lease store always grants and does nothing else. Several instances require Postgres.

## Validation credits

The credit balance is per participant and model, not per epoch, so a replica can spend a credit its sibling earned and epoch pruning does not drop it. Reserving puts a hold on the oldest live credit; the holder renews it while its model call runs and then spends or refunds it. An unrenewed hold lapses, so a credit held by a dead replica becomes spendable again. Only Postgres has this table; with SQLite the budget is local to the process. See [validation-credits.md](../docs/validation-credits.md).

## Escrow cache

Chain escrow metadata can be cached ahead of binding. It creates no session and stamps no version. A row older than one hour, or with no write time, is stale, so a host that missed the settlement event does not keep serving an old open escrow while the chain is unreachable. The cache is advisory: writes fan out to every backend and a failure does not fail the warm-up.

## Retention

The retention wrapper keeps the current epoch and the two before it. It learns the epoch from session creation and, when wired, from the chain's epoch clock, and prunes only when asked: once at start, before recovery, and on each epoch change. It runs no timer. The gateway must use the same horizon so it stops heartbeating escrows hosts have pruned.

## Postgres backend

Connecting and rebuilding the session index are separate steps. Escrow-keyed calls wait for the rebuild within the per-operation budget and otherwise report a retryable "index rebuilding". A miss in the in-memory index is looked up in the durable one, because another instance may have created the session.

Server-side statement and lock timeouts are matched by an 8 second client-side budget per operation, which also covers waiting for a pooled connection. The pool is capped by a fixed default instead of the CPU count, because one host runs several devshard processes. Readiness follows a dedicated health connection that is always pinged; pool saturation is reported separately and does not make the replica unready.

The application pool is fenced to the writable database chosen at startup by a session advisory lock, which replication cannot copy to a promoted fork. Losing it is fatal: versiond must start a new process. A deployment preflight can prove that independent processes share one live writable database; identity alone does not prove it, since snapshots and replicas keep it.

## Migrations

Migrations are forward-only steps, one SQL statement per entry so that nothing has to parse SQL. On Postgres all pending steps run in one transaction under one advisory lock per database, and the ledger is committed separately so it survives a rollback. On SQLite each step has its own transaction and one process owns a data directory. Step identifiers must increase, are never reused and never removed, including retired ones; [check-storage-ddl.sh](../../scripts/check-storage-ddl.sh) rejects drop, rename and column-alter statements in migration sources. Postgres has no step 12, and the gap stays unused because Postgres skips any identifier already in the ledger; SQLite applies only identifiers above the highest recorded one, so a step inserted below it never runs there.

In `postgres` storage mode, boot copies every SQLite escrow into Postgres before the host serves traffic; the copy is safe to repeat and aborts on a conflicting destination row. In `hybrid` mode SQLite escrows are not copied and drain in place.

## Test Postgres

The test helper starts one Postgres container per call, serialised across test processes by a file lock, because parallel starts overload the Docker daemon. A test is skipped only when Docker's absence is recognised from a testcontainers panic; a returned connection error fails the test after three attempts.
