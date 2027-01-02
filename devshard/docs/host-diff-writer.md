# Host: applying, persisting and catching up on diffs

Edge cases of the diff path in `devshard/host` (`diff_writer.go`, `challenge_claim.go`, `challenge_page.go`, `reconcile.go`). The persist-first primitives it uses are in [state-machine.md](./state-machine.md#persist-first).

## One writer per host

Every incoming diff goes through `diffWriter`. Requests queue their diffs; one worker takes all that is queued, validates it as one chain, writes it in one storage batch and commits it to memory. Requests arriving during a batch share the next one, so N concurrent catch-up chunks cost one transaction per round instead of one per diff. At most one worker runs per host, and it exits when the queue is empty.

- `h.mu` is released while a batch is queued and written, and `applyDiffsLocked` returns with it held again. At most `applyChunkNonces` (200, the gateway's catch-up chunk) diffs are validated per hold.
- Because the lock is dropped, a store catch-up can apply a nonce while its batch is being written. `CommitValidated` then returns false, which is not an error.
- The creator's signature is checked before a diff is queued, so that a diff relayed by someone else cannot hold a nonce against the creator's own copy. Diffs before the first bad signature are still applied, then its error is returned.
- Two queued copies of a nonce are the same diff if what the creator signed is equal (`sameDiff`); differing signature bytes apply the same state.
- A waiter fails if any of its diffs is still ahead of memory at the end. A committed diff is reported as newly applied once, to the first waiter that succeeded with it, as if the requests had run one after another: heartbeat acks and receipts key off it.

Test: `Host_ChunkIsOneBatchWrite`, `Host_QueuedRequestsShareOneBatch`, `Host_SharedBatchReportsEachNonceOnce`, `Host_RelayedDiffQueuedFirstDoesNotFailTheCreatorsRequest`, `ApplyRunReleasesLockBetweenChunks`.

### Cancellation and deadlines

A request cancelled before the worker takes its diffs (`taken`, set under `diffWriter.mu`) writes nothing. Once taken, the batch runs to completion for it. `batchContext` is cancelled only when every waiter has cancelled, and has a deadline, the latest of the waiters', only when every waiter has one. An expired deadline is not a cancel: a batch that runs out of time reports storage busy.

Test: `Host_CanceledQueuedRequestWritesNothing`, `Host_CancelDuringWriteCommitsButReturnsNoReceipt`, `Host_StorageBusySurfacesAndLeavesMemoryUnchanged`, `Host_PersistFirst_FailureLeavesMemoryUnchanged`.

`diffWriter.claims` is guarded by `h.mu`.

## Gaps and stale replicas

A diff above `LatestNonce + 1` is healed from durable storage first (`applyDurablePagesLocked`). This is how a standby replica with stale memory catches up; `CatchUpFromStore` does the same on a mempool poll, so that a survivor can take over work a stopped owner released.

- Pages are read with `h.mu` dropped, `LatestNonce` is re-read before each, and already applied records are skipped, so a concurrent apply that reaches the target returns success.
- A durable record is applied without `AppendDiff`.
- `loadOneDiffPage` returns the contiguous prefix before a hole; the next call, starting at the hole, reports it. The host returns `ErrReconcileGap` when the store cannot supply a contiguous range.

Test: `Host_ReconcileFastForwardOnGap`, `Host_ReconcileGapIncomplete_StopsAtHole`, `Host_ReconcileGapAtStart_DoesNotApply`, `Host_CatchUpFromStore_ConcurrentApplyIsNotRepeated`.

State snapshots are taken every `SnapshotInterval` (500) nonces and on entering settlement: copied under `h.mu`, marshalled and written outside it. Periodic snapshots never overlap each other; the one taken on entering settlement skips that guard and can run alongside one.

## Challenge claims

A challenge request applies a range that may overlap other challenge requests. `applyClaimedDiffsLocked` publishes a contiguous `nonceClaim` before decoding it, so that others wait instead of decoding the same nonces.

- Nonces at or below latest are not decoded. Nonces an active claim covers are waited on.
- Decoding and signature checks run without `h.mu`, one diff at a time, each signature checked before the next wire is decoded. A bad one stops the run and the prefix before it is applied. A decode failure applies nothing.
- A context cancelled during the checks must not queue the batch. The claim ends, and a waiter applies the nonces from its own bytes.
- A claim stacked on another waits until the lower batch is in the writer queue (`queued`), not until it is applied: the writer takes the queue in order, so a batch queued first applies first and two batches can share a round. It waits at most half the remaining deadline (`stackedWaitContext`), leaving time to answer a gap error instead of hitting the request deadline.
- Keep a pointer to the lower claim itself. A signature failure shrinks its `to`, and a search for "the claim ending at start-1" would miss it.
- A stacked claim whose lower one did not land is retried once, whatever error the writer reported, because a shared batch returns that error and not `ErrReconcileGap`.
- A hole stops the run: the prefix applies and the next pass reports the gap. Never return success for the page.
- A request waits on others at most `challengeClaimAttempts` (8) times. A wait on a failed claim that has left the list does not count, so failing signatures cannot use up the cap. A failed claim still listed does count, or the loop would spin.
- `queued` is closed at most once, `ended` is set under `h.mu`, and `done` is closed once and never replaced, so a blocked waiter does not race with the claimant.

Test: `ChallengeClaimsDecodeEachNonceOnce`, `ChallengeBadSignatureStopsTheDecode`, `ChallengeClaimantCancelBeforeWriterWaitersApply`, `ChallengeStackedWaitCapReturnsGap`, `ChallengeStackedShrunkLowerClaimDoesNotApplyPastTheHole`, `ChallengeFailedClaimWaitDoesNotBurnTheCap`, `ChallengeHoleAfterAPrefixReportsTheGap`.

## Challenge pages

A page holds at most `ChallengePageMaxBytes` (4 MiB) of allowance, stored `txs_proto` length plus `ChallengeDiffWireOverhead` (128) per diff for nonce, signature, state root and tags, and at most `ChallengePageMaxNonces` (8192) nonces. The first diff is always taken, so an oversized diff is a page by itself. A hole in the sizes ends the page before it. The payload rides with the last page when it fits (`pageFitsPayload`, which needs no decode). `CatchUpChunkSize` (200) bounds one catch-up, chat or verify request from a gateway.
