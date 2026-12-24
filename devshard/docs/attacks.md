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

Leaving the finish out does not save the user money either: the final drain credits the executor with the reserved cost of an answer that never got its finish. Production hosts do not withhold their state signature over a missing finish; `WithGrace`, which would do that after `grace` nonces, is used only in tests.

## StartedAt manipulation

User sends MsgStartInference with StartedAt=0. Timeout deadlines are computed as nowUnix - base >= timeout. With a past base both deadlines are immediately satisfied.

Refused timeout is safe: ChallengeReceipt delivers data to the executor, the executor produces a receipt, timeout rejected. Execution timeout is vulnerable: the executor just started computing, has no MsgFinishInference in its mempool yet, verifiers see the deadline passed and accept the timeout. User gets a full refund for work already started.

Execution timeout uses confirmed_at as its deadline base instead of started_at. The executor sets confirmed_at to its wall-clock time when signing the ExecutorReceiptContent. The signature covers this value, so the user cannot alter it. VerifyExecutionTimeout computes the deadline from confirmed_at, which the executor controls. Refused timeout still uses started_at because ChallengeReceipt makes it non-exploitable regardless of the base.

## Redundant validations halt devshard

A second MsgValidation for an already-challenged inference fails because rec.Status != StatusFinished. The failed tx stays in the mempool, goes stale, and causes the host to withhold its signature.

Fix: applyValidation accepts a record that is Finished, Challenged, Validated or Invalidated. On a Challenged record the validation counts as a vote. On a resolved record (Validated, Invalidated) it only records that the host took part. A second validation from the same address is a no-op.

Test: TestApplyDiff_Validation_Redundant_NoOp.

## On-demand validation

The escrow owner can ask a host to validate a finished answer of another host (`RequestValidation`, see [inference-lifecycle.md](inference-lifecycle.md), "On-demand validation"). Without a limit an owner could have every answer replayed, or keep sending one executor's answers until honest validators flag some of them by mistake.

Fix: for an executor address with F finished answers in the escrow, the group takes at most `T = 3 + floor(F/4)` on-demand validations. Validation `j` belongs to entry `j mod n` in the list of the `n` slots of the other addresses. The list walks the group from the executor's first slot and names every address's first slot, then every second slot, and so on. A host accepts while it has taken fewer validations than it has entries among the first `T`, so the hosts' shares add up to `T` however the owner spreads its requests, and no message between hosts is needed.

| 16 slots | F=1 | F=12 | F=100 | F=1000 |
|---|---|---|---|---|
| One slot per address, whole group | 3, on 3 hosts | 6 | 28 | 253 |
| Executor 8 slots, B 4, C 2, D 2 | B 1, C 1, D 1 | B 2, C 2, D 2 | B 14, C 7, D 7 | B 126, C 64, D 63 |

- **Small escrows.** The first answer can be validated by up to three different addresses, so one offline host, or one host that says "valid", does not end the matter. The price is that many tiny escrows allow up to three replays per answer.
- **Restart.** Both counts are in memory. A restarted host starts them at zero and gets back its share of the three starting validations, but no share of the quarter for answers finished before the restart.
- **Several processes of one address** count separately, and each counts all finished answers. A validation lease still stops the same answer from being validated twice by one address.
- **No result.** A validation that ends without one (ML node error, lease held elsewhere) stays spent. Giving it back would let an owner make a host fetch the same payload again and again. The host remembers its last 256 such validations and answers `CANNOT_VALIDATE` when asked again, so a repeat costs neither side anything until that memory or the process is gone.
- **No host setting.** The share is a constant, because an executor that cheats would be the first to turn the feature off. A host that cannot validate answers with the reason, and the owner asks another one.
- **An error answer is not judged.** An error such as "the prompt is too long" has no recorded tokens to compare, and the owner picks the prompt. An on-demand validation of an answer that carries a top-level error, streamed or plain JSON, and claims no input and no output tokens therefore ends without a verdict. An error that claims tokens is judged, and so is an empty answer without an error. An executor gains nothing by answering with errors: they are free, sampled validation still judges them, and a streamed one that is no refusal (400 or 422) can be settled as an error miss.
- **A video is judged like a sampled one**, by the tokens it claims and by one step (see [video-generation.md](video-generation.md)). While a failed step gives no vote, its validation ends in `CANNOT_VALIDATE`. The host's own sampled validation of that video still runs, so an owner cannot use up its turn with a request.
- **One video at a time.** A host that is validating a video answers `NO_CREDIT` to a request for another. Two requests that reach a free host together can both be taken; one of them then ends without a result and stays spent.
- **One missed fetch is no evidence.** The owner also picks the moment of the validation. When the executor does not deliver the payload (no attach, no response, a rate limit that outlasted its retry), an on-demand validation waits two minutes and fetches once more before it votes "invalid". A payload that is gone, too large or does not match its hashes stays final. Two minutes outlast a process restart and leave about 28 of the 30 minutes that the default grace keeps for the validation and the vote. If the escrow closes earlier, the record seals without that verdict and the executor stays paid. Sampled validations and the votes of an open vote do not wait.
- **An executor that hides.** The gateway first waits for an executor that does not show its mempool, so that a short outage is not held against it, but for at most 10 minutes from the request. Then it asks a host anyway, and an executor that still does not hand the payload over is voted "invalid". Refusing `GetMempool` therefore delays a validation and does not prevent it, except for a request made in the last 10 minutes of the time a validation may start.
- **A forged result.** A host can put a validation in another host's name into its mempool. The gateway sequences only results that the state machine would count, so a forged one costs the escrow no nonce, and it reads every mempool on its own, so a copy in the forger's does not keep the real one out. In one mempool it tries only the first copy of a result. `devshardd` takes no gossiped transactions, so no other host can put a copy into the asked host's mempool. A host that takes them (`devshard-host`) can get a forged copy that hides the real result for a read, or that makes the host skip the validation.

What an owner can still do with a quarter:

- Choose which quarter. Prompts picked to get honest answers flagged reach a validator more often than under random sampling. A refund still needs more than `VoteThreshold` slots to say "invalid".
- Spend hosts' time: one replay per validation, unpaid as for a sampled validation, and a vote of the whole group for each "invalid" result.
- Ask again after a "valid" result, or leave that result out of the diffs. Every ask counts toward the limit.
- Use up validation credits that a sampled validation would have used.

Tests: TestOnDemandValidationAllowance_BoundAndSmallEscrow, TestHostRequestValidation_QuotaAndRestart, TestSessionHandler_RequestValidationOwnerOnly.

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

## Making a check look like a false video, or a call to somewhere else

A check of a video passes data from the executor to another host's ML node. The executor could break the transfer off, so that half of it looks like a false video, or try to make the checking host or its ML node call an address of its choice. A stranger could call the relay, whose path the public proxy forwards.

Fix: the relay states the full length of the message and breaks the connection when less arrives, and the host drops the verdict of a check whose relay saw any failure. The executor's address comes from the chain, and nothing in a message is used as one. The relay needs a random token, which allows one opening and one reveal for one video while the check runs. An executor opens a video only to a member of its group who sends the right random value.

A host that does not open its video gets an invalid vote. It can still answer that the video is too old or unknown to it, which gives no vote. [Video generation](./video-generation.md#how-another-host-checks-a-video).

Tests: TestACheckThatBreaksGivesNoVerdict, TestAnExecutorThatDoesNotOpenItsVideoIsVotedInvalid, TestOnlyTheExecutorsFaultBecomesAVoteOnAnUnopenedVideo, TestAFailedRevealDropsTheVerdict, TestATokenAllowsOneOpenAndOneReveal, TestAStepIsRefused.

## Ordering a video that takes hours

A video has no execution timeout, so its host is paid when it finishes, however long it takes. The user's money stays reserved until then, and a host that falsely says it is still making the video keeps it reserved until the settlement and is then paid.

That is accepted. A request has limits on size, length and steps, the ML node queues orders and refuses one when its queue is full, and a video that was not made claims nothing. [Video generation](./video-generation.md#when-a-video-is-not-made).

Test: TestAVideoThatCannotBeMadeCostsNothing.

## A request that reads differently to executor and validator

The prompt hash covers the canonical JSON, so many raw bodies share one signature. The user writes a key as `\u0070rompt`, adds a `null` twin in another case, or sends a seed no float holds. An executor that judged the raw body and a validator that judged the stored canonical one would disagree on what was asked, and the honest executor would be voted invalid.

Fix: the executor canonicalizes the prompt first and decides everything on that form.

Tests: TestAnHonestExecutorIsNeverVotedInvalid.

## A body that names another model

The user signs a start for one model and names another in the body. The executor locks a node of the signed model, that node answers 404, and the executor has nothing to finish.

Fix: every host refuses such a chat request, which finishes it at zero cost; a video is always made with the signed model, whatever its body names ([inference-lifecycle.md](./inference-lifecycle.md#7-a-refused-request-finishes-at-zero-cost)).

Tests: TestARequestNoHostMayRunNeverReachesTheNode, TestAValidatorChecksARefusalAgainstItsOwnNode.
