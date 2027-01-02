# State machine: applying diffs, transaction rules, signers, settlement

Edge cases of `devshard/state`. The gateway composes diffs with this package and every host verifies and applies them with it, so a change here changes what replicas agree on. The state root is specified in [state-root.md](./state-root.md), heights, clocks and restore in [height-floor.md](./height-floor.md).

## Apply must be deterministic

No accept or reject decision on apply depends on the local header map, the wall clock or the gateway's polled tip. Replicas differ in all three, and a rejection based on any of them splits the group on a signed diff. Apply reads the header map only to log. Checks that need local knowledge run where a transaction is composed or where challenge evidence is judged, and on apply the same condition only logs. Consensus arithmetic uses integers, never floating point.

The one decision that can reach the chain is admitting a warm key that no slot has bound. The binding is stored in state and travels with the diff as a warm-key delta, so replay needs no chain access.

## Rejecting a diff

`applyCore` refuses the whole diff, nonce included, when any of these fails, checked in this order: the nonce is `LatestNonce + 1`; there is at most one `MsgStartInference` and its inference id equals the nonce; there is at most one forced height-sync turn; the height floor is restored (`floorReady`, else `ErrFloorNotRestored`); the log-plane checks pass; every transaction applies; the balance covers `FeePerNonce`; the settlement drain and the auto-seal sweep succeed; the computed root equals `post_state_root` when one is given. `ApplyDiff` and `ValidateDiff` check the user signature first.

The fee is charged after the transactions and only while the phase is still active. The diff that carries `MsgFinalizeRound` flips the phase first, so neither it nor any later diff is charged.

Test: `ApplyDiff_AtomicRollback`, `ApplyDiff_FeePerNonce_InsufficientBalance_Rollback`, `ApplyDiff_FeePerNonce_NotChargedDuringFinalization`.

## Replaying a stored diff

`ApplyLocalPersisted` and `ApplyLocalPersistedRecord` replay a diff this node already accepted and stored. They are the only paths that relax policy, and only for checks that guard the creation of new work: today the `MinReservationTokens` floor on a start, gated on `replayingPersisted`. Such a diff is already part of a recorded root, so refusing it would only keep the node from starting. Do not put any other kind of check behind `replayingPersisted`, and write that flag only under `sm.mu`. Replay uses the carried stamp and floor times and ignores the legacy `HeaderTimes` fields on a `DiffRecord`.

Test: `ApplyPersisted_ReplaysAnInferenceWrittenBeforeTheFloor`, `ApplyPersisted_DoesNotRelaxTheFloorForNewWork`.

## Writing state inside an apply

Apply mutates the live maps in place and journals the inverse of every write (`mutationJournal`). A rejected or trial apply is undone from the journal, so a write that bypasses the journal survives a rejection.

- Write a record through `inferenceForWriteLocked` or `putInferenceLocked`, and host stats through `hostStatsForWriteLocked`. The first write to a key keeps the old pointer in the journal and gives the live map a shallow copy.
- The shallow copy shares every byte slice on the record (`PromptHash`, `ResponseHash`, `ServedHash`, `StartedAtBlockHash`, `ConfirmedAtBlockHash`). Replace those slices; never write into them. `SealedAcc` is the same: it is only replaced with a new slice, which is why the journal and the summary snapshots can keep the old slice header.
- A new non-map field that apply can write must be added to `journalScalars`.
- The turn tracker and floor index are cloned before their first write in an apply.
- Every return after `beginJournalLocked` goes through `closeJournalLocked`, which undoes the apply unless `kept` was set.
- The host's owed-validation set is outside the state root but journaled with the records, so a rejected apply leaves no stale id.

Test: `JournalPathsMatchDirectApply`, `JournalHeightSyncPathsMatchDirectApply`, `JournalUndoesEarlierTxInFailedDiff`, `JournalPreviewKeepsUntouchedObjects`.

## Persist-first

The order is validate, persist, commit. `ValidateDiff` and `PreviewLocalBestEffort` apply, record the post-state of every touched key, undo, and return a `ValidatedDiff`. `CommitValidated` writes those values back without applying again.

- `CommitValidated` returns false and changes nothing unless the handle has a journal and its nonce is still `LatestNonce + 1`. The journal is only valid against the state it was recorded on, and every apply advances the nonce. `InjectWarmKeys` changes warm keys without advancing it, so keep it out of the span between a validate and its commit. The caller treats false as "another writer committed this nonce". Do not add a mutation of consensus state that leaves the nonce unchanged.
- Observability writes and height-sync marks made during a trial are buffered in the handle and flushed on commit, so a diff that never persisted leaves nothing behind. The row is built during the trial, because the record is restored afterwards. A failed flush is logged and does not fail the commit: recovery rebuilds the rows from the diffs.
- `ValidateDiffs` stacks trial applies, each on the previous post-state, and undoes all of them before returning. It returns handles for the valid prefix plus the error that ended it; a bad user signature truncates the run at that diff. Commit the handles in order.
- The owed-set gauge is published only for an apply that was kept or redone.

Test: `ValidateDiff_DoesNotCommit`, `ValidateDiffs_ChainCommitEqualsSequentialApply`, `ValidateDiffs_StopsAtFirstInvalidDiff`, `ValidateDiffs_BadSignatureTruncatesRun`, `JournalStaleCommitKeepsOtherWriter`, `PersistFirst_ObsDeferredUntilCommit`, `ValidateDiff_MarksFlushOnlyOnCommit`.

## Composing a diff

`localBestEffortJournaled` (behind `ApplyLocalBestEffort` and the previews) is how the sequencer builds a diff from pending transactions that may be stale. Each transaction applies under a savepoint and a failed one is dropped.

- `MsgStartInference` is mandatory: if it fails the log plane or apply, the whole composition fails.
- A height-sync transaction must pass the log plane here, on the growing applied set, because apply only checks that it is admissible and hosts reject a diff whose log plane fails. An invalid one is dropped so that a stale ack in the mempool cannot stall a heartbeat. If nothing applies and something was rejected by the log plane, composition fails and the nonce is not consumed, except in `PreviewPendingBestEffort`, which returns a handle with no journal.
- Once the session is finalizing, heartbeats and height acks are skipped before the log plane, so a leftover ack cannot abort the finalization rounds.
- These checks belong here, because they use local knowledge: ack hash mismatch, stamp in the future, executor stamp clock, host raise past the polled tip. See [height-floor.md](./height-floor.md#checks-that-only-the-composer-makes).
- A transaction dropped with `ErrHeaderPending` is returned in `Deferred`. A dropped confirm is logged as a warning, because it is queued once and its inference then stays pending. Other drops are debug: mempool transactions are gossiped repeatedly and stale ones are ordinary.
- `PreviewPendingBestEffort` subtracts the required transactions from the byte budget first. The first optional transaction that does not fit holds back every later optional one, which keeps their order. If nothing applies, the handle has no journal and cannot be committed.

Test: `ApplyLocalBestEffort_LogPlaneInvalidFailsBeforeNonce`, `ApplyLocalBestEffort_LogPlaneInvalidAckDroppedKeepsHeartbeat`, `ApplyLocalBestEffort_FinalizingDropsHeartbeatAndAck`, `BestEffort_WarnsWhenItDiscardsAConfirmStart`, `BestEffort_DoesNotWarnOnOrdinaryStaleTransactions`, `BestEffortRejectedValidationDoesNotBindWarmKey`.

## Transaction rules

### Start

`max_tokens` must be at least `MinReservationTokens`: the executor's payload check refuses a smaller reservation, so the inference would sit pending until a timeout or the settlement drain. The id must not be live or sealed. The executor is `group[inference_id % len(group)]`. A start with `observed_time_ms` is dated no earlier than the floor it copies, because the refusal deadline and the proof window count from that time; a difference is logged.

Test: `ApplyDiff_StartInference_RejectsMaxTokensBelowFloor`, `ABackdatedStartIsRaisedTheSameOnEveryReplica`, `AStartDatedAwayFromItsFloorIsWarnedWithBothTimes`.

### Confirm

`checkReceiptLocked` rebuilds `ExecutorReceiptContent` from the record and the message and verifies the executor signature over it, so a field added to the receipt must be added both here and where the host signs it. The stamp rules are in [height-floor.md](./height-floor.md#stamp-on-a-start-and-a-confirm). A stamped receipt anchors the record to the block it names; an unstamped one, allowed only when the start carried no floor, takes the floor as of its own diff, which may no longer be empty. The confirm may not be dated before the start.

Test: `ConfirmMayRaiseAndAnchorsOnItsOwnStamp`, `ApplyConfirm_TimeBeforeStartRejects`, `ConfirmStart_TamperedObservedHeightFailsExecutorSig`.

### Finish and error miss

A finish charges at most the reserved cost and releases the rest. `MsgErrorMiss` applies to a finished record with enough votes: it refunds the charged cost, takes it off the host's `Cost`, counts a miss, and removes the finished tally and validation passes that the finish earned.

Test: `FinishInference_CostCapped`, `ApplyDiff_Timeout_Error_UnwindsFinishedAndPasses`.

### Validation and validation votes

- The executor's address can never validate or vote on its own work, through any of its slots.
- A repeated validation from an address that already participated is a no-op, so validations can be batched safely. A repeated vote on an unresolved challenge is `ErrDuplicateVote`.
- On a finished record only the emitting slot is marked in `ValidatedBy`, with the address's full slot weight in the tally. Consumers treat any marked slot of an address as participation.
- While a challenge is open, every validation and vote marks all slots of the address and adds its weight, including a first-phase `MsgValidation` that arrives after the challenge opened. Recording it without weight would burn a voter and could leave the record challenged forever.
- After resolution a validation only records participation and a vote is a no-op.
- A challenge resolves when a side's weight is strictly above `VoteThreshold`, invalid first. The threshold is frozen in the session config.
- Validations, votes and finishes carry the escrow id, which blocks replay across sessions.

Test: `ApplyDiff_Validation_LateFalseOnChallengedInvalidates`, `ApplyDiff_Validation_DuplicateAddress`, `ApplyDiff_ValidationVote_MultiSlotDedup`, `ApplyDiff_ValidationVote_ExecutorAddressCannotVote`, `ReplayAttack_CrossEscrow`.

### Timeout

Whether the interval has elapsed is decided by the gateway's trigger (`TimeoutDue`) and by each verifier before it votes. Apply checks that the reason matches the status (refused needs pending, execution needs started), that the record has a height or carried time to age from, and that accept votes, one per address and weighted by slots, exceed `VoteThreshold`. Apply must stay free of clocks, or replicas would reject signed diffs.

Test: `ApplyDiff_Timeout_WrongReason`, `ApplyDiff_Timeout_MultiSlotWeight`, `ApplyDiff_Timeout_DuplicateVoterSlot`.

A signed message that names another session's escrow is refused with `ErrEscrowIDMismatch`.

## Judging challenge evidence

`CheckEvidence` judges a confirm, a finish, or both against a record, running `checkReceiptLocked`, `checkFinishLocked` and the log plane in the order `EvidenceSequence` gives. Keep those checks shared with apply. A finish for a pending record is judged behind its confirm; without a confirm there is nothing to check. The call mutates nothing and binds no warm key. It reaches the resolver without `sm.mu` held. The gateway calls `CheckEvidenceCached`, which never reaches the chain, because it runs under the session lock.

`RejectFinishProposerSigLocal` rejects a finish before queueing only when local state decides it: the slot is already bound to another key, or there is no resolver. A nil result means "may enqueue", not "authenticated"; `VerifyFinishProposerSig` and apply still decide.

Test: `CheckEvidence_ConfirmThenFinish`, `CheckEvidence_WarmKeyAcceptedWithoutBinding`, `CheckEvidence_BoundWarmKeyWins`, `RejectFinishProposerSigLocal`.

## Who may sign for a slot

`hostSignerCachedLocked` answers from state alone: the slot's cold key, the slot's warm binding, or, only while the slot is unbound, a sibling slot's binding for the same validator (an authz grant is per address, so it is the same fact). `hostSignerAllowedLocked`, the apply path, additionally asks the resolver for an unbound slot and binds the key, which changes the state root. Read-only callers use `HostSignerAllowed`, `HostSignerAllowedAddr` or `CheckWarmKey`, which never bind.

A bound slot accepts its cold key or its own binding. Asking the chain there would admit a second granted key that apply then rejects. `CheckWarmKey` turns a lookup error into a denial; use `CheckWarmKeyResult` where the difference matters. `InjectWarmKeys`, used in replay, never overwrites a binding. The full design is in [signature-verification.md](./signature-verification.md).

Test: `ApplyConfirmStart_BoundSlotRejectsSiblingWarmKey`, `ApplyConfirmStart_SiblingWarmKeyNeedsNoBridgeCall`, `HostSignerAllowed_BoundSlotRejectsSecondGrantedKey`, `HostSignerAllowedAddr_AtMostOneBridgeCall`, `ApplyLocalBestEffort_UnboundWarmAckDropped`.

## Finalization and settlement

The session moves from finalizing to settlement on the deadline alone: `LatestNonce >= FinalizeNonce + len(group)`. In that same apply `drainLiveIntoSealedAccLocked` seals every live record in ascending id order, before the root is computed, so the settlement payload carries no records.

### A record still pending or started at the drain

`settleLiveRecordLocked` uses the carried drain clock:

- Timeout due: the record is marked finished and settled at its reserved cost. A refusal the user wants refunded goes through `MsgTimeoutInference`, which also counts the miss.
- Not yet due, or never armed: the record is marked timed out and the reservation is refunded.
- Challenged and terminal records are sealed unchanged.

If the drain clock cannot be read (for example the floor is not yet four blocks past a carried point) the drain returns the error and the diff is rejected. Settlement does not guess.

Test: `FinalizeDeadlineDrainsLiveIntoSealedAcc`, `V2_FinalizeDrainDeterministicOrder`, `DrainSettle_UndueStartedRefundsUser`, `DrainSettle_ChallengedUnchanged`, `DrainReplay_EmptyMapNoHeaderTimes`.

### Verifying a settlement

`VerifySettlement` recomputes the root from the payload with the phase fixed to settlement, verifies each host signature over `StateSignatureContent{state_root, escrow_id, nonce}` under the signer rule above, counts each cold address once with all its slots, and requires `2*len(group)/3 + 1` slots.

Test: `VerifySettlement_WrongPhase`, `VerifySettlement_SiblingWarmKeySignatures`.

## Validation obligations

`ShouldValidate` samples finished inferences from the host's seed and the inference id with integer-only 32-bit fixed-point arithmetic: a float would let architectures disagree. The probability's numerator is multiplied by 2^32 in 128 bits (`bits.Mul64`), because a plain shift drops bits. `OwedValidation` makes challenged inferences mandatory so that `VoteThreshold` stays reachable, and owes nothing for work the host executed or already took part in. It must stay pure, because the owed set is maintained at each record write.

`SetOwedValidationPredicate` runs the predicate under `sm.mu`, so the predicate must not lock the machine. One host owns a machine; a later call replaces the rule. `rebuildOwedLocked` replaces the whole map and must not run while a journal is open. Older snapshots without an `Assigned` counter keep their roots; a snapshot of v7 or later is rejected (`validateAssignedSnapshot`) when a slot's counter is inconsistent with its live, missed or finished work, when the counters add up to more than the latest nonce, or when all are zero while `SealedAcc` is not.

Test: `OwedValidationSetMatchesScan`, `AssignedSnapshotRejectsMissingV7Count`.

`DeriveSeed` needs at least 8 signature bytes, takes the low 63 bits and maps zero to 1. `ShouldValidate` returns false when `totalSlots <= executorSlotCount`, which also keeps the rate division away from zero. The owed set follows the live inference map, so the settlement drain that seals every record empties it.

## Locking and hot-path reads

`sm.mu` protects the mutable state. `slotToAddress`, `addressToSlots`, the verifier, and the creator address never change after construction and are read without it. `VerifyDiffUserSig` takes no lock and reads the escrow id through `sm.state`, which a restore replaces, so do not run it concurrently with a restore. Functions ending in `Locked` expect the caller to hold `sm.mu`. Inside apply, read the header map through `storedHeadersLocked`, never `HeaderTimes`, which takes the read lock and deadlocks. Header-source hooks are called, and header watches cancelled, without `sm.mu`.

`SnapshotState` deep-copies every record and can hold tens of thousands. On request paths use the narrow accessor: `Config`, `LatestNonce`, `Phase`, `Balance`, `HostStatsFor`, `SnapshotStateNoInferences`, `SnapshotWithInference`, `Inference`, `InferenceExecutorSlot`, `InferenceStatusCounts`, `LiveAndSealedCounts`, `LiveInferenceIDs`, `SealedNonceCount`.

A session store written under a pinned fixture version (`SetFixtureProtocolVersion`, tests only) must record that version, or the recovered session replays under another tag and diverges at the first diff.
