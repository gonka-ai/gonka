# host

The per-escrow host: it applies the user's diffs, signs state, signs executor receipts, runs and validates inferences, persists the journal and answers other hosts. Timeout verification is described in [host-timeout-verification.md](../docs/host-timeout-verification.md), and the rules diffs are applied under in [state/README.md](../state/README.md).

## Handling a request

A request carries diffs and possibly the payload of the current inference. The host applies the new diffs, answers heartbeats, signs the executor receipt if it is the executor, signs the state, and collects validation work. Execution is always deferred to the caller, so the receipt is sent before inference starts. If the caller has gone by the time the diffs are applied, they stay applied but no receipt is signed, since an execution nobody reads would only orphan the inference.

Authorization comes from applied state, never from the start message bytes in the request: a stale diff is skipped without being verified and must not authorize execution. The payload is checked against the applied record, and its accounting fields must cover the prompt the executor will run: the input length equals the prompt byte length, and the declared maximum tokens cover the effective body limit. The chain's maximum nonce is enforced before a new diff is applied; while the session is active, a diff carrying completion work must also stay within that maximum minus the finalization reserve.

A host may be given checkers that withhold the state signature, for example when its mempool holds entries older than a grace window. Production does not use the grace checker: settlement is protected by the deterministic drain, and withholding would freeze settlement when recovery gossip exists to get a finish sequenced.

## Executor receipt

The receipt is published as a confirm-start transaction in the mempool, so a lost response does not lose it. A host hands out the same bytes on every retry, and whichever copy lands in a diff clears the queued one; among several of its own, the earliest proposal wins. A gossiped copy never stands in for the host's own receipt. The receipt is stamped with the higher of the header the host just read and the floor; with neither, the response carries no receipt and a later request for the same nonce signs. A receipt is returned only while the record is pending.

## Execution

Execution is detached from the request that started it: once the receipt is out the inference is owed, and a client that leaves must not stop the model run, the payload store or the finish. The detached run has a deadline of the session's execution timeout, or the [default](../types/README.md#session-configuration) when the session sets none, past which the work could not be settled, and which keeps a wedged engine from holding the inference forever.

A repeated request does not start a second run while one is in flight, and returns the receipt only while the record is pending. The stored response body is replayed when the inference has finished, or when this process already has its finish queued; a timed-out inference is never replayed. A started inference with no finish queued or applied and no run in flight was lost by an earlier process, so its finish is published from the stored response and the model is never run again. A pending record the request did not create may have been run by an earlier process too, so the stored response is tried before the model. The stored body is read outside the host lock at the escrow epoch and its neighbours, and a read failure sends the response without a body so that the signature and mempool are not lost.

## Mempool and recovery gossip

The mempool holds transactions this host proposed or received that no diff has included yet; inclusion is matched by hash. The user is the only sequencer, so if it fails to absorb a finish, the executor re-broadcasts it by gossip once it is older than two full slot rotations. Only the host's own finishes are re-broadcast. When several receipts for one inference are queued, the one proposed at the earliest nonce is returned, then the one with the smaller executor signature; the confirm time inside the signed receipt is not used to pick, so a later proposal with an earlier wall clock cannot replace the first receipt this host produced. A gossiped transaction whose record has already moved past it is dropped, checked under the host lock so that it cannot race the apply.

## Applying and persisting diffs

Every incoming diff goes through one writer per host. Requests queue their diffs; one worker validates everything queued as one chain, writes it in storage batches and commits it to memory, so concurrent catch-up requests share one transaction instead of one per diff. The creator's signature is checked before a diff is queued, so a relayed diff cannot hold a nonce against the creator's own copy. The host lock is released while a batch is queued and written, and at most 200 diffs are validated per hold.

A request cancelled before the worker takes its diffs writes nothing; once taken, the request waits for the batch. The batch is cancelled only when every waiter has cancelled, and it has a deadline, the latest of its waiters', only when every waiter has one; an expired batch reports storage busy. A committed diff is reported once, to the first waiter that succeeded with it. Validation observability is recorded only after commit, because the trial apply is what rejects late validations. Those writes happen off the lock with a cap, and are dropped when the store is too slow.

A gap below an incoming diff is healed from durable storage page by page; if the store cannot supply a contiguous range the request fails. This is how a standby replica with stale memory catches up, and it also does so on a mempool poll, so that a survivor can take over work released by a stopped owner. State snapshots are written every 500 nonces and on entering settlement, copied under the lock and serialised outside it.

## Challenge claims

A challenge request applies a range of diffs that may overlap other challenge requests. Each claims a contiguous nonce range before decoding it, so that another request waits instead of decoding the same nonces. Decoding and signature checks happen off the host lock, one diff at a time, and stop at the first bad signature; the prefix before it is applied. A claim stacked above another waits only until the lower batch is in the writer queue, not until it is applied, so both can share a batch, and for at most half the remaining deadline. A request waits on others at most eight times; a wait on a failed claim that has left the list does not count, so failing signatures cannot use up the cap. Nonces already applied are never decoded, and a hole is reported as an error rather than success for the page.

A challenge page is at most 4 MiB of wire allowance (stored transaction bytes plus 128 per diff) and 8192 nonces, and the payload rides with the last page when it fits. A challenged receipt also queues the confirm-start, because the verifier discards the receipt after its vote and the finish could otherwise not apply. An invalid payload yields no receipt and no error, since the executor is reachable.

## Height-sync duties

A host answers each newly applied heartbeat addressed to its slot with a height acknowledgement, even when its block oracle fails, and stops once the session finalizes. The stamp in the log is the higher of its own tip and the floor as of the next nonce, the soliciting heartbeat included; its own reading appears only in the response envelope and the sync state. Carrying the floor is not a claim of its own, and a host carries it even when it is above its tip, because a height is judged where it enters the log.

The host probes missing acknowledgements after their window. A probe never attributes blame, broadcasts or writes a mark, and the responder replays a signed answer byte for byte. Close-ready arming depends on elapsed silence from the user and is re-checked on every read, so it needs no tick.

## Signatures and finalization

A state signature received by gossip must recover to the sender's slot and match the stored state hash for its nonce; it is stored for all slots of that validator. A nonce is finalized when more than two thirds of slots have signed it.

## Validation

The state machine maintains the set of inferences this host owes a validation. The host filters it by model support, work already queued or in flight, cooldown and mempool, and takes a lease before fetching payloads. A job is re-checked before the lease and the record is re-read after validating, to catch a challenge that arrived meanwhile: a finished record gets a validation, a challenged one a vote.

An inference whose lease is skipped stays out until it leaves the validatable set. A lease held by another process waits out a 30 second cooldown. A payload already pruned on the executor means the window is over: the attempt ends without a vote and, like any failed attempt, waits out the cooldown. Before a process is released during a rolling update it stops taking new leases and cancels payload fetches still open on peer connections, while a validation that already has its payload continues; closing the host cancels them and waits, so leases are released while storage is still open.
