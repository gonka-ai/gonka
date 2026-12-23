# Devshard Attack Vectors

## Executor refuses to work

Executor receives MsgStartInference but never signs a receipt.

After RefusalTimeout, verifiers challenge the executor via ChallengeReceipt. If the executor is unreachable or returns no receipt, verifiers vote accept. The user gets a full refund; the executor gets missed++ in HostStats.

ChallengeReceipt also handles the case where the executor is alive but the user never delivered the prompt. The verifier forwards diffs and payload through ChallengeReceipt, forcing the executor to either produce a receipt (and compute) or be marked unresponsive.

## User withholds or corrupts prompt

The user sends MsgStartInference but never delivers the prompt, or sends a prompt that doesn't match the committed prompt_hash.

Verifiers run VerifyPayload before forwarding to the executor. Mismatched prompt_hash, model, input_length, or max_tokens causes the verifier to reject the timeout. Corrupt payloads never reach vote threshold.

If verifiers also lack the payload (user never sent it to anyone), they reject the timeout because VerifyRefusedTimeout requires a valid payload. No payload means no timeout votes.

## User ignores MsgFinishInference

User receives the executor's MsgFinishInference but excludes it from diffs, then tries to claim timeout to avoid paying.

Timeout requires >voteThreshold signed accept votes. Hosts contact the executor during verification -- if the executor has the finish in its mempool, they refuse. The user can't suppress the executor's evidence from other hosts.

After `grace` nonces without inclusion, the executor withholds its state signature. Without 2/3+ signatures the user can't settle. Grace is nonce-based (not time-based) because the user is the sequencer -- wall-clock time would let the user delay requests to game the window.

## Collusion in a CPU usage challenge

The verifier queue is public, so an executor can know who will check it. An assigned verifier that colludes with the executor can close the dispute with a signed `VALID`, and the executor keeps its payment. The signed answer stays in the diff history, and sampled ML validation still applies to the inference. After group admission, a violation batch invalidates the Finish when the distinct signers' combined slot weight exceeds `VoteThreshold`. One signer holding two of three slots exceeds a threshold of one on its own. Each address contributes its weight once. See [CPU challenge states](inference-lifecycle.md#cpu-challenge-states).

A participant that colludes with the executor can also end the dispute without being its verifier. Any group member other than the executor can apply a `MsgValidation` for the record. The state machine does not check that the sender was sampled, on v7's own ML path either: each host samples with its own secret seed, and v7 no longer reveals the seeds. This works at any stage of the dispute, also after a verifier signed a violation and the group was admitted. The record then stays `Finished` with the ML closure recorded, and only sampled ML validation still covers it, as on v7 without a dispute: a negative vote from an honest sampled validator moves it to `Challenged`. See [ML closure and signed history](inference-lifecycle.md#ml-closure-and-signed-history).

The [token checks](inference-lifecycle.md#token-count-verification) bound the output claim for the stored body. An input check also requires a text-only request and a model allowance. The gateway needs its own observations to know which bytes it received.

## Timeout clock manipulation

Timeouts carry no wall-clock time. MsgStartInference must carry exactly the height-sync floor F at its nonce, and the record keeps that floor (height and block hash) as its start anchor. The executor signs its receipt over the same floor, and the confirm anchor is F at the nonce where the receipt lands. Each anchor also stores the block time of its floor block. A timeout applies only when the block time of F at the timeout's nonce, minus the anchor's block time, is at least the timeout. The auto-seal clock is the latest confirm block time, and its grace is measured the same way.

A block time is taken only from the verifier's own chain view, and only when that block's hash equals the floor hash. A height the chain has not produced, or a hash that is not the canonical block at that height, gives no time: the diff waits (header pending) or is rejected (header mismatch). No block interval is ever substituted. A host that is a block behind waits for its node and retries.

The user cannot back-date an anchor: a start or receipt stamped anywhere but the floor is rejected. A record with no anchor (the escrow's first inferences, before any host stamp) can never time out; settlement refunds it instead of paying it.

F only moves on host-signed claims (finishes and height acks), so the user cannot advance the timeout clock alone. A host that signs a fabricated future height cannot advance it either: the fabricated block has no header on any honest node, so no verifier can read a time for it, and the gateway does not sequence a floor raise its own chain cannot prove.

Carried `observed_time_ms` is a separate clock from that header lookup. See [Future carried stamp time](#future-carried-stamp-time).

## Future carried stamp time

Seal and drain read the carried `TimeMs` of the floor point four blocks behind the latest floor. `TimeoutDue` reads the carried time of the current floor. A host writes that time as `observed_time_ms` on a height ack, a confirm, or a finish.

Two stamps move it. A host acks height 999,990 and then 1,000,000, each with a bogus hash and a time ten years ahead. The floor becomes 1,000,000. The point four blocks behind it is 999,990, and that point carries the fabricated time. Drain treats every live record as past due and settles it Finished at `ReservedCost`. The user pays for work that never finished. Two Finish stamps on the host's own confirmed inferences do the same. A raise of one or two blocks with a time far ahead does the same: the height checks do not read the time.

The explanation and the bound are in [Async header time for timeout and challenge](./async-header-time-timeout.md#a-carried-time-can-sit-far-ahead-of-the-chain).

## Redundant validations halt devshard

A second MsgValidation for an already-challenged inference fails because rec.Status != StatusFinished. The failed tx stays in the mempool, goes stale, and causes the host to withhold its signature.

Fix: applyValidation returns nil (no-op) for already-resolved states (Challenged, Validated, Invalidated). Same pattern as applyValidationVote's skip for resolved challenges.

Test: TestApplyDiff_Validation_Redundant_NoOp.

## Gossip seen-map poisoning

OnNonceReceived stores (nonce, stateHash) in the seen map without verifying stateSig. An attacker who passes isAllowedSender (including the user) can inject a fake (nonce, fakeHash). When a legitimate host gossips the real hash for that nonce, equivocation is falsely detected.

Fix: two layers. (1) Gossip endpoints restricted to group members only -- the user has no business gossiping (it's host-to-host). (2) handleGossipNonce verifies stateSig recovers to the claimed slot's address before calling OnNonceReceived. Only validly-signed state attestations enter the gossip layer.

Tests: TestAttack_UserCannotGossip, TestAttack_GossipUnverifiedNonce.

## Seed grinding via signature malleability

Validator tries to produce multiple valid signatures for Sign(escrowID) to pick a favorable seed.
Enforce to use previously used warm key.

## Mempool gossip DoS

[TODO]

A malicious group member gossips an invalid tx (e.g. MsgFinishInference with a bad signature). OnTxsReceived adds it with ProposedAt=0. HasStaleEntry evaluates 0+grace < currentNonce -- immediately stale. The host withholds its state signature. The invalid tx never gets applied (state machine rejects it), so RemoveIncluded never removes it. The session stalls.

Gossip is restricted to group members (not any external node). A malicious member can already withhold their own signature, so this amplifies the damage -- one bad host causes all others to withhold too.

## Slots withhold the final state signature

Six of the sixteen slots can refuse to sign the final state. Settlement needs eleven signatures, so the escrow stays unsettled. When that epoch is pruned, the whole amount is split equally across the slots.

That payout is a temporary choice while devshard is experimental. It is not the target design. [Unsettled escrow distribution](./unsettled-escrow-distribution.md).
