# Devshard Attack Vectors

## Executor refuses to work

Executor receives MsgStartInference but never signs a receipt.

After RefusalTimeout, verifiers challenge the executor via ChallengeReceipt. If the executor is unreachable or returns no receipt, verifiers vote accept. The user gets a full refund; the executor gets missed++ in HostStats.

ChallengeReceipt also handles the case where the executor is alive but the user never delivered the prompt. The verifier forwards diffs and payload through ChallengeReceipt, forcing the executor to either produce a receipt (and compute) or be marked unresponsive.

## User withholds or corrupts prompt

The user sends MsgStartInference but never delivers the prompt, or sends a prompt that doesn't match the committed prompt_hash.

Verifiers run VerifyPayload before forwarding to the executor. Mismatched prompt_hash, model, input_length, max_tokens, or started_at causes the verifier to reject the timeout. Corrupt payloads never reach vote threshold.

If verifiers also lack the payload (user never sent it to anyone), they reject the timeout because VerifyRefusedTimeout requires a valid payload. No payload means no timeout votes.

## User ignores MsgFinishInference

User receives the executor's MsgFinishInference but excludes it from diffs, then tries to claim timeout to avoid paying.

Timeout requires >voteThreshold signed accept votes. Hosts contact the executor during verification -- if the executor has the finish in its mempool, they refuse. The user can't suppress the executor's evidence from other hosts. An executor that restarted has an empty mempool, so it rebuilds the finish from the stored response before it answers ([inference-lifecycle.md](./inference-lifecycle.md#8-a-restarted-executor-rebuilds-a-lost-finish)).

After `grace` nonces without inclusion, the executor withholds its state signature. Without 2/3+ signatures the user can't settle. Grace is nonce-based (not time-based) because the user is the sequencer -- wall-clock time would let the user delay requests to game the window.

## StartedAt manipulation

User sends MsgStartInference with StartedAt=0. Timeout deadlines are computed as nowUnix - base >= timeout. With a past base both deadlines are immediately satisfied.

Refused timeout is safe: ChallengeReceipt delivers data to the executor, the executor produces a receipt, timeout rejected. Execution timeout is vulnerable: the executor just started computing, has no MsgFinishInference in its mempool yet, verifiers see the deadline passed and accept the timeout. User gets a full refund for work already started.

Execution timeout uses confirmed_at as its deadline base instead of started_at. The executor sets confirmed_at to its wall-clock time when signing the ExecutorReceiptContent. The signature covers this value, so the user cannot alter it. VerifyExecutionTimeout computes the deadline from confirmed_at, which the executor controls. Refused timeout still uses started_at because ChallengeReceipt makes it non-exploitable regardless of the base.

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

## Media links in a request

The user sends an image, video or audio part whose URL is `http://`, `https://` or `file://`, or gives the part a `uuid`.

A link makes the executor's ML node, and later every validator's, open a connection the user chose, also inside the host's network. The server behind the link can show the validators another file than the executor saw, and an honest executor is voted invalid. A `uuid` has the same effect through the ML node's media cache.

Fix: hosts accept only media sent inside the request as a `data:` URL. Every key of a content part that ends in `_url` is checked, so an unknown part type is covered. The executor finishes such a request at zero cost ([inference-lifecycle.md](./inference-lifecycle.md#7-a-refused-request-finishes-at-zero-cost)). A validator that meets a served answer to a linked request votes invalid without fetching the link, because every host on this version refuses such a request.

Tests: TestARequestNoHostMayRunNeverReachesTheNode, TestAValidatorNeverFollowsAMediaLink.

## Requests built to be refused

The user signs a request that every ML node refuses, so the executor signs a receipt and has nothing to finish. The execution timeout then costs it a miss, and the user pays nothing.

Fix: the refusal itself is a finish at zero cost. An executor that uses it to skip work risks an invalid result: a validator whose ML node serves the request votes invalid.

A file can also make the engine fail with a 500 instead of a refusal. For a request with files that is a finish at zero cost too, and it stands when the validator's engine fails as well ([inference-lifecycle.md](./inference-lifecycle.md#7-a-refused-request-finishes-at-zero-cost)).

The deterrent is weak in both cases: validators check only a sample of the finishes, so a host that falsely reports either is mostly not caught. It earns nothing for those requests.

Tests: TestARequestTheNodeRefusesFinishesAtZeroCost, TestAValidatorChecksARefusalAgainstItsOwnNode, TestAFileTheMLNodeFailsOnFinishesAtZeroCost, TestAValidatorRerunsAnEngineFailure.

## Challenges that make a host read storage

A challenge with no payload and no diffs makes the executor look for a stored response, so a group member or the escrow owner could send many of them to load its storage.

The host reads only for an open inference of its own slots, with none of its own finishes queued and nothing executing. Challenges for one inference share one rebuild, which ends after a minute. It looks at no more than 4 epochs and repeats a failed read at most twice, a second apart. An escrow has at most 4 rebuilds at once on a host, and after a failed one the inference is not read again for 30 seconds. The read holds no lock of the session, so it delays only the challenges that wait for a rebuild.

## Slots withhold the final state signature

Six of the sixteen slots can refuse to sign the final state. Settlement needs eleven signatures, so the escrow stays unsettled. When that epoch is pruned, the whole amount is split equally across the slots.

That payout is a temporary choice while devshard is experimental. It is not the target design. [Unsettled escrow distribution](./unsettled-escrow-distribution.md).

## Reading another escrow's video

A video stays on the executor's disk after the finish, and its nonce is easy to guess.

Fix: the video routes answer only the escrow's creator. The signature covers the method, the nonce and the path, so one made to read a status neither opens the file nor deletes it, and it expires with the 30-second clock window every request has. A video request reaches the ML node only as a fixed list of fields, so it cannot name a link, a file or weights.

Tests: TestNobodyElseReachesAVideo, TestARequestOutsideTheAllowedFieldsIsRefused.

## Paying for a small video and getting a large one

The user reserves 64 tokens with `max_tokens` and puts `Max_Tokens` for a 108 000-token video beside it. The reserve is checked by a parser that tells the two apart, and `encoding/json` reads both as one field. A host that let the second one through would generate the large video and be paid 64 tokens at most.

Fix: a video request may hold only the exact field names, each once. The steps are limited too, because they cost the host GPU time and do not change the price.

Tests: TestABudgetNamedTwiceIsRefused, TestARequestOutsideTheAllowedFieldsIsRefused.

## Charging for a video that was not made

Two runs of a video cannot be compared, so no replay shows whether an executor earned what it claims. It could claim the whole reservation for a failed one.

Fix: a validator compares the claimed tokens with the request and the stored record, which needs no replay, and votes invalid on a difference.

Tests: TestAValidatorChecksOnlyWhatAVideoClaims, TestAHostOfAVideoModelChecksClaims.

## Ordering a video that cannot be ready in time

The user orders the largest video with the most steps, and the ML node cannot make it before the escrow's execution timeout. The node works on it for up to 31 minutes at the default timeout, and the user pays nothing.

That is accepted, because a video that was not made claims nothing. The loss is bounded: a request has limits on size, length and steps, one process generates at most `DEVSHARD_MAX_RUNNING_VIDEOS` videos at once, 2 by default, and refuses the next one, and a minute before the timeout the host gives up and deletes the job, which stops the node's work. [Video generation](./video-generation.md#when-a-video-is-not-made).

Test: TestAVideoThatCannotBeMadeCostsNothing.

## A request that reads differently to executor and validator

The prompt hash covers the canonical JSON, so many raw bodies share one signature. The user writes a key as `\u0070rompt`, adds a `null` twin in another case, or sends a seed no float holds. An executor that judged the raw body and a validator that judged the stored canonical one would disagree on what was asked, and the honest executor would be voted invalid.

Fix: the executor canonicalizes the prompt first and decides everything on that form.

Tests: TestAnHonestExecutorIsNeverVotedInvalid.

## A body that names another model

The user signs a start for one model and names another in the body. The executor locks a node of the signed model, that node answers 404, and the executor has nothing to finish.

Fix: every host refuses such a chat request, which finishes it at zero cost; a video is always made with the signed model, whatever its body names ([inference-lifecycle.md](./inference-lifecycle.md#7-a-refused-request-finishes-at-zero-cost)).

Tests: TestARequestNoHostMayRunNeverReachesTheNode, TestAValidatorChecksARefusalAgainstItsOwnNode.
