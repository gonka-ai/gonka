# `user` — the escrow session on the gateway side

A `Session` is the single sequencer of one escrow: it composes diffs, applies them to its own state machine, sends them to hosts, collects signatures, votes timeouts and settles. The gateway is the only writer of an escrow's nonces (this is the high-availability assumption: one instance sequences an escrow at a time), so a session never races another writer.

Topics: [opening a session](#opening-a-session), [locks and published state](#locks-and-published-state), [composing and persisting diffs](#composing-and-persisting-diffs), [sending and responses](#sending-and-responses), [pending transactions](#pending-transactions), [catch-up](#catch-up), [retention and recovery](#retention-and-recovery), [signatures and finalize](#signatures-and-finalize), [quiet settle](#quiet-settle), [timeouts](#timeouts), [verifier queue](#verifier-queue), [admission-free paths](#admission-free-paths).

The height-sync side of the session (heartbeats, the floor chat gate, the height seed) is in [height sync in the session](../docs/height-sync-session.md).

## Opening a session

`NewHTTPSession` reads the escrow and group from the bridge (or uses a pre-fetched `Escrow`), builds one client per distinct participant, and recovers from storage when a session already exists there. `hostClientConfig` copies `ExtraClientConfig`'s height-sync and retired-session fields into each client config, and `NewHTTPSession` passes the whole `ExtraClientConfig` to `transport.SelectTransport`. The timeout overrides are for test harnesses.

All URL lookups run at once and opening waits at most `hostLookupOpenWait`. A participant whose lookup fails transiently, publishes no URL, is absent from the chain (`bridge.ErrParticipantNotFound`) or is still unresolved does not fail the session: it gets a lazy client that resolves on use and forwards every optional client interface once built. While unresolved, it reports a non-zero `ChatBudgetWait` (1 s), which the gateway reads as a spent budget, so the picker leaves it out instead of signing a start it cannot deliver. With `OpenAbsentHostsAsDeadSlots` an absent member's slot fails every send with `ErrHostAbsentFromChain` instead. `WithoutAdmission` on a lazy client returns a view that strips admission per call without owning the shared client.

`NewLocalSession` rebuilds a session from local storage alone, with no chain access or host clients, for read-only queries and settlement building; it cannot dispatch. It needs no warm-key resolver, because stored diffs carry their warm-key deltas, which `RecoverSession` injects before replay.

`NewSession` fills `participantKeys` with each slot's gonka validator address. That is the key the chain-side state and the transport admission controller use, so any override (`SetParticipantKeys`) must keep the same scheme. A validator with several slots repeats: `ParticipantKeys` de-duplicates, `HostParticipantKeyList` keeps one per slot.

## Locks and published state

`s.mu` guards the sequencer state. A method named `...Locked` requires the caller to hold it. A store read of a nonce below the retained suffix needs no lock, because such a diff was persisted before it was retained and is never rewritten; `diffRange` releases the lock for that read.

Some readers must never take `s.mu`, which is held across durable writes: `PublishedNonce`, the floor gate status, the height-sync operator view (`CachedHeightSyncView`), `HostCatchingUp` and `OtherHostReady` (the session picker calls them under `s.mu`). They read atomics. `MemoryCounts` does take `s.mu`, but only to read lengths. The published height-sync view is immutable and shared; treat it as read-only.

`PrepareInferenceFn`'s chooser (`ParamsForHost`) runs under `s.mu` after the nonce-to-host mapping is fixed, so it must not call back into the session. This makes the decision (probe or real, allowed or excluded host) and the nonce increment one critical section. A chooser that returns an error consumes no nonce, so the next caller gets it. `PrepareInference` is the wrapper for callers that do not vary the payload by host.

The legacy timeout shadow reads its header map row after releasing `s.mu`, so that path never holds the header map lock under the session lock.

## Composing and persisting diffs

`composeDiffLocked` builds, persists, commits and returns a diff, persist-first when a store is configured: the state machine is previewed and left unchanged until `AppendDiff` succeeds, so a persist failure cannot leave the sequencer ahead of durable state. The previewed post-state is installed without a second apply, so a retried compose cannot fork on a new signature after a durable write. `persistDiffRetryLocked` retries with backoff while holding `s.mu`, because unlocking would let another compose sign the same nonce and risk `ErrDiffFork`. The persist context drops cancellation, so a client disconnect cannot abort a durable write, while request and trace ids still reach the storage logs.

A diff transaction list is capped by bytes (3 MiB). `SetChainMaxNonce` tells the session the chain's `max_nonce`: past `types.MaxActiveNonce` an active session composes only the round that opens finalization, which hosts keep the remaining nonces for, and `NonceCapReached` covers timeout votes too.

## Sending and responses

`SendOnly` sends a prepared inference and returns the raw response; `ProcessResponse` applies it. Splitting them allows parallel network I/O with ordered processing. `CatchUpBeforeSend` teaches a far-behind host the earlier nonces first; `SendOnly` runs it itself, and a caller that times the host from its send runs it before. Hooks `OnSend` and `OnCatchUpFault` are set before sending.

`processResponse` takes the inference nonce assigned at prepare; `resp.Nonce` may differ if the host has advanced. A nonce the session has not composed is `ErrHostNonceAhead`: the gateway is the only sequencer, so the claim is false. A response without a state hash proves only that the host took the request, so the cursor stops at the nonce the request carried, and a chunked catch-up caps it at the chunk's last nonce. A state signature is verified against the slot's address (or warm key) over `StateSignatureContent{state_root, escrow_id, nonce}`, with the post-state root as `state_root` and stored for every slot of the validator. The sync cursor only advances. `ErrLocalRootUnavailable` means the gateway cannot read its own root for a nonce and says nothing about the host; root inputs are compared only when both sides describe the same nonce. A nil response is an error, because treating it as success would hide a bug on the streaming path.

A receipt is queued as `ConfirmStart` as soon as it arrives, not when the stream ends: a host holding an empty stream open could otherwise outlast every other nonce, leave no diff for the confirm to ride, and keep the nonce `Pending`, the one state whose execution timeout cannot be voted. The receipt also moves the host's catch-up cursor when its state root matches. Only the assigned executor's verified receipt is queued, so a forged one cannot take the dedup slot, and an identical later copy skips signature recovery. The executor stamps the larger of its tip and the floor, and signs no confirm until the floor is ready; the gateway queues the receipt only if `CheckEvidence` accepts it. In legacy (pre-v7) mode a receipt with no `confirmed_at` is dropped.

Chat frame signatures may be made by the host's cold key or a warm key bound to it, the same rule as for state signatures. Candidates are checked locally first; the chain lookup is used only for the rest, never on a cancelled attempt, and a lookup outlives its caller so the answer is cached. Lookup errors are not cached, and negative entries are bounded (256).

The in-process client writes stream-shaped chunks (role, a stub delta, `[DONE]`) rather than wrapping the canonical `ResponseBody`, which stays intact, and fires the receipt handler, so the gateway's race writer treats it like a vLLM backend.

`ErrPreparedAfterCommit` means the nonce is already spent, so the caller must not retry it as a fresh prepare. A local state root that is missing from the store or cannot be read is `ErrLocalRootUnavailable`, never "no root". Without a store the session keeps the root of the newest dropped diff for the receipt check.

## Pending transactions

Host-proposed transactions arrive in response mempools; a receipt becomes a `ConfirmStart`. `hostMayProposeTx` is the allowlist at the response boundary; user and sequencer types are dropped, and a nil inner message is rejected. `devshardTxKey` is the separate dedup identity. A key is held only for the current pending slice, rebuilt from what compose retained, so a transaction that failed to apply frees its key and a bogus first copy cannot shadow an honest one. A `ConfirmStart` or `Finish` copy that apply would reject is replaced by one it would accept. Keys of applied transactions survive, so another host's mempool copy is not re-queued; the set is cleared once it exceeds 100 000. Recovery re-seeds it from the journal. After a snapshot restore a gap ends the re-seed there and is tolerated; any other read error, and any read error in a replay from nonce 1, fails recovery.

`rejectUnverifiedHostTx` admits an inference-scoped transaction only for a live inference, which also stops a host parking made-up ids. A `Finish` must be signed by the assigned executor; a warm key with no cached binding is let through and checked on apply, because a chain query must not stall a host response. Dedup is settled before signature verification, since every host gossips the same `Finish`. A height ack whose hash disagrees with the polled row or an accepted ack is ignored; a missing row is not a disagreement. A host-signed height that does not match the hop's response-leg envelope is dropped; in-process, recovery and section-less hops have no envelope. A transaction for a sealed inference is late gossip, not misbehaviour.

Any host-signed stamp in the log counts as that slot's heartbeat claim, so an exchange whose response was lost but whose leg arrived through a peer's mempool still counts.

Compose sorts pending transactions with `txPriority` into the order the state machine requires: confirm, then finish, then validation.

Pinned finishes: `PinPendingFinish` holds a pending `MsgFinishInference` and `ErrorMiss` out of composing, so a heartbeat or catch-up cannot apply the finish as normal before `HandleErrorMiss` runs, and the finish and miss land together. The confirm is published first, since `VerifyErrorMiss` rejects a `Pending` record as `no_finish_tx`. `IsNonceCanonicalFinished` reports canonical status only; `IsNonceFinished` is also true while a queued `Finish` that would apply waits, so it is not proof the finish was sequenced.

## Catch-up

A host applies a diff only after every nonce before it, and a chunk all or nothing, so an identical resend is a no-op and neither skips nor doubles a nonce. A request carries at most one chunk of 200 diffs (`catchUpChunkSize`) within the host request cap. An inference whose backlog does not fit, or has at least `inlineCatchUpMeasureFrom` (16) diffs over `inlineCatchUpMaxBytes` (4 MiB, well under a proxy's 10 MB), is first sent the earlier nonces in chunks while the target diff is held back, because the host executes the inference when it applies it and needs the payload with it. That can delay this request by a chunk timeout per chunk. If that drain fails, the request carries the backlog anyway.

Chunked catch-up runs on the session lifetime context, not the request's, so a cancelled attempt stops waiting while the host keeps being caught up. Sends to one host share it: a send arriving while a run is queued joins it and raises its target, so a failing host costs one run at a time. The per-host turn is a channel rather than a mutex, so a waiter is a durable block inside a `synctest` bubble. A chunk is read when sent, so only one is held. Each try has its own 60 s timeout; a try that used all of it is not repeated. Retryable failures are no response, 5xx, 429 (including `storage_busy`) and the matching Connect codes; divergence, fork, other 4xx and an absent host would fail the same way again. A host is "unreachable" when the error carries no HTTP status and is not a cancel, too-large or `storage_busy`: a non-Connect error, or Connect `Unavailable` or `Unknown`. The fault signal is per host, so a send queued behind another run hears of its faults. A diff that cannot fit any envelope is an error.

A host whose catch-up was refused is not asked again until its backoff ends (1 s doubling to 30 s), so each send and vote does not reread a chunk from the store; a catch-up abandoned by its own context says nothing about the host.

A host reporting that it does not hold the escrow is rewound to the start of the history that can still be sent (0 with a store), since catch-up otherwise sends only what follows its cursor and it would never be taught again. `CatchUpAllHosts` replays existing diffs to every physical host, so a host the gateway never dispatched to still holds the escrow and can answer a validation or vote; it spends no nonce. `SyncHosts` also drains host mempools into diffs without finalizing.

A host at or past the catch-up target is still sent the target diff, because it signs a receipt only for a nonce its request carries.

## Retention and recovery

A session with a store keeps at most 256 diffs in memory; older ones are read back. Without a store it drops diffs at or below every host cursor, and keeps the prefix while any host is at 0. A failed store read returns no diffs, never a gap. Signatures are trimmed to the same floor, except the current nonce (settlement reads it) and each validator's highest one, which `SignatureStatus` credits at every nonce below it. `Signatures` returns the in-memory map; `SignaturesAt` copies what is held for one nonce, checked or not. Outcomes of inferences sealed long ago (and their clock mismatch samples) are dropped after `nonceOutcomeRetention` nonces, so a reader between `ProcessResponse` and `IsNonceFinished` still sees a fresh one.

`RecoverSession` replays stored diffs through a fresh state machine and requires the group to match. A snapshot (state plus each host's sync cursor) skips old diffs; without the cursor every host would look like nonce 0 and reject the gap. A host the snapshot does not name is at 0, and a cursor past the snapshot nonce is an unverified claim and is clamped. A blob without state, or one that fails to decode, is not restored and recovery replays from 1 with a fresh machine; `RestoreStateWithFloor` fails closed if the floor cannot be verified. The snapshot root is not compared with the diff hash, because a seal can fold into that nonce after the diff was stored. After a snapshot, diffs from the slowest cursor are backfilled so `diffsForHost` is contiguous, and signatures at the final nonce come from the replayed records, or from the store when nothing is left to replay. A snapshot is saved every 500 committed diffs, asynchronously: state and cursor are copied under `s.mu` and written outside it, and a save still running makes the next one skip. `FlushSnapshot` on retire writes one final snapshot so later rebuilds replay nothing, waiting up to about 2 s for an in-flight save; it writes anyway if that save is still running.

`ErrLocalStateUnrecoverable` is only for a proven integrity failure (a nonce gap or wrong nonce, a missing tail, a root mismatch on replay, or a finalizing session without a finalize nonce); the gateway leaves such an escrow unopened and reports it with the local-state reason. I/O errors, a full disk or chain timeouts stay fatal and unclassified, so rotation cannot mint replacements into a broken environment. A retried validation obs rebuild after a snapshot restore is best effort; a rebuild from nonce 1 and a non-gap dedup-key read error fail recovery. A recovered quiet session is due for a heartbeat immediately, and an in-flight turn still suppresses the next span until its timeout.

## Signatures and finalize

`Finalize` composes the diff that carries `MsgFinalizeRound` and the pending transactions, then N more rounds carrying what the previous host returned (hosts emit `MsgRevealSeed`) until the state reaches settlement; it then propagates the diffs and collects signatures, with no new diffs. An interrupted finalize (cancelled context or restart) resumes from its finalize nonce after refreshing host pending transactions; a settled one only collects signatures. A second concurrent call is refused. A cancelled caller is not a dead host, so a round is not composed then.

`CollectSignatures` tries the cheap `GET /signatures` first, since a host may already have signed via gossip, then falls back to catch-up, in parallel per host with its own timeouts, retrying and cancelling once quorum (2/3+1 by weight) is reached. Fetched and inbound signatures go through the same verification.

With a completion store (`SetInferenceCompletionStore`), each inference is journalled before its nonce is committed and the entry is deleted once a finish or timeout applies. `guardCompletion` refuses to finalize while sends are active, then works through the journal first; a settlement-generated seal does not prove execution completed. An entry whose nonce was never committed is an orphan and is cleared before the nonce is reused. The store requires durable session commits.

## Quiet settle

A queued receipt and `Finish` normally ride the next inference's start diff, which costs no extra nonce. Composing them immediately would charge a second `FeePerNonce` for the same inference. The quiet settle timer composes them only when no `PrepareInference` follows within `DefaultQuietSettleDelay` (5 min; testenv and e2e run with `TestQuietSettleDelay`, 5 s), and the next start cancels it. A completed request does not drain. `DrainUnpinnedPending` commits before sending, so a silent host still leaves the ledger updated and the next catch-up carries the diff; it ignores heartbeat backoff.

## Timeouts

The gateway tracks one outcome per nonce. `HandleTimeout` waits for the deadline and votes; `HandleTimeout` is `WaitTimeoutDeadline` followed by `VoteTimeout`, so a caller can call them separately and hold nothing while it waits. `VoteTimeout` never sleeps for a future deadline. `TimeoutReady` is one pass with no sleep; a refusal with a queued confirm publishes it, and hands off instead of voting if the record then started. Before waiting on an execution deadline for a record still `Pending`, the wait publishes the queued confirm and falls back to the refusal deadline if the record does not start. A queued confirm stamp ends the refusal wait: an execution deadline is voted only once the record is `Started`. A dropped receipt cannot support an execution timeout; the refusal path recovers it or refunds the pending record.

A finish can close a record before its deadline, so waits re-check every `timeoutClosePollInterval` and publish a queued finish. A finish that does not apply is not evidence that work completed, and the vote still runs. `ErrNonceFinishedWhileWaiting` is not a failure. A vote whose diff was not applied is reported (`ErrTimeoutNotApplied`, wrapped) rather than counted; a record already timed out by a peer's diff counts as taking effect. Votes are verified before they count, since one bad vote makes the chain reject the whole `MsgTimeoutInference`, and weight counts once per validator address. The executor's validator is excluded from voting through any of its slots. An execution vote never sends the prompt. A reject response may carry recovery transactions: a refusal keeps the receipt and finish, an execution timeout only a finish, and recovery landed only if the record actually moved. `WithTimeoutSink` (gateway scheduling) receives timeout facts under the session lock; a recovered session attaches one lane once.

Vote failure classes are a small fixed set, because they reach an accounting counter key where every distinct value multiplies rows: an expired queue wait, an RPC timeout, unreachable (including a round abandoned before the RPC left) and the classes of the host's error statuses. The dominant class is reported, ties broken alphabetically. While it holds its queue slot, a vote the verifier never answered (`IsTransientWriteError`) is retried once, since a vote is idempotent.

### Deadlines

Legacy mode (`devshard-0.2.x-v6`) uses a wall deadline: an anchor (the confirm time while queued or started, else the send time, or `StartedAt` after a restart) plus the configured refusal or execution timeout plus `TimeoutBuffer` (5 s, so verifiers have passed their own deadline). A zero `sendTime` means the restart path; a missing anchor stays unarmed, not the Unix epoch, though the epoch itself is a real, past anchor. A clock exactly on a refusal deadline is not past it, while the vote gate treats the deadline instant as due.

Header mode (`HeightsyncTimeoutClock`) decides from stamps: refusal from `time(StartedAtHeight)`, execution from `ConfirmedAtTimeMs` or the header map row, with no buffer and no wall trigger. A row with a different hash is a miss. A stamp miss wakes on a 250 ms feed poll, or for execution at the local wall expiry if that is later, and logs feed-behind once the wall passes. Legacy mode also compares, outside `s.mu`, its passed wall deadline with the stamp deadline (a shadow measurement) and counts a disagreement once per nonce and kind. Durations that overflow saturate.

`ErrInferenceMissed` reports a settled miss, which is the successful end of the miss path. Timeout votes carry no extra diffs beyond each verifier's own catch-up.

## Verifier queue

Every execution and refusal verification goes through a per-verifier semaphore, process-wide via `SharedVerifierQueue`, so many escrows cannot stack unbounded requests on one validator. `MaxConcurrentVerifierRPCs` is 32: one slot made a wave of timeouts wait behind one hung mempool fetch. Different verifiers are still hit in parallel. A waiter gives up after `VerifierQueueWaitTimeout` (120 s), which bounds goroutines under a hung verifier and stops stale votes, and counts as a verifier error. Remaining waiters are cancelled once the vote threshold is met, and a context cancelled at the end of the wait skips the RPC. `VerifyTimeoutSlowLog` flags a slow call, and the queue reports who holds a slot and how many others wait.

## Admission-free paths

Host pending-transaction refresh, catch-up, signature collection and the sending of pending or drained diffs use clients with admission control stripped (`getFinalizeClients`, `finalizeClient`): the diffs are already composed, and a participant budget refusing them would throw that work away. Finalize round sends and timeout votes go through the ordinary clients. A stripped RPC client holds the escrow's door on the shared peer connection, so the caller releases it when done. `Close` stops the loops, closes every host client and then the store.

`WaitRouterCatalog` polls the public `healthz` of each host base until one answers 200, with the SSRF guard on the client's dialer, since `InferenceUrl` is host-controlled. Root `/healthz` is never consulted, because a router process being up does not mean this version is serving.

A `StepTimer` receives the duration of lock, store and catch-up steps for the gateway's histogram. `StateSizes` exposes only sizes, never transaction contents.
