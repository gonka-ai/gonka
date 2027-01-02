# Catch-up, retention and recovery in the user session

How `user.Session` brings a behind host up to date, what it keeps in memory, and how it comes back after a restart. The sequencer itself is described in [the user session](./user-session.md). Tests are in `devshard/user`.

## Catch-up

A host applies a diff only after every nonce before it, and a chunk all or nothing, so an identical resend is a no-op and neither skips nor doubles a nonce.

### What a request carries

`inlineCatchUpLocked` returns at most one chunk of `catchUpChunkSize` (200) diffs from the host's cursor, always reaching the target. A host at or past the target is still sent the target diff, because it signs a receipt only for a nonce its request carries.

A request whose backlog does not fit is sent the earlier nonces first, outside `s.mu` (`catchUpForSend`). The same happens to a backlog of at least `inlineCatchUpMeasureFrom` (16) diffs that is over `inlineCatchUpMaxBytes` (4 MiB, well under the 10 MB a proxy refuses; [issue 1660](https://github.com/gonka-ai/gonka/issues/1660)). The target diff is held back, because the host executes the inference when it applies it and needs the payload with it. The price is that a far-behind host delays its own next inference by up to `catchUpChunkTimeout` per chunk, chosen over sending a body that will be refused. If that drain fails, the request carries the backlog anyway.

Tests: `TestSession_InlineCatchUpIsAtMostOneChunk`, `TestSession_ASendCarriesItsOwnDiffAfterAnotherCatchUpPassedIt`, `TestSession_InferenceToAFarBehindHostCatchesUpInChunksFirst`, `TestSession_CatchUpStoreFailureDoesNotSendTheMemoryTail`.

### Shared background runs

Chunked catch-up runs on the session's lifetime context (`sendCatchUpCtx`), not the request's: a cancelled attempt stops waiting while the host keeps being caught up, and the runs stop only at `Close`. Sends to one host share it. A send arriving while a run is queued joins it and raises its target (`startHostCatchUp`), so a failing host costs one run at a time, not one per send. The per-host turn (`catchUpTurn`) is a channel rather than a mutex, so that a waiter is a durable block inside a `synctest` bubble; a goroutine parked on a mutex stops the fake clock, and the run holding the turn through a resend backoff would never wake. `catchingUp` counts runs per host index and is read without `s.mu`.

Tests: `TestCatchUpForSend_OutlivesTheAttempt`, `TestStartHostCatchUp_SendsWhileOneIsInFlightShareTheNextRun`.

### Chunks, retries and cursor

- Each chunk is read when it is sent, so a catch-up holds at most one chunk.
- A failed chunk is resent in place (`sendCatchUpChunk`). The cursor moves only on a response, so a chunk that never succeeds is sent again on the next run.
- Each try has its own `catchUpChunkTimeout` (60 s); a try that used all of it is not repeated.
- Retryable failures are no response, a 5xx, a 429 (including `storage_busy`) and the matching Connect codes. A divergence, a fork, another 4xx or a host absent from the chain would fail the same way again.
- A chunk response without a state hash credits no more than that chunk delivered. A host verifiably ahead of a chunk (it applied later diffs on another path, such as a refused-timeout `ChallengeReceipt`) is not resent them.
- A single diff that cannot fit any envelope is an error.
- The first failure stops the run: later chunks cannot apply without the earlier ones. `sendCatchUpWith` returns store read, diff size, send and `processResponse` errors, including a send to a dead host; only a cancelled context ends the run without one.
- `sendCatchUp` is admission-free; see [admission-free paths](./user-session.md#admission-free-paths).

Tests: `TestCatchUp_FailedChunkKeepsCursorAndIsResent`, `TestCatchUp_StorageBusyChunkIsResentInPlace`, `TestCatchUp_DivergenceIsNotResent`, `TestSession_SendCatchUpReadsEachChunkFromTheStore`, `TestSession_SendCatchUpSkipsAHostVerifiablyAhead`, `TestSession_SendCatchUpDoesNotSkipOnAnUnhashedTip`.

### Unreachable hosts and refusals

A try is "unreachable" (`catchUpHostUnreachable`) when the host answered with no HTTP status and no Connect code a host sends: a non-Connect error, or Connect `Unavailable` or `Unknown`, and not a cancel, a too-large error or `storage_busy`. A host that answers is applying its backlog at its own pace. The fault signal (`hostCatchUpFault`) is per host, closed at the first unanswered try and replaced once a chunk lands, so a send queued behind another run hears that run's faults. `OnCatchUpFault` runs at most once per send, on the goroutine running `CatchUpBeforeSend`, and immediately when the host's last try already failed that way.

A host whose catch-up was refused is not asked again until its backoff ends (1 s doubling to `catchUpRefusalMaxBackoff`, 30 s), so each send and vote does not reread a chunk from the store. A catch-up abandoned by its own context says nothing about the host.

Tests: `TestCatchUpForSend_ReportsTheFirstUnansweredChunkTry`, `TestCatchUpForSend_AnAnsweringHostIsNotReportedUnreachable`, `TestSession_ACatchUpTheHostRefusedWaitsOutItsBackoff`, `TestSession_ACatchUpThatSucceedsClearsTheRefusal`.

### Lost host state and full-roster sync

A host that reports it does not hold the escrow is rewound (`forgetHostState`, `RewindHostCatchUp`) to the start of the history that can still be sent: 0 with a store, otherwise no further back than the diffs held, since a chain without its own beginning is useless. Catch-up sends only what follows the cursor, so without the rewind a host that lost its storage would never be taught again.

`CatchUpAllHosts` replays existing diffs to every physical host, in parallel so the group waits for the slowest one and not the sum. A host the gateway never dispatched to still ends up holding the escrow and can answer a validation or a timeout vote; it spends no nonce. `SyncHosts` also drains host mempools into diffs without entering finalizing.

Tests: `TestAHostThatLostTheEscrowIsTaughtItAgain`, `TestRewindMakesTheNextCatchUpCarryTheWholeHistory`, `TestCatchUpAllHostsTeachesHostsTheGatewayNeverDispatchedTo`, `TestCatchUpAllHostsSpendsNoNonce`.

## Retention

`dropDiffPrefixLocked` drops diffs at or below every tracked host cursor; the suffix stays contiguous and starts at the slowest cursor plus one. A missing host, or a host still at 0, keeps the whole prefix. With a store the session holds at most `maxRetainedDiffs` (256) diffs in memory and reads older ones back.

A failed store read returns the error and no diffs. Returning the in-memory tail would send a gap; the caller retries once the store answers.

Signatures are trimmed to the same floor (`dropSignaturesThroughLocked`), keeping the current nonce (settlement reads it) and each validator's highest one: `signatureStatusLocked` credits a validator at every nonce up to its highest, so dropping it would change the reported quorum. That keeps at most one extra entry per validator. `sigsTrimmedThrough` marks the nonces whose signatures have to be read from the store.

Outcomes of inferences sealed at least `nonceOutcomeRetention` nonces ago are dropped, with their clock mismatch samples, so a reader between `ProcessResponse` and `IsNonceFinished` still finds a fresh one.

Tests: `TestSession_RetainedDiffsAreCappedWithAStore`, `TestSession_SignaturesAreTrimmedBelowEveryCursor`, `TestSession_TrimKeepsTheCurrentNonceAndTheQuorumStatus`, `TestSession_QuorumAtATrimmedNonceIsReadFromTheStore`.

## Snapshots

A snapshot is the state machine state plus each host's sync cursor (`sessionSnapshot`). Without the cursor every host would look like nonce 0 after a restart and reject the gap.

- One is taken every `snapshotInterval` (500) committed diffs. State and cursor are deep-copied under `s.mu`; marshalling and the write run on a goroutine with no session lock.
- `snapshotInFlight` makes a new save skip while one is running. Skipping is safe; the next interval captures the cursor.
- `FlushSnapshot` writes a final snapshot when a runtime is retired (deactivate, settle, rotation), so later rebuilds replay nothing. It serialises with the periodic writer so that a slow save cannot land afterwards with a staler nonce, waits a bounded time for one in flight and then writes anyway. It does nothing when no diff was applied or there is no store.

## Recovery

`RecoverSession` loads the metadata and diffs, replays them through a fresh state machine, and restores nonce, signatures and diff history. The group must match the stored one.

### Restoring a snapshot

- A blob with no state, or one that fails to decode, is not restored and recovery replays from nonce 1. If the committed entries are rejected after the state was restored, recovery first builds a fresh machine, because the old one has already advanced.
- Do not treat a snapshot root that differs from the diff hash as corruption: a seal can fold into that nonce after the diff was stored, and replaying would drop it. `RestoreStateWithFloor` fails closed if the floor cannot be verified rather than serving L0 from an unverified one.
- A host the cursor does not name is at 0. A cursor past the snapshot nonce can only be a host's unverified claim and is clamped.
- A snapshot is used only when its nonce is at most the stored `latest_nonce`. One ahead of it is ignored and recovery replays from 1; nothing may then be validated or backfilled against the ignored nonce, or a complete history reads as missing its tail (`TestRecoverSession_IgnoredFutureSnapshotRecovers`).
- The backfill and the replay both read through the storage page reader, which returns `storage.DiffGapError` for a gap or a missing tail, and `unrecoverableRange` turns that into `ErrLocalStateUnrecoverable`. The backfill is checked even when the snapshot is current and nothing is left to replay, because a hole in `s.diffs` strands the host that needs the missing nonce (`TestRecoverSession_BackfillGapUnrecoverable`).
- An empty `meta.Version` (a row written before versioning) falls back to the caller's `boundVersion`, and the rebuilt machine is stamped with it so settlement reports that version; both empty is an error (`TestRecoverSession_LegacyEmptyMetaVersion`).
- `diffsForHost` needs a contiguous range for every host's next nonce, so diffs from the slowest cursor are backfilled into the session (paged and capped). A replay from 1 already covers this.
- Signatures at the final nonce come from the replayed records, or from the store when nothing was left to replay (`restoreSignaturesFromStore`); missing ones are refilled by `CollectSignatures`.
- `WarmUnfinishedHeaders` reads header rows from the lowest unfinished start, so later timeout checks and the chat gate have heights that no diff record carried.

Tests: `TestRecoverSession_HappyPath`, `TestFlushSnapshot_RetiredEscrowRebuildsWithoutReplay`, `TestNewHTTPSession_RecoverErrorReleasesPeerConn`.

### What else is rebuilt

- Applied transaction keys are re-read from the journal. A gap ends the re-seed and is tolerated (dedup is best effort), any other read error fails recovery.
- Validation observation rows stay on disk through a tail replay or a snapshot restore and are rebuilt only when an earlier rebuild cleared them and did not finish. That retry is best effort: they are not state, and a failure keeps the mark for the next start. A rebuild from nonce 1 and a non-gap dedup-key read error fail recovery.
- The heartbeat producer is rebuilt from the log (spec §10.4). A turn is named by the nonce its span opens at, so there is no counter to carry. The wall time of the last turnover is not persisted, so a recovered quiet session is due at once; an in-flight turn still suppresses the next span until `TurnTimeout`, measured from recovery.

Tests: `TestRecoverSession_HeartbeatContinuesTurnStart`, `TestRecoverSession_ChangedHeartbeatConfigAffectsFutureCadenceOnly`.

## Unrecoverable state

`ErrLocalStateUnrecoverable` is only for a proven integrity failure in the persisted history: a nonce gap or wrong nonce, a missing tail (which would otherwise recover silently behind the hosts), a root mismatch on replay, or a finalizing session without a finalize nonce. The gateway deactivates and skips such an escrow. I/O errors, a full disk and chain timeouts stay fatal and unclassified, so rotation cannot mint replacements into a broken environment.

Tests: `TestFinalize_RefusesFinalizingSnapshotWithoutFinalizeNonce`, `TestNewHTTPSessionClassifiesNonSequentialReplay`, `TestNewHTTPSessionOpenStorageFailureStaysFatal`.
