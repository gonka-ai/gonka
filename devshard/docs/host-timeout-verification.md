# Host timeout verification

How a verifying host decides whether to vote for a timeout or an error miss. A "yes" vote lets the user time the inference out, so every check below exists to avoid voting against an executor that did its work. Metrics for these paths are in [verify-timeout-observability.md](./verify-timeout-observability.md).

## Clocks and waiting

When the escrow's timeout clock is the stamped header time (`HeightsyncTimeoutClock`), a verifier compares its wall clock with the stamp time of the start (refusal) or confirm (execution), and may wait up to 60 seconds (`AnswerWait`) on a timer for the deadline. It does not fetch a header or sleep inside the executor call. In legacy mode the wall clock against the recorded `StartedAt` or `ConfirmedAt` decides, as on v6, with no buffer; the stamp comparison runs in shadow (`CompareLegacyShadow`, the function the gateway uses) and never blocks the result. On both clocks a challenge 60 seconds or more early gets no vote and logs a warning, and one less early waits for this verifier's own deadline, so a verifier whose clock runs behind the gateway's still votes.

- A carried `ConfirmedAtTimeMs` is the execution clock even when the map disagrees. A zero carried time falls back to the map row at `ConfirmedAtHeight`, and a miss waits within the same bound.
- The signed start time is the verifier's refusal anchor. The gateway's send time is another value: when it is missing, the gateway falls back to `StartedAt`, then considers the challenge unarmed. Do not merge the two rules.
- A disagreement between the wall and stamp verdicts is counted once per inference and reason.

Test: `VerifierSchedulesOneTimerUnderSixtySeconds`, `VerifierIgnoresSixtySecondsRemaining`, `VerifierExecutionUsesCarriedConfirmTime`, `LegacyVerifierOpensOnWallDespiteStampMiss`, `AChallengeAFullWindowEarlyIsRejectedWithAWarningOnBothClocks`.

Production waits use `time.NewTimer` and stop it on an early return. Injected test channels keep their own ownership and get no stop function.

## One answer per inference

Each host runs one check per inference and reason at a time (`answerHolds`) and holds at most `maxConcurrentAnswers` (32) in flight per session; past that it answers `accept=false` with no vote (`ErrAnswerBusy`). A second request while one is held, or voted with nothing stored yet, is `ErrDuplicateChallenge`. Only an accept vote is remembered, and it is replayed to a retrying gateway; ignore, feed-behind and reject results are not kept. The memory is host-local and never part of state or a diff. It is dropped on restart, when the record leaves the live map (sealed or drained), and when the record leaves the status that reason requires. A path that already owns the check, such as the refusal progress walk, must not take a second one; a local preflight with a nil client releases its hold so that the real challenge can take it.

Test: `Issue11_AnswerCapacityRejectsExtraCheck`, `RememberedTimeoutVoteReplaysSignature`, `VotedChallengeIsRememberedUntilTheRecordMoves`, `IgnoreIsNotRemembered`, `DuplicateReasonsStayIndependent`.

## Evidence

A confirm or finish rejects a timeout only if `EvidenceVerifier`, backed by `state.CheckEvidence`, accepts it. Evidence must be something the user can actually sequence; with no verifier nothing is evidence. The same check serves the local mempool and an executor's response, and caches no warm binding. A finish alone cannot apply to a pending record, so it is not evidence against a refusal.

At most `maxEvidenceChecks` (4) signatures are recovered per mempool scan: an honest pool holds one confirm and at most one finish. Finishes for another escrow or slot are skipped before they count, so that they cannot use up that budget and hide a finish that would apply. A rejected check copies back to the user only verified transactions, byte for byte as the executor queued them; never mint a new confirm from a receipt.

Test: `VerifyRefused_UnsignedLocalEvidenceDoesNotReject`, `VerifyExecution_OtherSlotFinishesDoNotHideAValidOne`, `VerifyExecution_BoundsSignatureChecks`.

The finish proposer signature is checked through `FinishProposerVerifier`, which the state machine implements. Do not write a second copy of that check in the host, where it could drift from what apply accepts.

## Refused

Order of checks: the record is pending, the deadline has passed, no verified confirm is in the local mempool, and the payload is present and matches the on-chain record, including its start time (the gateway's send time; the executor's receipt clock is its own). A failure of these local checks is final and the executor is not contacted. Past the refusal proof window (`RefusalProofClosed`) the executor is not contacted either, and the verifier votes yes.

Otherwise the executor is challenged. A receipt counts only when it is the `ExecutorSig` of a queued confirm that verifies for this escrow, inference and executor.

### Progressive walk

`VerifyRefusedProgress` reads the executor's applied nonce and state root (`SessionHead`) and sends only the diffs after it, in pages, then the payload. One receipt call has `RefusalQueryTimeout` (10 s) and one check has `RefusalVerifyBudget` (2 minutes), shorter than the gateway's 3 minute wait so that the verifier answers before the gateway gives up.

| `SessionHead` answer | Sends |
|---|---|
| nonce T with any root, or a tip past `LatestNonce` | diffs from T+1, then payload |
| session not found (Connect `NotFound`, an error wrapping `storage.ErrSessionNotFound`, or an error whose whole text is `session not found`) | everything from nonce 1 |
| any other answered error | the payload alone |
| no HTTP response, or the tip read's own deadline | accept |

| Outcome of the challenge | Vote |
|---|---|
| no response, response over the decode limit | yes at once |
| any answer without a verified receipt | yes at once if the first tip did not match the journal root; otherwise the tip is read again, and the vote is yes unless a higher nonce has a matching root, which is challenged from there, at most `RefusalProgressRetries` (3) times |
| verified receipt | no |
| a failure on the verifier's side: journal read, reload of a page, deadline while reading | error returned, nothing accepted |

A catch-up page the executor does not answer in time is the executor not answering. An answered catch-up error still sends the payload before it is classified. The one-shot `VerifyRefusedTimeout` challenges once with no diffs; only a verified receipt makes it vote no.

Test: `RefusalRecheckRetriesAdvancedNonce`, `RefusalProgressRetryCap`, `RefusalStorageFailure`, `RefusalCursorRejectsABuriedSessionPhrase`, `RefusalProofWindowClosedAcceptsWithoutExecutorCall`.

### Paging

The transactions stay encoded from journal to wire. Each page is sent before the next is loaded, and `RefusalJournal.Pages` drops the page before calling send; a client that retries reads it again (`WireReload`), and a failed reload is the verifier's own failure. A damaged journal row fails `screenCatchUpPage` before the send, so that it is never read as an executor error. Catch-up pages use a child deadline that reserves time for the payload call. The cursor follows the executor's per-page tip only when its root matches the journal; otherwise it moves past the page sent.

Test: `RefusalJournalOnePageAtATime`, `CatchUpSendDoesNotHoldThePage`, `RefusalCorruptCatchUpDoesNotAccept`, `RefusalReloadFailureDoesNotAccept`.

The transport journal's optional `Wires(from, to)` returns an error for any hole in the range: a partial range taken as complete would send a page with a gap.

### Cold walks

`ColdWalks` keeps this verifier's memory per executor, so that many checks do not each walk a long journal. A walk is gated when the executor is cold (session not found or tip 0) or the suffix exceeds `coldWalkLongNonces` (256). One gated walk runs per executor; other gated checks wait without reading the journal. The leader sends every page as catch-up and releases the gate before the payload call, so a waiter does not wait on another inference's receipt. The next walk resumes at the next unsent nonce. Once that is past `LatestNonce`, or `coldCatchUpAttempts` (2) walks ended without progress, gated checks send the payload alone and are judged as usual.

Progress is a root-matched tip above the highest seen, and it clears the memory. An attempt is spent only by a walk that made no progress, in which the executor answered a catch-up page and whose request was not cancelled; a verify deadline or a journal failure before the first answer spends none.

Test: `ColdWalkResumesAfterTheBudget`, `ColdWalkAttemptLimitSendsPayloadOnly`, `ColdWalkLocalStopDoesNotSpendAnAttempt`, `ColdWalkCancelDoesNotSpendAnAttempt`, `ColdWalkWrongRootDoesNotClearTheMark`, `ColdWalkExecutorsStaySeparate`.

`Note` only moves the resume nonce forward. `coldWalkLead.release` is guarded by a `sync.Once`, so the release before the payload call and a deferred one do not finish the gate twice. A waiter that gets `coldRetry` must read `SessionHead` again before it joins.

`refusalProofClosed` is false when the evidence verifier does not implement `RefusalProofCloser`: with the window unknown, the executor is still challenged.

## The executor's side of a challenge

`ExecutorClient.GetMempool` reads an already bound session and cannot create one. `ChallengeReceipt` forwards creator-signed diffs: a host that has not bound the escrow creates the session from the gateway signature in them and applies what it is missing. With a payload it verifies it, signs a receipt, queues the confirm and starts execution. With a nil payload (`ChallengeCatchUp`) it only binds and catches up: no receipt, no execution. `protocolVersion` is left empty; a cold executor reads it from the diffs. An invalid payload returns no receipt and no error, since the executor is reachable and the verifier should already have rejected it.

`RecoveryTxsFor` picks only the `ConfirmStart` and `FinishInference` of the one inference. The rest of a mempool snapshot is not recovery material and would widen the challenge response.

## Execution

An execution timeout needs a started record past its deadline and no verified finish in the local mempool. The verifier calls the executor once with a nil payload and no diffs, which signs nothing and starts nothing, and rejects only when the returned pool holds a finish for this escrow and inference that would apply; that finish is copied back so the user can sequence it. An executor that cannot be reached has no finish to show, and the timeout is accepted.

Test: `VerifyExecution_ChallengesOnceWithoutDiffs`, `VerifyExecution_SignedFinishRejects`, `VerifyExecution_ShortHashFinishDoesNotReject`.

## Error miss

An error miss is decided from applied state, the finish (the local mempool's copy first, else the one in the request) and the response payload in the request. It makes no executor call, reads no clock or configuration and takes no context: the request's artifacts are the evidence, and `finishVerifier` is the keyring, not evidence. Every failure rejects with a cause label, and a verifier without the artifact does not vote. On accept the returned hash is that of the finish this verifier authenticated.

Test: `VerifyErrorMiss_NoNetworkGuard`, `VerifyErrorMiss_PrefersLocalMempoolOverRequestFinishTx`, `VerifyErrorMiss_HashMismatchRejects`, `VerifyErrorMiss_RejectCauses`.

Reject causes are metric labels. A failure without its own cause is folded into the nearest one (a missing finish is `no_finish_tx`, a finish that does not authenticate is `sig`); keep that mapping when adding a check.
