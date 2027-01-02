# Height floor, block-time clocks and restore

Edge cases of the height-sync half of `devshard/state`. The protocol rules for heartbeats, acks, turns and disputes are in [height-sync-errors-and-disputes.md](./height-sync-errors-and-disputes.md); this document says what the state machine must keep true when it applies them. Transaction rules are in [state-machine.md](./state-machine.md).

## The floor

Every reference height written to a diff must not be below the floor, the highest height stamped before that nonce. Only host-signed first-party stamps raise it: a height ack (`slot_id`), a finish (`executor_slot`) and the executor's confirm (the executor of record, so no wire field is needed). The sequencer's own legs are judged against the floor and never move it. A leg the log cannot attribute is still judged; it just does not vote.

The floor never falls, including across a chain reorganization: parties carry the floor's value until the live branch passes it. Producers stamp `max(own tip, floor)` or omit the stamp, so a party that is behind is never put in an impossible position.

The floor is folded only on apply (`observeHeightSync`), never at the transport edge. A refusal there is a local admission decision about one exchange, and the same diff arriving by catch-up or gossip has no envelope to refuse. If admission fed the floor, two honest verifiers would hold different floors and judge every later diff differently.

`FloorIndex` stores running maxima only. A confirm that falls between two maxima is not in it, so the execution deadline uses the record's carried confirm time and reads the stored header row by height only when there is none. A nonce whose history is pruned is unknown even on a ready floor; that is an error (`ErrStampNotFloor`), and it is not the same condition as `floorReady` being false.

Test: `HeightSyncFloor_SequencerHeartbeatDoesNotRaise`, `HeightSyncFloor_ReorgReturnsToTheLiveBranch`, `HeightSyncFloor_AdmissionRefusalCannotSplitTheFloor`.

The size of a raise is judged where a transaction is composed, not in the fold. Do not add a raise bound to the fold: nothing lowers F, so a bound could hold the escrow's clock at an old value for the whole session. Test: `TestHeightSyncFloor_PoisonedLowFloorIsRepairedByAnHonestHost`.

## Stamp on a start and a confirm

A start must carry exactly the floor's height and hash (`checkFloorStampLocked`). While the floor is empty, protocol tags for which `StartRequiresFloor` is true reject every start; earlier tags accept an unstamped first start so that a stored session still replays, and reject a stamped one.

A confirm (`checkStartStamp`) may be unstamped only when the start carried no floor. A stamped confirm on a start with no floor may name any block (the host's tip, which is what first raises the floor). Otherwise it must name the start's block exactly or a higher one; the same height with another hash is rejected. Both timeout clocks rely on this rule.

Test: `StartMustCarryExactlyTheFloor`, `StartOnNewProtocolRejectsEmptyFloor`, `StartOnPreviousProtocolAllowsEmptyFloor`, `ConfirmSeedsTheFloorWhenTheStartHadNone`, `ReceiptOutlivesThePrunedFloorHistory`.

## Carried time, not the header map

Each floor point keeps the block time its claim carried; the first non-zero time for a (height, hash) wins, and later disagreements are logged. Decisions use that carried time. The header map never supplies the floor's clock: a stored row with the same hash and another time is only a warning, both on apply and when the poller fills the height later (`warnDeferredStampTimeMismatches`), which changes neither state nor floor.

A floor point with a height but no time gives `ErrFloorTimeMissing`. No clock waits for the header map: `waitFloorTimeIfMissing` is a no-op, and `withResolvedDecision` takes the lock and runs. Never call `HeaderTimeMs` (which may fetch or wait) under `sm.mu`; use the stored row (`StoredAt`, `LookupHeaderTimeMs`).

Test: `FloorPoint_DisagreeKeepsFirst`, `FloorPoint_LegacyZeroUntilFilled`, `ApplyStamp_LaterMapDisagreeWarns`, `ApplyTimeout_StillIgnoresMap`, `TimeoutDue_DoesNotFetchUnderLockWhenFloorTimeMissing`.

A header source that implements `HeaderTimeWatch` calls its `Watch` callback when a header time is stored. The chat gate and the deferred stamp-time warnings wait on that signal; do not replace it with polling under the session lock.

## The three clocks

| Clock | "Now" | Anchor | Used by |
|---|---|---|---|
| Seal and drain | carried time of the newest floor point at least `SealDrainFloorLagBlocks` (4) below the floor (`settledFloorPointLocked`) | carried stamp time only | auto-seal, settlement drain |
| Timeout due | carried time of the current floor (`floorPointLocked`) | carried stamp time, else the stored map row | gateway trigger, verifiers (`TimeoutDue`, `TimeoutRemaining`) |
| Refusal proof window | carried time of the current floor | start time | `RefusalProofClosed` |

- While the lagged point does not exist or has no time, auto-seal does not seal finished records, and a drain that needs it fails.
- The map fallback for a missing anchor exists only on the timeout-due path. A missing row is `ErrHeaderPending` and another hash is `ErrHeaderMismatch`. The drain clock never reads the map: replicas with different maps would settle differently.
- An interval is due when `floor time - anchor >= window`. Window arithmetic saturates, so a huge configured window cannot wrap into an immediate timeout.
- `RefusalProofClosed` is true for a pending record once the floor passes the refusal mark plus `RefusalProofWindowSeconds`. It is a function of journaled state, config and a protocol constant only, so every verifier that has the journal agrees. It is never true for a record with no start time.

Test: `TimeoutCountsBlockTimeNotHeights`, `OneSlowBlockCoversTheWholeWindow`, `SealClockReadsCarriedFloorTime`, `LargeTimeoutWindowDoesNotOverflowIntoAnImmediateTimeout`, `RefusalProofClosesOnTheFloorAndNeverForAnUnarmedRecord`, `Issue12_SealNonce_FullVsEmptyMapEqualRoots`.

## Checks that apply makes on a stamp

Apply rejects only what is decidable from the log: on tags that require stamp times, a stamped message with `observed_time_ms <= 0` is `ErrStampTimeMissing` (not `ErrHeaderPending`; earlier tags accept 0), and a confirm dated before the start is rejected. A map miss keeps the carried time. Apply logs, and never rejects, a map row that disagrees, a time before the previous floor's time, and a time before the newest stored block on a stamp at or above that block.

## Checks that only the composer makes

These reject or omit on the composing gateway, and on challenge evidence where noted. Each depends on the local map, clock or tip, so it must not become a reason to reject on apply.

| Check | Effect | Also on evidence |
|---|---|---|
| Confirm or finish dated before the newest stored block, on a stamp at or above it | rejected as backdated | yes |
| Confirm dated before the stored block at its height | rejected | yes |
| Host stamp more than `StampFutureSkew` (30 s) ahead of the installed wall clock | rejected | yes |
| Host stamp above the floor and more than `D` past the polled tip, within `max(HostRaiseRejectBlocks, D)` | signed, with a warning | no |
| Host stamp above the floor and further than that (10 blocks by default) past the tip | omitted | no |
| Ack hash that differs from the polled header or from an accepted host ack | left out, not retried | `HeightAckHashDisagrees` |

A finish is omitted whole, because its stamp is inside the proposer signature. Omitting keeps one host from pinning the floor far ahead of the chain while a gateway feed a few blocks behind still accepts an honest receipt. A stamp at or below the floor is only a carry and is never omitted. The raise check reads the polled tip, and the future check reads the wall clock installed with `WithStampWallClock`. A missing header row is not an ack mismatch, because the poller may still be catching up. A replica applying a committed diff records a mismatched ack and logs it; it must not reject it. The newest-block check reads a header source that reports its latest block.

Test: `ComposeDropsHostRaiseAboveTip`, `ComposeWarnsOnAHostRaisePastDAndOmitsOnePastTheRejectBound`, `ComposeKeepsAReceiptStampedJustAheadOfALaggingTip`, `ApplyFutureStampWithoutWallClockKeepsTime`, `CommittedAckStillAppliesWhenThePolledHashDiffers`, `AckAppliesWhileTheHeaderMapIsBehind`.

## Log plane and forced turns

Heartbeats and height acks are accepted while the session is active, after `CheckDiffLogPlane`. The ack's signer check at that stage uses `CheckWarmKey` and must not bind, because the composer runs it on prefixes it may drop; the binding is written when the transaction is applied. Marks are recorded only on the apply path: a trial buffers them in `marksDeferred`, and a rejected apply discards them. The composer runs the checks without recording marks, and counts a reject only where it actually drops the transaction. A forced turn that opens while one already covers the nonce is ignored. The apply path has no context of its own, so the block-oracle lookup gets `context.TODO` and cannot block or be cancelled.

Test: `LogPlane_DeterminismAcrossVerifiers`, `LogPlane_ApplyDiff_FabricatedAckRejected`, `ValidateDiff_FailedApplyTxDoesNotLeakMarks`, `ApplyLocalBestEffort_UnboundWarmAckDropped`.

## Restore

`RestoreState` and `RestoreStateWithFloor` rebuild the turn tracker and floor by folding diffs `1..LatestNonce` page by page (`foldHeightSync`), on a private copy of the state and without `sm.mu`, then swap state, tracker and floor in together. Readers see the previous state until then.

- The journal is preferred, because only it reconstructs the turn tracker. A snapshot floor is installed only when the journal cannot be read, and then the tracker is only seeded with the last completed height and latest turn start.
- The snapshot already restored the forced-turn flags. The fold advances them page by page, so a failed page must put all of them back before falling back to the snapshot floor. A new height-sync flag written by the fold must be added to that save and restore.
- With `LatestNonce > 0` and neither source, restore fails with `ErrFloorNotRestored`. An empty floor would switch the floor rule off and split this replica from those that rebuilt it. `floorReady` stays false and apply refuses.
- `ExportHeightSyncFloor` returns nil unless the floor is ready. A present blob is installed as the floor whenever the journal cannot be read, so writing out an empty one would turn "could not rebuild" into "the floor is empty".
- The refold has no header source; times come only from the journaled transactions. Check any change to `floorClaims`, or to what apply feeds the floor, against restore as well as apply.

`WarmUnfinishedHeaders` asks the header map, without waiting, to catch up from `LowestUnfinishedStartHeight` (zero means no live unfinished record with a start height).

Test: `HeightSync_SnapshotRestoreAgreesOnRootAndFloor`, `HeightSync_RestoreGetDiffsErrorFailsClosed`, `HeightSync_FailedPagedReadInstallsSnapshotFloor`, `HeightSync_RestoreFoldsWithoutTheLock`, `HeightSync_PagedFoldMatchesAppliedJournal`.
