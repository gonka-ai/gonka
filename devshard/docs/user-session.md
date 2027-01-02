# The user session

`user.Session` (`devshard/user/session.go`) is the single sequencer of one escrow: it composes diffs, applies them to its own state machine, sends them to hosts, collects signatures, votes timeouts and settles. The gateway is the only writer of an escrow's nonces (one instance sequences an escrow at a time), so a session never races another writer.

Related documents: [catch-up and recovery](./user-catch-up-and-recovery.md), [timeouts](./user-timeouts.md), [height sync in the session](./height-sync-session.md). Tests are in `devshard/user`.

## Opening a session

`NewHTTPSession` reads the escrow and group from the bridge (or uses a pre-fetched `HTTPSessionConfig.Escrow`), builds one client per distinct participant, and recovers when storage already holds the session. `hostClientConfig` copies the height-sync and retired-session fields of `ExtraClientConfig` into each client config, and the whole `ExtraClientConfig` goes to `transport.SelectTransport`. The timeout overrides are for test harnesses.

All URL lookups run at once and opening waits at most `hostLookupOpenWait`. A participant whose lookup fails transiently, publishes no URL, is absent from the chain (`bridge.ErrParticipantNotFound`) or is still unresolved does not fail the session: it gets a lazy client that resolves on use and forwards every optional client interface once built, so the escrow serves on the rest of its group and takes the host back once the chain lists it. While unresolved the lazy client reports a non-zero `ChatBudgetWait` (1 s), which the gateway reads as a spent budget, so the picker leaves the host out instead of signing a start it cannot deliver. With `OpenAbsentHostsAsDeadSlots` an absent member's slot fails every call with `ErrHostAbsentFromChain` instead of looking it up again. `WithoutAdmission` on a lazy client returns a view that strips admission per call without owning the shared client.

`NewLocalSession` rebuilds a session from local storage alone, with no chain access and no host clients, for read-only queries and settlement building; it cannot dispatch. The client slice still has the group's length, which `NewSession` requires. It needs no warm-key resolver because stored diffs carry their warm-key deltas, which `RecoverSession` injects before replay. The caller closes it, which also closes the store.

`NewSession` fills `participantKeys` with each slot's gonka validator address, the key chain-side state and the transport admission controller use, so any override (`SetParticipantKeys`) must keep the same scheme. A validator with several slots repeats: `ParticipantKeys` de-duplicates, `HostParticipantKeyList` keeps one per slot, and `HostParticipantKey` returns the same key for all of them.

Tests: `TestNewHTTPSession_HungHostInfoDoesNotBlockOpen`, `TestNewHTTPSession_ParticipantNotFoundOpensWithLazyHost`, `TestNewHTTPSession_HostAbsentFromChainLeavesADeadSlot`, `TestLazyHostClient_AdmissionViewBeforeResolve`.

## Locks and published state

`s.mu` guards the sequencer state. A method whose name ends in `Locked` requires the caller to hold it. `s.mu` is held across durable writes, so some readers must never take it.

### Readers that must not take s.mu

`PublishedNonce`, `WaitFloorChat` and `HeightSeedStatus`, `CachedHeightSyncView`, `HostCatchingUp` and `OtherHostReady` read atomics. The session picker calls the last two from its chooser, which runs under `s.mu`, and the gateway's scrape and debug handler read the height-sync view, which must not stall behind a persist retry. `MemoryCounts` does take `s.mu`, but only to read lengths; the `catchingUp` slice it reads the same way the picker does, without the lock. A published height-sync view is immutable and shared: treat it as read-only.

Tests: `TestSession_CatchUpStoreReadDoesNotHoldTheSessionLock`.

### Lock order

- `heightSyncPublishMu` is never taken while holding `s.mu`; publishing runs after `s.mu` is released.
- The header map lock must not nest under `s.mu`. The legacy timeout shadow copies its inputs under `s.mu` and calls `StoredAt` after releasing it.
- `diffRange` reads nonces below the retained suffix without `s.mu`: such a diff was persisted before it was retained and is never rewritten. Root checks (`expectedStateRootLocked`) and `inlineCatchUpLocked` can still read the store while holding the lock.
- `TimeoutDeadline` reads `nonceStates`, so it takes `s.mu` (`TestSession_TimeoutDeadlineWaitsForTheSessionLock`).

### The chooser runs under s.mu

`PrepareInferenceFn` maps the next nonce to its host and then calls the chooser (`ParamsForHost`) under `s.mu`, passing a `HostBinding`. The chooser must not call back into the session; any method that takes `s.mu` would deadlock. This makes the decision (probe or real, allowed or excluded host) and the nonce increment one critical section. Peeking the next nonce, deciding and then preparing lets a concurrent request take the peeked nonce and applies the decision to the wrong host. A chooser that returns an error consumes no nonce, so the next caller gets the same one. `PrepareInference` is the wrapper for callers that do not vary the payload by host, and `hostParticipantKeyLocked` exists so the binding can be built without re-entering the lock.

## Composing and persisting diffs

`composeDiffLocked` builds, persists, commits and returns a diff.

- **Persist first.** With a store the state machine is previewed (`PreviewLocalBestEffort`) and left unchanged until `AppendDiff` succeeds, so a persist failure cannot leave the sequencer's nonce and diffs ahead of durable state.
- **Install, do not re-apply.** The previewed post-state is installed as is, with no second apply and no re-signing, so a retried compose cannot fork on a new `UserSig` after a durable write.
- **Hold the lock through retries.** `persistDiffRetryLocked` backs off while holding `s.mu`. Unlocking would let another compose sign the same nonce and risk `ErrDiffFork`.
- **Detach cancellation.** The persist context is `WithoutCancel`, so a client disconnect cannot abort a durable write while request and trace ids still reach the storage logs.
- **Byte cap.** A diff's transaction list is capped at `maxDiffTxBytes` (3 MiB); a session's `diffTxByteLimit` of zero means that default.
- **Chain nonce cap.** `SetChainMaxNonce` tells the session the chain's `max_nonce`. Past `types.MaxActiveNonce` an active session composes only the round that opens finalization, which hosts keep the remaining nonces for. `NonceCapReached` covers timeout votes too.

`ErrPreparedAfterCommit` marks a `PrepareInferenceFn` failure after the nonce was committed: the nonce is spent, so the caller must not retry it as a fresh prepare.

## Sending and responses

`SendOnly` sends a prepared inference and returns the raw response; `ProcessResponse` applies it. The split allows parallel network I/O with ordered processing. `CatchUpBeforeSend` teaches a far-behind host the earlier nonces; `SendOnly` runs it itself, a caller that times the host from its send runs it first (the wait is the session's, not the host's), and later calls on the same value send nothing. `OnSend` and `OnCatchUpFault` are registered before the send.

### What a response proves

`processResponse` takes the inference nonce assigned at prepare; `resp.Nonce` may be higher if the host advanced.

- A `resp.Nonce` the session has not composed is `ErrHostNonceAhead`. The gateway is the only sequencer, so the claim is false and must not move the cursor.
- A response without a state hash proves only that the host took the request, so the cursor stops at the nonce the request carried. A chunked catch-up caps it at the chunk's last nonce (`processResponseWithSyncCap`), because that `resp.Nonce` was never checked.
- A state signature is verified against the slot's address or warm key over `StateSignatureContent{state_root, escrow_id, nonce}` with the session's post-state root, then stored for every slot of the validator.
- The sync cursor only advances. A move can make a prefix useless to every host, which is when it is dropped.
- Root inputs are compared only when both sides describe the same nonce: a host may fail on an earlier catch-up diff while other requests advance the gateway, and inputs from different nonces differ in every field.
- A nil response is `ErrNilHostResponse`; treating it as success would hide a bug on the streaming path.
- `ErrLocalRootUnavailable` means the gateway cannot read its own root for a nonce and says nothing about the host. A root that is missing from the store or cannot be read is this error, never "no root". Without a store, `lastDropped` keeps the newest diff the prefix drop removed: that is the slowest cursor's nonce, and a receipt can move that cursor before the host's final response has been checked.

Tests: `TestProcessResponse_AnUnverifiedReceiptIsNotBelieved`, `TestSession_LateResponseForATrimmedNonceIsVerifiedFromTheStore`, `TestSession_LateResponseForATrimmedNonceWithAWrongRootIsRejected`.

### Receipts

A receipt is queued as `ConfirmStart` as soon as it arrives, not when the stream ends (`confirmStartOnReceipt`). A host holding an empty stream open could otherwise outlast every other nonce on the escrow, leave no later diff for the confirm to ride, and keep the nonce `Pending`, the one state whose execution timeout cannot be voted.

- The receipt is checked before the mempool, so a forged confirm cannot take its dedup slot. Only the assigned executor's verified receipt is queued (`acceptConfirmStartLocked`), and an unverified one is dropped: the chain would reject it, and the refusal vote can still record the miss.
- The executor stamps the larger of its tip and the floor. The gateway keeps the receipt only once its own header-time map has that pair; until then the host keeps the signed confirm and a later delivery is accepted.
- A duplicate does not move the local receipt time, so the queued signature and the execution wait stay with one message. An identical later copy skips signature recovery, which would otherwise run under `s.mu` for the final response and the mempool copy.
- `advanceCursorOnReceiptLocked` also moves the host's catch-up cursor when the receipt's state root matches ours at that nonce, so an open stream does not make the next request resend diffs the host holds.
- In legacy (pre-v7) mode a receipt with no `confirmed_at` is dropped; header mode accepts a stamp-only receipt.
- A queued receipt wakes every refusal wait (`wakeConfirmWaitLocked`); a wait for another nonce looks again and goes back to sleep.

Tests: `TestTheExecutorReceiptIsQueuedWhileTheStreamIsStillOpen`, `TestTheSameReceiptSeenAgainIsNotVerifiedAgain`, `TestAReceiptWithAMatchingStateRootMovesTheHostCursor`, `TestAReceiptWithAForeignStateRootLeavesTheHostCursor`, `TestLegacyReceiptWithoutConfirmedAtIsRejected`.

### Chat frame signers

Chat frames may be signed by the host's cold key or a warm key bound to it, the rule used for its state signatures (`frameSignerAllowedAny`). All candidates are checked locally first (cold key, bound warm key, cached positive), which avoids `CheckWarmKey` calls for the non-signing recovery-id candidate. The chain lookup runs only after that, never on a cancelled attempt, and skips cached negatives. A caller that can be cancelled lets the lookup outlive it so the answer is cached. A lookup error is not a denial and is not cached. Negative entries are capped at `maxWarmCheckNegatives` (256): expired first, then oldest; positive and in-flight entries are never evicted.

### In-process client

`InProcessClient` behaves like a vLLM backend: it calls the receipt handler once `HandleRequest` returns, writes a stream-shaped chunk (role, one stub content delta, `[DONE]`) on both the fresh and the reconnect path, re-reads the mempool after execution, and implements `SignatureFetcher`. It does not wrap the canonical non-streaming `ResponseBody`, which has the `message` shape, is hashed on chain and would be rejected by the proxy's content detector.

Tests: `TestWaitRouterCatalog_InProcessSkips`.

## Pending transactions

Host-proposed transactions arrive in response mempools; a receipt becomes a `ConfirmStart`.

### What may be queued

- `hostMayProposeTx` is the allowlist at the response boundary. User and sequencer types are dropped, and a oneof with a nil inner message is rejected so it cannot panic later. It is separate from `devshardTxKey`, the dedup identity: adding a dedup key for Start must not start queueing Starts.
- `rejectUnverifiedHostTx` rejects what local state already proves cannot apply, with two map lookups. An inference-scoped transaction needs a live inference (which also stops a host parking made-up ids, since a failed transaction frees its key). A `Finish` must be signed by the assigned executor, `group[id % len(group)]` (`executorSlotLocked`, the rule the state machine records as `ExecutorSlot`). A warm key with no cached binding is let through and checked on apply, because a chain query must not stall a host response.
- A height ack whose hash disagrees with the polled row or with an already accepted ack at that height is ignored, not queued, so a host that keeps offering it does not spend a nonce on every flush. A missing row is not a disagreement.
- A host-signed height that does not match the hop's response-leg envelope is dropped (spec §14 rule 2).
- A transaction for a sealed inference is ordinary late gossip, not misbehaviour.
- `hostRecoveryDedupKey` is the identity of mempool copies recovered from timeout and error-miss votes (`recoveryHostIdx`).

### Dedup

- A key is held only for the current pending slice and is rebuilt from what compose retained, so a transaction that failed to apply frees its key. Otherwise the first host to propose a bogus transaction would shadow the honest one forever.
- Dedup is settled before signature recovery: every host gossips the same `Finish`, and the map lookup is far cheaper. The envelope filter may swap the transaction for a stamped copy but never changes its key.
- A `ConfirmStart` or `Finish` copy that apply would reject is replaced by one it would accept (`replaceableQueuedLocked`); byte-equal copies cost no signature check.
- Keys of applied transactions (`appliedTxKeys`) survive, so another host's mempool copy is not re-queued; the set is bulk-cleared only past `maxAppliedTxKeys` (100 000). Recovery re-seeds it from the journal.
- `clearPendingTxs` drops the pending slice and its reservations and keeps the applied keys.

Compose sorts the pending transactions with `txPriority` into the order the state machine requires: `ConfirmStart`, then `FinishInference`, then `Validation`. `FinishTxFor` marshals under `s.mu` because compose sorts the slice in place.

### When a finish closes a nonce

Gossiped mempools can carry finishes for other nonces. `markFinishedLocked` marks a nonce finished only when its record is already closed (`nonceClosed`: finished or timed out) or the finish would apply; one that apply would reject must not make the gateway skip the timeout. A `Pending` record is checked behind the queued `ConfirmStart` (`pendingConfirmForLocked`). The decision is `CheckEvidenceCached`, the checks verifiers run, without the warm-key resolver, so a host response never waits on a chain query; an unbound warm key does not close the nonce, and the timeout vote asks the resolver instead. `closedByPendingFinish` publishes a queued finish and reports whether the record then closed; a failed send leaves it queued for the check after the deadline.

Tests: `TestUnboundSlotFinishFromUnknownKeyDoesNotMarkFinished`, `TestProcessResponse_FinishWithUnknownFieldAddedAfterSigningIsQueuedClean`.

### Height claims from the log

Any host-signed stamp in the log counts as that slot's heartbeat claim (an ack, or a stamped confirm or finish attributed by the executor rule), so an exchange whose response was lost but whose leg arrived through a peer's mempool does not still owe a heartbeat. `sync_state` is not consulted, and the signatures were already verified by the state machine. Counting an exchange twice is harmless because `claimed` is a set keyed by slot. A stamp on the host's own HTTP reply is credited the same way (`noteResponseClaimLocked`), which is why a busy session owes no heartbeat.

### Pinned finishes

`PinPendingFinish` holds a pending `MsgFinishInference` out of composing so that a heartbeat or catch-up cannot apply it as a normal finish before `HandleErrorMiss` runs, and the finish and miss land in one diff. The confirm is published first, because `VerifyErrorMiss` rejects a `Pending` record as `no_finish_tx` and a second in-flight nonce may leave no heartbeat to drain the receipt. `IsNonceCanonicalFinished` reports canonical status only and is the timeout gate. `IsNonceFinished` is also true while a queued `Finish` that would apply waits, so it is not proof the finish was sequenced, and a raw mempool advertisement is proof of neither.

Tests: `TestHandleErrorMiss_PinnedFinishSurvivesConcurrentCompose`, `TestPinPendingFinish_ConcurrentComposeLeavesFinish`, `TestProcessResponse_ForgedConfirmDoesNotShadowHonestConfirm`.

## Signatures and finalize

`Finalize` runs in three phases. The first diff carries `MsgFinalizeRound` and the pending transactions; each of the next rounds (N, one per host) carries what the previous host returned, which includes `MsgRevealSeed`; one more drains the last seed, and after that nonce the state is frozen. The last phase creates no diffs: it propagates them and collects signatures. A finalize cut short by cancellation or restart resumes from its finalize nonce after refreshing host pending transactions, and a settled escrow only collects signatures. A second concurrent call is refused (`finalizeInFlight`). A cancelled context is not a dead host, so `sendDiffRound` composes nothing then: skipping the host would commit rounds no host sees. `SendFinalizeRound` uses the nonces the chain cap reserves.

`CollectSignatures` tries `GET /signatures` first, since a host may already have signed via gossip, then falls back to chunked catch-up, per host in parallel with per-host timeouts independent of the caller's, retrying failed hosts with backoff and cancelling the rest once quorum (2/3+1 by weight) is reached. Fetched and inbound signatures go through the same verification, so bytes that do not verify for the slot never enter the pool.

With a completion store (`SetInferenceCompletionStore`) each non-probe inference is journalled before its nonce is committed and the entry is deleted once a finish or timeout applies, or once finalize finds that it can never grow a timeout. `guardCompletion` refuses to finalize while sends are active, then works through the journal first, because a seal generated by settlement does not prove execution completed. An entry whose nonce was never committed is an orphan and is cleared before the nonce is reused. The store requires durable session commits.

Tests: `TestFinalize_ResumeRefreshBypassesAdmission`, `TestFinalize_ResumesAfterRecoveryWithLiarStillPresent`, `TestCompletionFinalizeExcludesActiveSendAndNewAdmission`, `TestCompletionRestartClearsOrphanBeforeDrainOrProbe`.

## Quiet settle

A queued receipt and `Finish` normally ride the next inference's start diff, at no extra nonce. Composing them right away would charge a second `FeePerNonce` for the same inference, so a completed request does not drain. `ArmQuietSettle` composes unpinned pending transactions only when no `PrepareInference` follows within `DefaultQuietSettleDelay` (5 min; testenv and e2e use `TestQuietSettleDelay`, 5 s, set from `DEVSHARD_QUIET_SETTLE_DELAY`), and the next start cancels the timer. A change must not turn this timer into the per-inference composer. Heartbeat on and off share the path, since the cadence drains only when a span is due. `fireQuietSettle` takes the timer by address because it can fire before `AfterFunc` returns, and only under `s.mu` is the assignment visible.

`DrainUnpinnedPending` commits before it sends, so a silent host still leaves the ledger updated and the next catch-up carries the diff. Pinned finishes stay queued and an empty queue does not advance the nonce. `sendDrainedDiff` walks hosts like `SendPendingDiff` and ignores heartbeat backoff: a host skipped for a quiet-session span must still accept a settlement.

Tests: `TestQuietSettle_SuccessorStartCarriesTheFinish`, `TestQuietSettle_PublishesLeftoverWithoutASuccessor`, `TestQuietSettle_PinnedFinishStaysQueued`, `TestDrainUnpinnedPending_PublishesReceiptAndFinish`.

## Admission-free paths

Catch-up, signature collection, host pending-transaction refresh and the sending of pending or drained diffs use clients with admission control stripped (`getFinalizeClients`, `finalizeClient`): the diffs are already composed and group-signed, and a participant budget refusing them would throw that work away at no benefit to the host. Finalize round sends and timeout votes use the ordinary clients. A stripped RPC client holds the escrow's door on the shared peer connection, so the caller calls `release` when done; a copy left open keeps a closed escrow on that connection for good. The slice is rebuilt per call on purpose: it is small, both callers are network-bound, and a cache would need invalidating on every client swap.

`Close` stops the heartbeat loop and timers, releases every host client and then closes the store. It is safe to call more than once; only `RPCClient` has a `Close`, and closing one shared between slots twice is harmless.

Tests: `TestTheCatchUpBypassesTheParticipantBudget`, `TestCatchUp_ReleasesTheAdmissionStrippedClientsItTook`.

## Diagnostics and other entry points

`WaitRouterCatalog` polls the public `healthz` of each host base until one answers 200, with the SSRF guard on the dialer because `InferenceUrl` is host-controlled. The root `/healthz` is never consulted: a running router process does not mean this version is serving. The guard re-checks the dial of every redirect hop. Each tick rebuilds the URL list and starts lazy lookups whose retry window has passed, so a host that resolves late can still admit the catalog. `StepTimer` receives the duration of lock, store and catch-up steps for the gateway's histogram. `StateSizes` returns sizes only, never transaction contents. `validateCatchUp` only warns when a catch-up is non-contiguous or misses the target nonce (the host would then fail to apply it and sign no receipt); it never changes state. `SignaturesAt` returns what is held for a nonce, checked or not.
