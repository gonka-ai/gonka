# Host: requests, receipts, execution, mempool and validation

Edge cases of `devshard/host`. How diffs are queued, written and caught up is in [host-diff-writer.md](./host-diff-writer.md), timeout votes in [host-timeout-verification.md](./host-timeout-verification.md), and the rules diffs are applied under in [state-machine.md](./state-machine.md).

## Handling a request

`HandleRequest` applies the new diffs, answers heartbeats, signs the executor receipt if this host is the executor, signs the state, collects validation work and collects finishes to re-gossip. The receipt and state signature are made under `h.mu`; validation and gossip run outside it. Execution is always returned to the caller (`RunExecution`), so the receipt is sent before inference starts.

If the request context has ended once the diffs are applied, they stay applied and no receipt is signed: an execution nobody will read would only orphan the inference.

### Authorization comes from applied state

A stale diff is skipped without being verified. The executor path therefore authorizes only from the record in applied state (`inference_id == nonce`, `sm.GetInference`), never from the `MsgStartInference` bytes in the request, and checks the payload against that record. If the start did not apply there is no record and no receipt.

Test: `Host_StaleDiffDoesNotAuthorizeExecution`.

### Payload must cover the reservation

`VerifyPayloadForSession` is used by both the executor and the refusal verifier, so both must stay on one function. The payload must match the record's prompt hash, model, input length and max tokens; the input length must equal the prompt byte length (the gateway's convention), and the declared max tokens must cover the effective limit in the body. Without this the executor would run more work than was reserved.

Test: `Host_PayloadMismatch_InputLengthWorkload`, `Host_PayloadMismatch_MaxTokensWorkload`, `VerifyPayloadWorkload_RejectsZeroReservation`.

### Nonce limit

With a `MaxNonceProvider`, the chain's `max_nonce` is enforced before a new diff is applied, keeping `FinalizeNonceReserve(groupSize)` nonces free so that settlement can still succeed on chain.

Test: `Host_MaxNonce_RejectsActiveWorkPastCap`, `Host_MaxNonce_AllowsFinalizeAfterCap`.

### Withholding the state signature

An `AcceptanceChecker` returning an error withholds the signature (`StateSig` nil); `CompositeChecker` stops at the first error. `WithGrace` adds `StalenessChecker`, which withholds while the mempool holds entries older than the grace window. Do not pair it with finish gossip: withholding would freeze settlement, and the settlement drain already protects the host ([state-machine.md](./state-machine.md#finalization-and-settlement)).

Test: `Host_FinishGossipRecovery_StillSignsWithoutWithGrace`.

`ChatFrameCheck` (`Invalid`, `TokenCountMismatch`, `DoneWithoutFinish`) is what the response reports about the chat frames. `EnvelopeHeight` is the height of the response leg, which the gateway uses to drop a host-signed floor raise that does not match this hop. `FrameSignerAllowedAny` takes every candidate address in one call, so the implementation can answer from what it holds locally before it asks the chain.

Reads outside the request path: `IsGroupMemberAddr` takes no lock because `addrToSlots` is written only by `NewHost`. `SnapshotForTimeout` returns the escrow summary and one inference record copied under one lock, with a nil inference map. `MemoryCounts` reports lengths only, so that it stays cheap. `InferenceMempoolTxs` is bounded by the limit and by the per-transaction wire size, and puts this host's own finish for the inference first.

## Executor receipt

- The preimage is `ExecutorReceiptContent` under deterministic marshalling (`receiptMarshal`). It must stay byte-identical to `checkReceiptLocked` in `state`.
- The receipt is queued in the mempool as `MsgConfirmStart`, so a lost response (a 503, for example) does not lose it. To a verifier the receipt is only a liveness proof that it discards, so without the queued confirm the inference stays pending and the finish this execution produces is rejected as an invalid transition.
- A retry returns the queued receipt unchanged. Whichever copy lands in a diff, `RemoveIncluded` clears the queued one.
- A gossiped `MsgConfirmStart` (`ProposedAt == 0`) never stands in for the host's own. Among several of its own, the earliest `ProposedAt` wins, then the smaller executor signature. Do not pick by `confirmed_at`: it is inside the signed receipt, and a later proposal with an earlier wall clock would replace the first signature.
- A new receipt is stamped with the higher of the header just read and the floor as of the inference's nonce. With neither, `errConfirmAwaitingHeader`: the response carries no receipt, nothing is queued, and a later request for the same nonce signs.
- A receipt is returned only while the record is pending. For any later status the gateway would queue it anyway.

Test: `Host_RetryWhilePendingReturnsTheQueuedReceipt`, `Host_ConfirmWaitsUntilAHeaderExists`, `Host_ReceiptIgnoresPeerImportedConfirmStart`, `Mempool_QueuedConfirmStart`, `Host_ChallengeReceipt_PublishesConfirmStartSoFinishCanApply`.

## Execution

### The run is detached from the request

Once the receipt is out the inference is owed. `ExecutionContext` removes cancellation, so a client or challenger that hangs up does not stop the model run, the payload store or the finish. The detached context still has a deadline, `executionBudget` (the session's `ExecutionTimeout`, else `defaultExecutionBudget`): past it verifiers accept an execution timeout, and `ReleaseExecution` runs only when `RunExecution` returns, so without a deadline a wedged engine would hold `executing[id]` for the life of the process. Engine node-acquire loops exit only through this context. A challenge request must not wait for the run, because its deadline is far shorter than a long generation; the chat request streams the run on the detached context.

Test: `Host_ChallengeReceipt_ExecutionSurvivesRequestCancel`, `Host_ChallengeReceipt_ExecutionBudgetReleasesWedgedInference`.

### A repeated request

| Situation | What happens |
|---|---|
| Pending, run in flight | receipt returned, no second run |
| A finish for it is queued here | stored body replayed, never executed again: a second run would queue a second finish |
| Finished or later | stored body replayed (`replayableStatus`) |
| Timed out | never replayed, the work was not settled |
| Started, no finish queued or applied, no run in flight | an earlier process lost its finish; it is published from the stored response, and the model is never run for a started inference |
| Pending, and this request did not apply its start | an earlier process may have run it, so the stored response is tried before the model |

Only an inference that existed before the request can have a stored response, so only those pay for a payload-storage read (`appliedNonce`).

The stored body is read outside `h.mu`, at the escrow epoch and then its neighbours, because execution stores under the chain phase epoch. A miss or read error sends the response without a body: the same response carries the state signature and mempool, which must not be lost to a payload store error.

Test: `Host_ReconnectReplaysStoredResponse`, `Host_StartedInferenceWithoutFinishPublishesStoredFinish`, `Host_HeldPendingInferenceRecoversBeforeRunning`, `Host_ExecutionPayloadEpoch`, `Host_ReconnectFindsResponseInAdjacentEpoch`, `Host_StoredResponseReadErrorKeepsRequest`, `ReplayableStatus`.

## Mempool and recovery gossip

The mempool holds transactions this host proposed or received that no applied diff has included; inclusion is matched by hash. The user is the only sequencer. If it does not absorb a finish (it disconnected before reading `devshard_meta`, or crashed mid-drain), it becomes due for recovery gossip once it is older than `finishGossipGraceRotations` (2) full slot rotations, which gives the user two round-robin chances to pick it up. Only the host's own finishes are re-gossiped (`ProposedAt > 0`), so hosts do not amplify each other. Gossip is best effort, asynchronous, and does not gate signing. Iteration order is unspecified and consumers must not depend on it.

`AddTx` (a challenge response or gossip) drops a recovery transaction that can no longer apply to its record. The check runs under `h.mu`: the challenge ran on a snapshot without the lock, and a copy added after its diff applied would never be removed and would ride every response.

Test: `Mempool_StaleFinishes`, `Host_FinishGossipRecovery_PeerImportedFinishNotAmplified`, `Host_RefusedChallengeAnsweredAfterItsConfirmAppliedLeavesNoCopy`.

## Height-sync duties

- A host acks each newly applied heartbeat addressed to a slot it owns, into the mempool of this response. `HandleRequest` reads the oracle once and uses that header for the ack and the receipt; the transport builds the response envelope separately, so the two can differ. It acks even when the oracle fails, and stops once the session is no longer active.
- The ack's `observed_height` is `max(own tip, floor)`, with the floor read at `ref_nonce + 1` so that it includes the soliciting heartbeat's own stamp; while the floor index is not ready it is 0. Reading `F(ref_nonce)` would leave a lagging host below the bar the verifier applies. The host's own reading appears only in the response envelope and `sync_state`.
- `referenceStamp` carries the floor even when it is far above the host's tip. Do not add a plausibility cut-off that omits it: a height is judged where it enters the log, not by those who carry it.
- A stamp the host signs takes its time from the stored header map, else the tip time when the height is the tip, else the floor time when carrying the floor. A carry stamps 0 only when neither the stored map nor the floor point has a time for that height.
- `peer_seen` counts only claims from a slot (acks and repair `HEIGHT`), not sequencer heartbeats.
- `MaybeRepair` probes missing acks after `D_ack`. It never attributes blame, broadcasts or writes a mark, overlapping runs are dropped, and the local tip on the probe is not folded into the turn tracker. The responder rejects unknown turns and exhausted budgets before reading the oracle, and replays an already signed answer byte for byte.
- Close-ready arming depends on elapsed silence from the user and is re-checked on every `CloseReadyView().Armed()`, so correctness needs no tick.

Test: `Host_HeartbeatAck_LagsButClearsHostFloor`, `Host_HeartbeatAck_CarriesAFloorFarAboveOwnTip`, `Host_NoHeightAckOnceFinalizing`, `Host_RepairHeightReplaysSignedResponse`, `Finish_FloorLiftEmptyMapUsesFloorTime`, `CloseReady_MinorityCannotClose`.

- A zero `RepairConfig.Stagger` means no wait and is meant for tests; production passes `heightsync.RepairConfigFromSnapshot`, which lays the chain snapshot's non-zero probe stagger and probes per window over `DefaultRepairConfig()`. `SetCloseReadyArmed` is a test seam: in production only real user silence arms close-ready.
- `LatestHeight` returns `ErrNoChainOracle` when no block oracle was injected. `SetTestChainTip` sets the package-level fallback oracle and is for tests only.

## Signatures and finalization

A state signature received by gossip must recover to the sender's slot, and its state hash must equal the stored record's for that nonce. It is stored for all slots of that validator. A nonce is finalized above two thirds of slots. `SlotActors()` returns the identity set used for host signatures (cold keys, bound warm keys, live authz). It memoises lookups without synchronisation: reuse one value within a request and never share it between goroutines.

Test: `Host_AccumulateGossipSig_WrongSigner`, `AccumulateGossipSig_WarmKey`, `Host_FinalizationThreshold`.

At construction a warm key is matched to its slot without caching the binding in state, which would change the state root before any diff applied.

## Validation

### What is queued

The state machine maintains the owed set ([state-machine.md](./state-machine.md#validation-obligations)); the host installs the predicate and `collectValidationJobs` only applies host-local filters: model support, work queued or in flight, cooldown, and a validation or vote already in the mempool. `EnqueueDueValidations` runs on a mempool poll too, so that a surviving replica picks up work without waiting for a new chat. A job is re-checked before it takes a lease, and the record is re-read after `Validate`, because another host may challenge it meanwhile: finished gets `MsgValidation`, challenged gets `MsgValidationVote`.

### Leases and cooldown

A zero time in `validationCooldown` is a hold, not an expiry.

| Outcome | Effect |
|---|---|
| Lease row is skipped (terminal, never reclaimed) | held until the inference leaves the owed set |
| Row present and pending or submitted, or unreadable | wait `validationCooldown` (30 s) |
| Row already gone | retried on the next request |
| `ErrValidationSkipped` (payload pruned on the executor) | no vote, no challenge, no executor error; cooldown applies |

A lease conflict is not counted as a failed validation, since most are healthy. Only a skipped row, or a pending row older than its TTL, is actionable.

Test: `Host_CollectValidationJobs_SkippedLeaseStaysHeld`, `LeaseConflictSeverity`, `Host_ValidateAsync_ErrorReleaseCooldownThenRecollects`.

### Shutdown and rolling update

`StopValidationEnqueue` is process-wide and is set by `/rpc/release` before outbound peers close, so that the outgoing generation does not take a lease the new one should hold. Queued work that has not entered `Validate` must not take a lease; a call already inside continues. `Close` cancels `Validate` and waits for the workers so that leases are released while storage is still open. It is safe to call twice and on a host that never started. `Start` is called only once the host is registered somewhere that will `Close` it.

Test: `Host_StopValidationEnqueue_SkipsNewWork`, `Host_InFlightValidationVotesAfterEnqueueStop`, `Host_CloseWaitsForInFlightLeaseRelease`.

### Validation observability

Rows are recorded only after the diff is committed, because the trial apply is what rejects late and sealed validations. Do not move recording before commit. Writes run off the lock with an in-flight cap and are dropped when the store is slow, rather than written synchronously under `h.mu`; recovery rebuilds them from the diffs. The `finishObs` map is outside consensus and is swept at most once a minute, because a sweep per finish is O(entries) under `h.mu`.

Test: `Host_ValidateAsync_DoesNotRecordObsBeforeDiff`, `Host_ValidationObs_DropsWhenSaturated`.
