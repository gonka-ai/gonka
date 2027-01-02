# Timeouts in the user session

How `user.Session` decides that an inference is owed a timeout, collects votes and reports the result. The sequencer is described in [the user session](./user-session.md). Tests are in `devshard/user`.

## Waiting and voting

The gateway tracks one outcome per nonce (`nonceOutcome`).

- `HandleTimeout` is `WaitTimeoutDeadline` followed by `VoteTimeout`. Race cleanup calls them separately so that nothing, and in particular the drain barrier, is held while waiting; finalize is never blocked on a sleep.
- `VoteTimeout` never sleeps for a future deadline. It refuses to wait under a caller that expected a due vote, and reports `needsWait` when a recovery receipt started the inference, so the caller waits for the execution deadline off the barrier.
- `TimeoutReady` is one pass with no sleep and no floor push. A refusal with a queued confirm publishes it, and if the record then is `Started` the refusal is handed off, not voted.
- The sleeping wait does not publish a queued confirm, because publishing can block on the confirm barrier; `VoteTimeout` reports `confirmed_before_vote` for one.
- A queued confirm stamp ends a refusal wait, but an execution deadline is voted only once the record is `Started`. A dropped receipt cannot support an execution timeout: the refusal path can recover it or refund the still-pending record. Before an execution vote the queued `ConfirmStart` is published so that verifiers judge the same state.
- A finish can close a record before the deadline, so a wait rechecks every `timeoutClosePollInterval` (zero disables it) and publishes a queued finish. A finish that did not apply is not evidence that work completed, and the vote still runs.
- `sleepRefusal` takes the `confirmWait` channel before it checks `inferenceConfirmed`: a receipt in between closes the channel the `select` is about to watch, and one that landed earlier is visible to the check.

Tests: `TestHandleTimeout_RecoveredReceiptContinuesToExecutionTimeout`, `TestHandleTimeout_DroppedReceiptFallsBackToRefusalVote`, `TestHandleTimeout_PendingFinishClosesBeforeDeadline`, `TestHandleTimeout_WaitStopsWhenRecordCloses`, `TestAReceiptEndsTheRefusalWait`.

## Outcomes a caller must distinguish

- `ErrNonceFinishedWhileWaiting` is not a failure: the work exists and no timeout is owed.
- `ErrTimeoutNotApplied` is a timeout the group would not carry. It arrives wrapped, because callers separate a settled vote from an unsettled one by unwrapping; unwrapped it reads as success.
- A vote whose diff was sent but did not apply is reported as such, not counted as applied. A record already timed out by a peer's diff counts as taking effect.
- `ErrInferenceMissed` reports a miss applied on chain by `HandleErrorMiss`, which is the successful end of the miss path.
- `IsNonceCanonicalFinished` is the timeout gate; see [pinned finishes](./user-session.md#pinned-finishes).

Tests: `TestHandleTimeout_UnapplicablePendingFinishStillVotes`, `TestHandleTimeout_DroppedPendingFinishFallsThroughToVote`.

## Deadlines

### Legacy mode

`devshard-0.2.x-v6` uses a wall deadline: an anchor plus the refusal or execution timeout plus `TimeoutBuffer` (5 s, so verifiers have passed their own deadline before the proxy fires). The anchor is the confirm time while that confirm is queued or the record has started, otherwise `sendTime`.

- A zero `sendTime` is the restart path and uses the record's `StartedAt`. A missing anchor keeps the deadline ahead; it is not the Unix epoch. The epoch itself is a real, past anchor, which a live attempt can pass.
- A `Pending` record whose confirm was dropped is not confirmed: the stored time is cleared and the refusal arm applies.
- It does not invent `time.Now()` and does not read the header map for the deadline.
- A clock exactly on a refusal deadline is not past it (`refusalPast`), while the vote gate treats the deadline instant as due (`deadlineNotReached`), matching the v6 wall check.

### Header mode

With `HeightsyncTimeoutClock` deadlines come from stamps: refusal from `time(StartedAtHeight)`, execution from the carried `ConfirmedAtTimeMs` or the header map row, with no `TimeoutBuffer` and no wall trigger; a live `sendTime` does not open the challenge.

- A map row whose hash differs from the record's `ConfirmedAtBlockHash` or start hash is a miss. The floor index is not consulted, since a confirm can sit below the running floor maximum and still have a row. `StoredAt` never asks the filler.
- A stamp miss wakes again after `headertime.FeedPoll` (250 ms) and the challenge stays closed. For execution the wake is stretched while the local confirm wall has not passed, and feed-behind is logged once it has; the wall instant does not open the challenge.
- `confirmed_at` is only the feed-behind log, never the due time. A header time that disagrees with the carried one is logged and the deadline keeps `ConfirmedAtTimeMs`.
- `floorStampCandidateLocked` and `resolveStampTimeLocked` give a stamp the gateway is about to sign the floor time when the map misses, instead of zero.

Tests: `TestLegacyZeroSendTimeUsesStartedAt`, `TestLegacyZeroSendTimeWithoutStartedAtIsNotEpoch`, `TestLegacyRefusalOpensOnWallDespiteStampNotDue`.

### Unarmed timeouts

An inference that can never grow a timeout is `timeoutUnarmed`: in legacy mode the wall anchor for its status is missing (a missing height does not make it so); in header mode it has no stamp height and no carried time. A missing header-map row stays armed and the completion retries.

### Shadow comparison

In legacy mode, once the wall deadline has passed, the session also computes what the stamp deadline would have said and counts a disagreement once per nonce and kind (a refusal sample does not suppress a later execution one). Inputs are copied under `s.mu` and the map is read after releasing it. A missing stamp is remembered and is not a mismatch. Label checks such as `inferenceConfirmed` do not read the map or record a mismatch.

Tests: `TestLegacyMismatchIsOncePerKind`, `TestLegacyBothDueDoesNotWarn`, `TestHeaderStampDueDoesNotShadowWall`.

Durations too large for `time.Duration` saturate rather than wrap into the past.

## Collecting votes

`CollectTimeoutVotes` asks non-executor hosts and returns accept votes and the recovery transactions copied from reject responses.

- One request per validator address, and every slot of the executor's validator is excluded, so a multi-slot executor cannot vote on its own timeout through another slot.
- An execution vote drops the prompt before any verifier, including an in-process one, so the body cannot leave the process.
- Each verifier receives only the diffs it is missing, at most one chunk; a verifier further behind is caught up first. `extra` diffs are for tests and are `nil` in production, so a long-lived session never puts its history beside the payload.
- A vote is verified before it counts (`verifyTimeoutVote`, `verifyErrorMissVote`). `applyTimeout` and `applyErrorMiss` reject the whole message on the first bad vote, so one spoofed slot would discard an honest quorum still in flight. `HasSufficientTimeoutVotes` counts weight once per validator address, as `applyTimeout` does.
- Once the threshold is met the context is cancelled, which stops in-flight RPCs and waiters in the queue.
- A host that fails is skipped.

An error-miss binds its votes to the response hash of the applied `Finish` if there is one, else of the `Finish` submitted with the miss (`errorMissResponseHash`).

Tests: `TestCollectTimeoutVotes_WeightEarlyExit`, `TestCollectTimeoutVotes_ExecutionDropsPrompt`.

## Recovery transactions

A reject response may carry transactions that still move the record. A refusal keeps the receipt and a verified finish; an execution timeout keeps only a finish, since a `ConfirmStart` cannot move a `Started` record. Recovery counts only when the record actually changed (`recoveryLanded`): a finish copied but rejected by apply leaves it `Started`, and then the vote stands.

Tests: `TestHandleTimeout_ExecutionTimeoutIgnoresConfirmStartRecovery`, `TestHandleTimeout_ExecutionRejectRecoversFinish`, `TestHandleTimeout_RecoveryDropsInjectedStartAndUnsignedFinish`.

## Verifier queue

Every `VerifyTimeout` takes a slot in a per-verifier semaphore, shared by the whole process (`SharedVerifierQueue`, replaceable with `WithVerifierQueue` in tests), so many escrows cannot stack unbounded requests on one validator. Different verifiers are still asked in parallel.

- `MaxConcurrentVerifierRPCs` is 32. With one slot a wave of timeouts waited behind one hung mempool fetch and dropped votes that never left the gateway. Refused-timeout verification (`ChallengeReceipt`) is heavier and shares the cap.
- A waiter gives up after `VerifierQueueWaitTimeout` (120 s). This bounds goroutines under a hung verifier (arrival rate times the wait) and means no vote older than that is ever sent. It is counted as a verifier error and collection continues.
- A context cancelled at the end of the wait skips the RPC, so neither the verifier's time nor the slot is spent.
- `release` is called exactly once after a successful `acquire`. A round whose own wait expired is no longer counted in `snapshot`, so `waiters` means others still queued. `VerifyTimeoutSlowLog` (15 s) logs a slow call, and the expired-wait log spells out at most `inflightSnapshotLimit` occupying RPCs with an exact count.
- While holding its slot, a vote the verifier never answered (`transport.IsTransientWriteError`) is sent once more; a vote is idempotent.

Tests: `TestCollectTimeoutVotes_SerializesPerVerifier`, `TestCollectTimeoutVotes_DifferentVerifiersRunInParallel`, `TestCollectTimeoutVotes_WaitTimeoutDropsStaleGoroutines`.

## Failure classes

One class stands for a whole voting round: the one that failed most, with ties broken the same way every time (`dominantVoteError`, `TestDominantVoteError_ReportsTheClassThatFailedMost`, `TestDominantVoteError_BreaksTiesTheSameWayEveryTime`). Vote failure classes are a small fixed set because they become part of an accounting counter key, where every distinct value multiplies rows: an expired queue wait, an RPC timeout, unreachable (including a round abandoned before the RPC left) and the classes of the host's error statuses. The dominant class is reported, ties broken alphabetically. Do not put an error string or a host name into a class. `errVerifierQueueExpired` (never got a slot) and `errVoteNotSent` (abandoned after the slot was won, before the RPC left) exist so that a deadline the verifier never saw is not read as one it failed to answer.

## The timeout sink

`WithTimeoutSink` is the gateway's scheduler. `nil`, the default, registers nothing. It receives timeout facts under the session lock, so it must not call back into the session. A recovered session attaches one lane once and a second attach is ignored (`AttachTimeoutSink`). `ChainMaxKnown` reports that `SetChainMaxNonce` replaced the unknown value.
