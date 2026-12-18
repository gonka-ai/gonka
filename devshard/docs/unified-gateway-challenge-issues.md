# Unified gateway challenge: revalidation issues

**Plan:** [unified-gateway-challenge-plan.md](./unified-gateway-challenge-plan.md)  
**Scope:** Steps 1–11 as landed, plus `Cancelled` for `MsgEmptyChunk` / `MsgSignedCount` and `Failed` for a valid `MsgSignedError`. Steps 12–14 apply in state. The context-length timeout submits `MsgContextLimit`. An unsigned empty body is submitted by `ReviewUnsigned`. Paid validation does not start until one validator is selected.  
**Status:** [I11](#i11), [I12](#i12), [I13](#i13), [I14](#i14), [I23](#i23), [I24](#i24), [I1](#i1), [I2](#i2), [I4](#i4), [I5](#i5), [I6](#i6), [I7](#i7), [I8](#i8), [I9](#i9), [I10](#i10), [I15](#i15), [I16](#i16), [I18](#i18), [I19](#i19), [I20](#i20), [I21](#i21), [I22](#i22), [I3](#i3), [I26](#i26), and [I27](#i27) are fixed. [I17](#i17) is deferred: a restart reconnects to the open stream, and a lost empty-stream proof is accepted. [I25](#i25) is deferred: production does not submit `MsgPayValidation` until one validator is selected.

Checked and sound, and not listed below: a forged chat-frame signature is refused; a frame signed for another inference id is refused; an earlier frame used as `cur` fails the hash chain; an empty-chunk and a signed-count proof re-run the fault on apply; the gateway queues only one of the two cancel proofs. A withheld Finish sorts before `MsgChallenge` in one diff, and a proof that fails apply is dropped from the compose rather than wedging it. The vote store keeps the first settled vote per kind and Finish hash. `ServeVerifyChallenge` is owner-only, rejects sealed inferences before grading, and caps span evidence at admission. `TokenCountStrikes`, the context-limit sums, and `ValidationFee` are overflow-safe. A proposer or grade signature whose length is not 65 bytes is refused before ecrecover. A chat-frame signature must be 64 bytes. A second `MsgPayValidation` is refused, and a host cannot propose one. The honest sink cannot produce a `[DONE]`-only chunk. `CountTokens` returns when the buffer has no event boundary.

## Summary

### Unclosed

| ID | Status | Severity | Area | Issue |
| --- | --- | --- | --- | --- |
| [I17](#i17) | Deferred | Medium | Logic | Signed-count spans and the winner binding do not survive a restart |
| [I25](#i25) | Deferred | Medium | Logic | The first valid vote spends the validation fee while a challenge can still open |

### Fixed

| ID | Status | Severity | Area | Issue |
| --- | --- | --- | --- | --- |
| [I11](#i11) | Fixed | High | Logic | The signed-error proof never verifies on a production stream |
| [I12](#i12) | Fixed | High | Logic | The sink drops an error that arrives before the first token |
| [I13](#i13) | Fixed | High | Security | The token-count tail is not bound to be the last frame |
| [I14](#i14) | Fixed | High | Security | One oversized event blinds the stream's evidence for good |
| [I23](#i23) | Fixed | High | Logic | A signed context-length phrase finishes as a normal completion |
| [I24](#i24) | Fixed | High | Logic | The gateway never starts an empty-body cancel or a validation check |
| [I1](#i1) | Fixed | Medium | Security | Cancel span is not bound to this escrow |
| [I2](#i2) | Fixed | Medium | Logic / security | A signed terminal error is `Failed`, not a miss |
| [I6](#i6) | Fixed | Medium | Logic | Cancel proofs do not increment `Invalid` |
| [I19](#i19) | Fixed | Medium | Logic | A context-limit vote cancels, and the gateway reports the same |
| [I15](#i15) | Fixed | Medium | Security | The three revealed-chunk caps disagree off the default schedule |
| [I16](#i16) | Fixed | Medium | Security | Violation capture is unbounded and every snapshot rewrites them all |
| [I4](#i4) | Fixed | Low | Security | Cached challenge vote ignores the current Finish hash |
| [I5](#i5) | Fixed | Low | Settlement | Chain host stats omit `Cancelled` and `Failed` |
| [I21](#i21) | Fixed | Low | Settlement | Pulsar host stats omit the counters the hash now includes |
| [I7](#i7) | Fixed | Low | Logic | Both cancel proofs in one diff apply neither |
| [I8](#i8) | Fixed | Low | Logic | Usage at ×1.2 starts a vote the checkers cannot confirm |
| [I9](#i9) | Fixed | Low | Performance | Signed-count apply scans up to 2 MiB under the write lock |
| [I20](#i20) | Fixed | Medium | Security | A span over the schedule budget is dropped, not struck |
| [I18](#i18) | Fixed | Low | Performance | SQL evidence prune full-scans and decodes every row |
| [I22](#i22) | Fixed | Medium | Logic | SQL prune drops a fresh winner binding because a loser attempt expired |
| [I3](#i3) | Fixed | Medium | Security | A `CONTEXT_LIMIT` vote still does not re-grade the evidence |
| [I26](#i26) | Fixed | Medium | Security | An empty-response body is hashed and scanned with no size cap |
| [I27](#i27) | Fixed | Medium | Security | A grade or vote list has no length cap before it is copied |
| [I10](#i10) | Fixed | Info | Docs | Plan text still describes the old outcomes |

---

## High

### I11

**The signed-error proof never verifies on a production stream** · Fixed · High · Logic · [↑ Summary](#summary)

`MsgSignedError` now carries a `ChatFrameSpanEvidence`. `prev` is the previous signed frame (the receipt when that was signed first). `span_bytes` is the opened chunk that contains the error. `CheckSignedError` chains from `prev` instead of hashing the stream prefix as chunk 0. The verifier records that span as `ErrorSpan`.

`CheckSignedError` used to hash the retained prefix as one chunk anchored at the stream seed and compare it with the frame’s content hash. The executor signs the receipt as chunk 0 before execution (`FlushNow`), so a terminal error always lands in a later chunk whose content hash chains from the receipt frame. The two never matched, `signedErrorMessage` returned nil, and every signed error degraded to the `MsgErrorMiss` vote.

A receipt frame followed by an error chunk now verifies, including through the sink (`TestChatFrameVerifier_ErrorAfterReceiptChainsFromTheReceipt`). A hash that still treats the whole prefix as chunk 0 is refused. An error before the first token is its own signed chunk (I12).

- `devshard/state/chat_proof.go` — `CheckSignedError`
- `devshard/transport/inference.go` — receipt write, `flushSSENow`
- `devshard/transport/chat_gzip.go` — `commit`, `FlushNow`
- `devshard/cmd/devshardctl/redundancy.go` — `signedErrorMessage`

### I12

**The sink drops an error that arrives before the first token** · Fixed · High · Logic · [↑ Summary](#summary)

`scheduleSignedEvent` still returns early for a bare `[DONE]` when nothing is pending. An error (`Failed`) is committed and signed as its own chunk. `TestChatFrameVerifier_ErrorBeforeFirstTokenIsSigned` covers a receipt flush followed by an error and no content token. `TestChatFrameSink_DoneAfterReceiptSendsNoDoneChunk` keeps the bare `[DONE]` off the wire.

`scheduleSignedEvent` used to return early for every terminal event when nothing was pending. After the receipt’s `FlushNow` nothing was pending, so an engine error that arrived as the first event was never committed. `Close` ran the same guard and dropped it again, then signed a receipt-only tail.

Verified with a throwaway probe: the wire holds only the receipt frame. The client sees a receipt and a clean end — no error, no `[DONE]`, and no truncation error, because a receipt was seen (`ErrSSEStreamTruncated` requires neither). The gateway holds no error frame and no error lines, and a Finish of 0 tokens agrees with the signed count of 0. An immediate engine failure is indistinguishable from an executor that did no work. An error that arrives after content is committed and signed into the tail correctly.

- `devshard/transport/chat_gzip.go` — `scheduleSignedEvent`, `Close`
- `devshard/transport/inference.go` — receipt `FlushNow`
- `devshard/transport/client.go` — `ErrSSEStreamTruncated`

### I13

**The token-count tail is not bound to be the last frame** · Fixed · High · Security · [↑ Summary](#summary)

`ChatFrameSignatureContent.end_of_stream` is set on the signature that ends the hashed stream: `[DONE]`, an error, or the bytes `Close` still signs. Protobuf omits false, so an intermediate frame's preimage is unchanged. `TokenCountFault` requires the flag after the signature check. Flipping it on an earlier frame breaks that frame's signature. The gateway starts the vote only when the live tail has the flag.

An executor who never sets the flag cannot be struck for a high `Finish`. The host has no flagged frame to grade.

- `devshard/proto/devshard/v1/diff.proto` — `ChatFrameSignatureContent.end_of_stream`
- `devshard/transport/chat_gzip.go` — `flushChunk`, `Close`
- `devshard/state/token_count.go` — `TokenCountFault`

### I14

**One oversized event blinds the stream's evidence for good** · Fixed · High · Security · [↑ Summary](#summary)

The sink cuts plaintext into chunks of at most 16 KiB before it signs, including in the middle of a finished event. A signature is written every `SignEvery` of those chunks. The content token is counted on the chunk that contains the closing blank line. `NoteEvent` settles signatures that close before that byte with the previous count, so a signature inside the event is not charged for its token. A default-schedule event larger than the evidence budget no longer sets `overflow`, and the tail still completes (`TestChatFrameSink_OversizedEventDoesNotBlindEvidence`).

A signer that still puts more than the budget in one signature sets `overflow`, and the latch still drops later windows. The bytes of that signature do not fit in a proof.

- `devshard/transport/chat_gzip.go` — `commit`, `sealChunk`
- `devshard/transport/chat_frame_sign.go` — `NoteEvent`

### I23

**A signed context-length phrase finishes as a normal completion** · Fixed · High · Logic · [↑ Summary](#summary)

`runHandleTimeout` still calls `FinishContextLength` with the chat request and the signed error span. That function publishes a pending receipt first and keeps the Finish out of that diff, so the other hosts grade a `Started` record against the pending Finish. Each host renders the canonical request once. A strike signs `ContextLimitGradeContent`. The gateway keeps the group whose weight is over the vote threshold and whose numbers are a strike, and queues `MsgContextLimit`. The next diff applies the Finish and then `MsgContextLimit`, and the record becomes `Cancelled`.

A legal over-limit refusal, an unknown limit, a near-limit abstain, and a render error sign nothing. The Finish is sent and the record stays `Finished`. A context-length phrase is still refused as `MsgSignedError`.

- `devshard/user/session.go` — `FinishContextLength`
- `devshard/user/context_limit_collect.go` — `queueContextLimitStrike`
- `devshard/host/context_limit.go` — `evaluateContextLimit`
- `devshard/host/challenge_verify.go` — grade signature on a `CONTEXT_LIMIT` strike
- `devshard/cmd/devshardctl/redundancy.go` — `runHandleTimeout`
- `devshard/testenv/scenarios/gateway_challenge_e2e_test.go` — `TestGatewayChallenge_ContextLengthFitsCancels`

### I24

**The gateway never starts an empty-body cancel or a validation check** · Fixed · High · Logic · [↑ Summary](#summary)

`ReviewUnsigned` is the Case 3 start for a body with no content tokens. The other hosts render the prompt. A legal refusal, an unknown limit, a near-limit abstain, and a render error leave the Finish. Any other answer queues `MsgEmptyResponse`, and the record becomes `Cancelled`. A body with tokens does not pay and does not ask hosts to validate. `RequestValidation` does not queue `MsgPayValidation`. Paid validation stays closed until one validator is selected.

An accepted validation ack with an empty cause enqueues the same job the owed sampler builds. Cause `empty_response` does not enqueue. `DecideChallenge` does not run ML. The owed sampler still does not submit `MsgPayValidation`.

The gateway calls `ReviewUnsigned` for an unsigned empty stream, for an unsigned terminal error with no content tokens, and for an unsigned finish whose output and usage differ by ×1.2. A signed stream stays on Case 1.

- `devshard/user/unsigned_review.go` — `ReviewUnsigned`
- `devshard/cmd/devshardctl/redundancy.go` — `reviewUnsignedWinner`, `runHandleTimeout`
- `devshard/host/host.go` — `NoteValidationAck`
- `devshard/transport/server.go` — `ServeVerifyChallenge`
- `devshard/testenv/scenarios/gateway_challenge_e2e_test.go` — `TestGatewayChallenge_UnsignedEmptyCancels`

---

## Medium

### I1

**Cancel span is not bound to this escrow** · Fixed · Medium · Security · [↑ Summary](#summary)

`MsgEmptyChunk`, `MsgSignedCount`, and `MsgFalseEnd` carry `escrow_id`. Apply requires that field, `span.cur`, and a previous frame that has a content hash to name this session’s escrow. A span signed for another escrow is refused (`TestApplyCancelProof_OtherEscrowRefused`). The gateway sets the field from the session when it queues the proof.

### I2

**A signed terminal error is `Failed`, not a miss** · Fixed · Medium · Logic / security · [↑ Summary](#summary)

`applySignedError` calls `failFinishedLocked`. That sets `StatusFailed`, increments `HostStats.Failed`, refunds `ActualCost`, and leaves `Missed` unchanged. `CheckSignedError` accepts every terminal error. Apply of `MsgSignedError` sets `Failed` for those errors except a context-length phrase, which this step refuses so the render check can run. `Failed` is final. A context-length phrase does not reopen an inference already `Failed`.

### I3

**A `CONTEXT_LIMIT` vote still does not re-grade the evidence** · Fixed · Medium · Security · [↑ Summary](#summary)

`MsgContextLimit` carries `rendered` (`len(token_ids)` from `POST /v1/chat/completions/render`), the governance `--max-model-len`, effective `max_tokens`, and the prompt hash, with host signatures over that tuple. Apply checks the signatures, the prompt hash, effective `max_tokens`, and that the numbers are a strike, then sets `Cancelled`. It does not call an MLNode. A bare `MsgChallenge` of kind `CONTEXT_LIMIT` is refused. Hosts who sign one shared false `rendered` still pass, because apply does not render again.

- `devshard/state/machine.go` — `applyContextLimit`
- `devshard/host/render.go` — `RenderClient.CountPrompt`

### I6

**Cancel proofs do not increment `Invalid`** · Fixed · Medium · Logic · [↑ Summary](#summary)

A confirmed `MsgEmptyChunk`, `MsgSignedCount`, or `MsgFalseEnd` sets `StatusCancelled` and increments `HostStats.Cancelled`. `Invalid` and `Missed` stay unchanged. The plan now says the same. `MsgTokenCount` and `MsgContextLimit` use this path too.

### I15

**The three revealed-chunk caps disagree off the default schedule** · Fixed · Medium · Security · [↑ Summary](#summary)

`RevealedChunkCap` is the session Join, clamped the same way the signer clamps it, times 16 KiB. Join 0 is 5. Join above 64 is 64. Capture, `EmptyChunkFault`, and `applyEmptyChunk` all use that cap. `spanChainHolds` keeps the separate ceiling `RevealedChunkCap(MaxChatFrameJoin)`, which is 1 MiB, and that ceiling is the only size check on the hash. A 100 KiB fault chunk on Join 10 is kept and applied. A 40 KiB chunk on Join 2 is dropped before it is queued. Join 80 allows the same 1 MiB the signer already emits.

- `devshard/types/chat_frame_hash.go` — `RevealedChunkCap`
- `devshard/types/config.go` — `ClampedChatFrameJoin`
- `devshard/transport/chat_frame_evidence.go` — `rollSpan`, `revealChunk`
- `devshard/transport/chat_frame_sign.go` — `SetChatFrameJoin`
- `devshard/state/chat_proof.go` — `EmptyChunkFault`, `spanChainHolds`
- `devshard/state/machine.go` — `applyEmptyChunk`
- `devshard/user/session.go` — `QueueEmptyChunk`

### I16

**Violation capture is unbounded and every snapshot rewrites them all** · Fixed · Medium · Security · [↑ Summary](#summary)

The first empty-chunk span, the first signed-count span, and the first false end each cut the stream. The verifier keeps that one proof, emits it once, and drops the open chunk, the window, and every other span body. `parseSSEResponse` returns `ErrProofCut` before classifying the rest of the buffered bytes, and the next frame read does not `Receive`. A chunk that also contains an error object is not added to the violation list; the single error span stays the signed-error proof. `MsgTokenCount` is still decided after the body.

- `devshard/transport/chat_frame_evidence.go` — `addViolation`, `cutForProof`
- `devshard/transport/chat_frame_sign.go` — `Close`, `Write`, `NoteEvent`
- `devshard/transport/client.go` — `parseSSEResponse`
- `devshard/transport/rpc_chat.go` — `chatFrameReader.Read`

### I17

**Signed-count spans and the winner binding do not survive a restart** · Deferred · Medium · Logic · [↑ Summary](#summary)

A restart drops a pending signed-count span, a pending false end, and an empty-chunk span that was not yet in a sent diff. The evidence row keeps the tail and empty-chunk violations. `RestoreEmptyChunks` reads `Live()`. `snapshotRow` can clear `Complete`. `recordChatEvidence` queues from the in-memory snapshot even when the durable write fails.

This stays deferred. A gateway restart reconnects to the stream that is still open and reads the rest of it. Rebuilding the cancel proof from the stored row is not the path. An empty-stream proof lost because the gateway restarted before the diff was sent is accepted; that window is rare.

- `devshard/cmd/devshardctl/challenge_evidence.go` — `snapshotRow`, `RestoreEmptyChunks`
- `devshard/host/challenge_evidence.go` — `ForWinner`, `TailForWinner`
- `devshard/cmd/devshardctl/redundancy.go` — `recordChatEvidence`

### I19

**A context-limit vote cancels the inference, and the gateway reports the same** · Fixed · Medium · Logic · [↑ Summary](#summary)

`RunChallenge` applies a pending Finish before it collects votes, then sends only `MsgChallenge`. `applyChallenge` sets `StatusCancelled` and increments `HostStats.Cancelled`. `Invalid` stays unchanged. When the record is `Cancelled`, `RunChallenge` returns `ChallengeCancelled` (`"cancelled"`), and the gateway metric uses that label. The refund and the unwind of `Cost`, `Finished`, and `Validated` are unchanged.

- `devshard/user/challenge_collect.go` — `ChallengeCancelled`, `RunChallenge`
- `devshard/state/machine.go` — `applyChallenge`, `cancelFromProofLocked`
- `devshard/state/challenge_test.go` — `TestApplyChallenge_AboveThresholdInvalidates`, `TestApplyChallenge_AccountingMatchesRule`

### I20

**A span over the schedule budget is dropped, not struck** · Fixed · Medium · Security · [↑ Summary](#summary)

The byte cap is `SignEvery × 16 KiB + slack`. Join is not in that product: the sink already cuts each chunk at 16 KiB. Capture, queue, apply, and the signed-count and false-end faults all refuse a longer span before `CountTokens`. `MaxSpanEvidenceAbsolute` (2 MiB) only rejects a schedule at admission. A span the queue refuses is not graded by the fault.

- `devshard/types/span_budget.go` — `spanEvidenceBudget`
- `devshard/state/chat_proof.go` — `SignedCountFault`, `FalseEndFault`
- `devshard/transport/chat_frame_evidence.go` — `countSpanProof`

### I22

**SQL prune drops a fresh winner binding because a loser attempt expired** · Fixed · Medium · Logic · [↑ Summary](#summary)

`challenge_evidence.race_id` is written with the row and backfilled from `row_json` when an older database is opened. SQL prune deletes a winner only when the expired evidence row has that winner's race, the same rule as `dropWinnerLocked`. An older attempt of an inference drops its own race. A fresh attempt stored under another race keeps its binding.

- `devshard/host/challenge_evidence.go` — `SQLChallengeEvidenceStore.PruneBefore`, `backfillRaceID`
- `devshard/host/challenge_evidence_test.go` — `TestChallengeEvidenceStore_PruneKeepsFreshRace`

### I25

**The first valid vote spends the validation fee while a challenge can still open** · Deferred · Medium · Logic · [↑ Summary](#summary)

`applyValidation` on `Finished` with `Valid == true` calls `payValidationCleanPassLocked`. That adds the whole `ValidationReserved` to the emitting validator's `Cost` and clears the reserve. Status stays `Finished`. A later `MsgValidation` with `Valid == false` still opens `Challenged`. `payValidationSplitLocked` then sees a zero reserve and pays nothing, so the host who signed valid keeps the fee when the inference is invalidated. Invalidation still refunds `ActualCost`.

The clean-pass credit is the Step 14 ledger. The gap is that `Finished` is still open when the credit runs.

This stays deferred. Production does not submit `MsgPayValidation`. `RequestValidation` returns without queueing it, and a body with tokens does not ask hosts to validate. The payout stays as written until one validator is selected for the check. The fix, when that selection exists, is to record the valid vote and leave `ValidationReserved` set. `resolveChallengeTalliesLocked` already splits a reserve that is still held when the record becomes `Validated` or `Invalidated`. A record that stays `Finished` with `VotesValid > 0` pays that same split at seal, before `releaseUnresolvedValidationLocked`.

- `devshard/state/machine.go` — `applyValidation`
- `devshard/state/pay_validation.go` — `payValidationCleanPassLocked`, `payValidationSplitLocked`, `releaseUnresolvedValidationLocked`

### I26

**An empty-response body is hashed and scanned with no size cap** · Fixed · Medium · Security · [↑ Summary](#summary)

`applyEmptyResponse` and `QueueEmptyResponse` refuse a payload longer than `MaxRequestEvidenceBytes` (1 MiB) before the hash and before `CountTokens`. A body over that cap cannot cancel. A body of that length with no content tokens still cancels when its hash matches the record.

The payload used to be hashed and scanned with no size cap. `evidenceAdmission` already capped a validation response at 1 MiB. `CountTokens` returns when the buffer has no event boundary, so the scan was one pass as long as the payload. A single user-signed diff larger than `DiffPageMaxBytes` (8 MiB) is stored and applied as its own page.

- `devshard/state/machine.go` — `applyEmptyResponse`
- `devshard/state/empty_response.go` — `ResponseHasNoTokens`
- `devshard/user/session.go` — `QueueEmptyResponse`
- `devshard/host/challenge_verify.go` — `MaxRequestEvidenceBytes`
- `devshard/types/span_budget.go` — `MaxRequestEvidenceBytes`

### I27

**A grade or vote list has no length cap before it is copied** · Fixed · Medium · Security · [↑ Summary](#summary)

`weightOfSigsLocked` returns `ErrTooManySignatures` when the list is longer than the group, before it builds the seen map and before it recovers a signature. Timeout votes, error-miss votes, context-limit grades, and the `MsgChallenge` tally check the same bound before they copy the list. A list of the group length still runs the slot, duplicate, and signature checks. Callers keep their own threshold check.

An honest tally is never longer than the group. One address signs once, even when it owns several slots, and the weight is that address's slot count. A longer list is a repeated field on the user-signed diff: the same slot twice, a slot outside the group, or padding. Those entries never added weight. They were copied under the lock and walked until the first unknown slot or repeated address.

- `devshard/state/machine.go` — `weightOfSigsLocked`, `verifyContextLimitSigs`, `applyTimeout`, `applyErrorMiss`
- `devshard/signing/secp256k1.go` — `RecoverAddress`

---

## Low

### I4

**Cached challenge vote ignores the current Finish hash** · Fixed · Low · Security · [↑ Summary](#summary)

The vote store key is the escrow, the inference, the kind, and the Finish response hash. `DecideChallenge` computes that hash before it reads the store. A different Finish hash misses and the host grades and stores a new vote. The collector still checks the signature against the hash it is about to apply.

- `devshard/host/challenge_verify.go` — `DecideChallenge`
- `devshard/host/challenge_vote_store.go` — `Get`, `PutIfAbsent`

### I5

**Chain host stats omit `Cancelled` and `Failed`** · Fixed · Low · Settlement · [↑ Summary](#summary)

`DevshardHostStatsProto` and `DevshardSettlementHostStats` now carry `validated` (7), `finished` (8), `cancelled` (9), and `failed` (10), the same numbers as the devshard hash proto. `ComputeDevshardHostStatsHash` copies them. A session whose extra counters are still zero keeps the previous hash. A non-zero counter changes the chain hash the same way it changes the devshard root. Settlement JSON and the settle transaction encode the same fields.

- `inference-chain/proto/inference/inference/devshard_settlement.proto` — `DevshardHostStatsProto`
- `inference-chain/x/inference/keeper/devshard_settlement.go` — `ComputeDevshardHostStatsHash`
- `devshard/state/hash.go` — `computeHostStatsHash`

The settlement hash uses the gogo marshal. The pulsar API types carry the same four fields ([I21](#i21)).

### I21

**Pulsar host stats omit the counters the hash now includes** · Fixed · Low · Settlement · [↑ Summary](#summary)

The pulsar types for `DevshardHostStatsProto` and `DevshardSettlementHostStats` now carry `validated` (7), `finished` (8), `cancelled` (9), and `failed` (10). An API marshal and unmarshal of those messages keeps the four counters. The gogo settlement hash is unchanged.

- `inference-chain/api/inference/inference/devshard_settlement.pulsar.go` — `DevshardHostStatsProto`
- `inference-chain/api/inference/inference/devshard_escrow.pulsar.go` — `DevshardSettlementHostStats`
- `inference-chain/api/inference/inference/devshard_host_stats_test.go`

### I7

**Both cancel proofs in one diff apply neither** · Fixed · Low · Logic · [↑ Summary](#summary)

A second cancel proof in the same diff is a no-op. The first proof sets `Cancelled` and refunds once. The later proof does not refund again, does not increment `Cancelled` again, and does not fail the diff. A proof in a later diff still finds `Cancelled` final. `TestApplyCancelProof_SecondInOneDiffIsNoop` covers both orders and a second proof that is not itself a strike.

- `devshard/state/machine.go` — `applyCancelProof`, `cancelledEarlierInApplyLocked`
- `devshard/state/cancel_final_test.go` — `TestApplyCancelProof_SecondInOneDiffIsNoop`

### I8

**Usage at ×1.2 starts a vote the checkers cannot confirm** · Fixed · Low · Logic · [↑ Summary](#summary)

A usage-only gap stays a warning. `noteTokenCount` sets `action` to `strike` only when Finish itself is at ×1.2, and only that queues `MsgTokenCount`. `TokenCountFault` still compares Finish with the tail.

`ProcessResponseFinish` reads the Finish output before it releases the session lock: the Finish this response just admitted, otherwise one still pending, otherwise the live record when its status is `Finished`. The check uses that number, so a compose that takes the Finish out of pending cannot skip the comparison.

- `devshard/user/session.go` — `ProcessResponseFinish`, `finishOutputLocked`
- `devshard/cmd/devshardctl/redundancy.go` — `noteTokenCount`, `notedFinishOutput`

### I9

**Signed-count apply scans up to 2 MiB under the write lock** · Fixed · Low · Performance · [↑ Summary](#summary)

A signed-count or false-end span larger than `SpanEvidenceBudget(Join, SignEvery)` is refused before `CountTokens`, both when the gateway queues the proof and when apply regrades it. The fault uses that same cap ([I20](#i20)). `MaxSpanEvidenceAbsolute` only rejects a schedule at admission.

- `devshard/state/machine.go` — `applySignedCount`, `applyFalseEnd`
- `devshard/user/session.go` — `QueueSignedCount`, `QueueFalseEnd`
- `devshard/cmd/devshardctl/redundancy.go` — `queueSignedCount`, `queueFalseEnd`

### I18

**SQL evidence prune full-scans and decodes every row** · Fixed · Low · Performance · [↑ Summary](#summary)

`challenge_evidence` has an indexed `updated_at` column, written with `row_json` on insert and update. `PruneBefore` deletes `WHERE updated_at < ?` and deletes the winner row for that evidence row's race in the same transaction. Opening an older database decodes each row once to fill the column from the stored timestamp. A row with no timestamp is stamped at migration so that open does not prune it.

- `devshard/host/challenge_evidence.go` — `SQLChallengeEvidenceStore.PruneBefore`, `backfillUpdatedAt`

---

## Info

### I10

**Plan text still describes the old outcomes** · Fixed · Info · Docs · [↑ Summary](#summary)

The plan header now says Steps 1–11 are done, matching the status table. The Finish-vs-count decision is `MsgTokenCount` and `Cancelled`, and a usage-only gap is a warning. `signedCountLogSample` says `MsgSignedCount` carries the span. The log writes a prefix of it.

- `devshard/docs/unified-gateway-challenge-plan.md`
- `devshard/cmd/devshardctl/redundancy.go` — `signedCountLogSample`
