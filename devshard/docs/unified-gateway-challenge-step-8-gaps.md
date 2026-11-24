# Step 8 and 8a gaps

Review of the signed-error miss ([Step 8a](./unified-gateway-challenge-plan.md#step-8a-signed-error-miss)) and the empty-chunk proof ([Step 8](./unified-gateway-challenge-plan.md#step-8-case-1-empty-chunk)). Apply accepts a well-formed proof in tests. A span that does not start at the stream hash requires the executor's signature on `prev`. A signed error uses the hashed SSE prefix and the stored envelope, and the Finish hash comes from the pending Finish. One inference keeps one empty-chunk tx and one signed-error tx across a gateway or host restart.

## Summary

| # | Severity | Status | What breaks |
| --- | --- | --- | --- |
| [1](#1-an-omitted-prev-signature-lets-the-gateway-slice-an-honest-tail) | High | Fixed | A finish then `[DONE]` can be cut down to a bare `[DONE]` and invalidated. |
| [2](#2-the-live-signed-error-path-cannot-build-a-proof) | High | Fixed | A real error stream stays on the `MsgErrorMiss` vote. The no-vote miss never starts. |
| [3](#3-duplicate-empty-chunk-txs-roll-the-diff-back) | High | Fixed | Two copies of `MsgEmptyChunk` in one diff fail the second apply, so the invalidation never commits. |
| [4](#4-an-empty-chunk-span-is-unbounded-in-the-log) | High | Fixed | The span between two signatures can be up to 2 MiB and is written into the diff and parsed under the state lock. |
| [5](#5-apply-uses-a-second-classifier) | Medium | Open | Rule 2 on the gateway is stream-wide. Apply is span-local. A later `[DONE]`-only span is a strike apply would accept and the gateway never queues. |
| [6](#6-an-error-anywhere-in-the-span-cancels-rule-1) | Medium | Open | One error object next to an empty `data:` event makes the span `NONE`. |
| [7](#7-the-empty-chunk-tx-is-parked-not-sent) | Medium | Open | The proof waits for some later compose, and only if the evidence store is open. |
| [8](#8-the-gateway-tests-do-not-run-the-gateway) | Medium | Open | `TestGateway_*` call helpers in the state package. The live bugs above stay green. |
| [9](#9-only-one-context-window-phrase-is-refused) | Low | Open | `context length exceeded` is still a signed-error miss. |
| [10](#10-a-stream-with-no-frame-does-not-warn) | Low | Open | The no-frame path returns no tx and logs nothing. |

## 1. An omitted prev signature lets the gateway slice an honest tail

[↑ Summary](#summary)

**Severity:** High. **Status:** Fixed. `requirePrevSignature` refuses a span whose midstate is not the stream hash unless `prev.sig` recovers to the executor. A cut the executor signed at both ends still strikes.

`EmptyChunkFault` used to verify `prev` only when `prev.sig` was non-empty. A prev that carries a content hash and no signature still satisfies `spanChainHolds`: the midstate digest must equal that hash, and hashing `span_bytes` must reach `cur`. The executor's signature on `cur` was the only signature required.

**Data flow.** An honest empty completion is one tail: `finish_reason`, then `data: [DONE]`, one signature over the whole prefix. The gateway has those bytes. It marshals the SHA-256 state from just before `[DONE]`, sets `prev.content_hash` to that digest, leaves `prev.sig` empty, and sets `span_bytes` to `data: [DONE]\n\n` alone. `cur` is the executor's real signature. The chain holds. The span has no finish and no content, so Rule 2 is a strike. Apply invalidates the inference and refunds it. The full tail would have been `NONE`.

**Fix.** A span that does not start at the stream hash must carry a `prev` signature, and that signature must recover to the executor. Stream start stays the case with no prev, where the midstate digest equals `chatStreamHash(escrow, inference, prompt)`.

## 2. The live signed-error path cannot build a proof

[↑ Summary](#summary)

**Severity:** High. **Status:** Fixed. `event` is the raw SSE prefix the frame covers. `response` is the stored envelope. `sha256(response)` must match the pending Finish `ResponseHash` or `ServedHash`, and the envelope's events must be the payload lines of that prefix. The verifier keeps the prefix while it fits in 16 KiB.

`CheckSignedError` required one buffer to do two jobs. Writing it onto `chatStreamHash` had to equal the frame's `content_hash`, and `sha256` of the same bytes had to equal Finish `ResponseHash` or `ServedHash`. `IsTerminalErrorResponse` also had to accept that buffer.

The gateway does not have such a buffer. `signedErrorMessage` passes the error-miss payload, which is the JSON envelope `{"events":[...]}` built from `errorStreamLines`, and the tail `ChatFrameEvidence`. The tail hash is the running hash of the raw SSE bytes. The envelope is a different encoding, so the stream-hash check fails.

The same call reads the live record. A signed error is decided while the inference is still `Started`, so `ResponseHash` and `ServedHash` are empty. `sha256` of the event cannot match either. `SignedErrorMessage` returns nil, and `runHandleTimeout` keeps today's `HandleErrorMiss` vote.

**Fix.** Read the hash from the pending Finish, the same way `VerifyErrorMiss` does. Keep two byte strings: the raw SSE prefix the frame covers, and the stored envelope whose `sha256` is `ResponseHash` or `ServedHash`. Require the envelope's events to be that prefix, and run `IsTerminalErrorResponse` on the envelope.

## 3. Duplicate empty-chunk txs roll the diff back

[↑ Summary](#summary)

**Severity:** High. **Status:** Fixed. `empty_chunk:<inference id>` and `signed_error:<inference id>` dedup both the pending queue and extras. A committed key is reseeded after a gateway restart. An uncommitted empty-chunk span is queued once from the reopened evidence store. A second apply leaves the record `Invalidated` or `TimedOut`.

`devshardTxKey` had no case for `MsgEmptyChunk` or `MsgSignedError`, so the key was empty and `addPendingTx` did not dedup. `recordChatEvidence` calls `queueEmptyChunk` on every snapshot. A violation forces an evidence write, and Close writes again. Each write appended another `MsgEmptyChunk` for the same inference.

**Data flow.** The next compose contains two copies. The first apply sets `Invalidated`. The second sees that status and returns an error. The diff rolls back, so the invalidation never commits.

**Fix.** Key the pending tx by `empty_chunk:<inference id>` and `signed_error:<inference id>`. A second snapshot does not append another tx. A signed-error extra with the same key is dropped. `QueueEmptyChunk` also refuses a record that is no longer `Started` or `Finished`, and a key already in the journal. Gateway recovery reseeds those keys from the diff journal. A proof that never reached a diff is queued once from the evidence store after the store is reopened. A second apply on a host that already committed the proof is refused and leaves `Invalidated` or `TimedOut` as it was.

## 4. An empty-chunk span is unbounded in the log

[↑ Summary](#summary)

**Severity:** High. **Status:** Fixed. A signature covers a chain of per-chunk hashes. `MsgEmptyChunk` opens one chunk and carries the others as 32-byte hashes. Apply rejects a revealed chunk larger than `Join` × 16 KiB.

Rule 1's event cap is 16 KiB. The signature used to be a running hash of the raw span, so the proof had to carry every byte between two signatures. That span is bounded by the evidence budget, up to `MaxSpanEvidenceAbsolute` (2 MiB). Apply had no size check. Every replica JSON-decoded those bytes inside `classifyProofEvent` while holding the state lock.

**Fix.** The executor signs `ChatFrameCombine` of the previous content hash and each chunk hash since that signature. The empty-chunk proof opens the one chunk that contains the fault. Apply recomputes that chunk's SHA-256, checks it against `chunk_hashes[revealed_index]`, and checks the combine against `cur.content_hash`. A revealed chunk larger than the schedule's `Join` × 16 KiB is an error, not a strike. Signed-count spans stay on the vote.

## 5. Apply uses a second classifier

[↑ Summary](#summary)

**Severity:** Medium. **Status:** Open.

The plan says to reuse `scanSSE` / `NoteEvent`. Apply classifies with `classifyProofEvent` in `state/chat_proof.go`, a second copy of the SSE rules. The two already disagree on Rule 2.

`NoteEvent` sets `empty_chunk` for `[DONE]` only when `spanContent == 0` and the stream has not yet seen `sawFinishReason` or `sawError`. Those two flags last for the whole stream. Apply's Rule 2 looks only at the span: zero content, `[DONE]`, no finish and no error inside those bytes.

**Data flow.** `finish_reason` is signed in one span. `[DONE]` is signed in the next, with no content. The gateway does not flag the second span, so it never queues `MsgEmptyChunk`. Apply would strike that span. A later edit to `foldSSELine` does not move the apply copy.

**Fix.** Call the transport classifier from the proof, or move one classifier into a package both sides import. Rule 2 on the gateway must use the same span-local finish check apply uses.

## 6. An error anywhere in the span cancels Rule 1

[↑ Summary](#summary)

**Severity:** Medium. **Status:** Open.

`classifyEmptySpan` returns `NONE` as soon as any event in the span is an error, before it counts Rule 1. A sub-cap empty `data:` event that shares a signature with an error object is not an empty-chunk strike.

Step 8a is supposed to miss that stream. [Gap 2](#2-the-live-signed-error-path-cannot-build-a-proof) means the miss does not start either, so the empty event is not punished and the error is not missed by the no-vote path.

**Fix.** Keep Rule 1 independent of a later error. An error stream that is not a Step 8a miss can still invalidate on the empty event. A stream that is a signed-error miss should take that path and not also invalidate.

## 7. The empty-chunk tx is parked, not sent

[↑ Summary](#summary)

**Severity:** Medium. **Status:** Open.

`QueueEmptyChunk` withholds Finish and appends the tx to pending. Nothing calls `SendPendingDiff`. The proof waits for a later heartbeat or another compose. A quiet gateway can seal the inference first, and a sealed record refuses the apply.

`recordChatEvidence` also returns before `queueEmptyChunk` when `e.evidence` is nil. A gateway with no evidence store never queues the proof, even though the snapshot already holds the span.

**Fix.** After a strike span is accepted, send the diff that contains `MsgEmptyChunk`, the same way `HandleErrorMiss` sends. Queue from the snapshot even when the durable store is closed.

## 8. The gateway tests do not run the gateway

[↑ Summary](#summary)

**Severity:** Medium. **Status:** Open.

`TestGateway_SignedErrorDiffHasNoChallenge`, `TestGateway_EmptyChunkProofInDiff`, `TestGateway_SpilledIgnorable_NoEmptyChunk`, `TestGateway_DoneWithoutFinish_NoEmptyChunk`, and `TestGateway_NoFrameEmptyStream_NoStrike` live in `state/gateway_proof_test.go`. They call `terminalErrorPlan` and `emptyChunkPlan`, which are test helpers next to apply. They do not call `signedErrorMessage`, `queueEmptyChunk`, or `runHandleTimeout`.

`TestApplySignedError_FinishSortsFirst` applies two diffs in order. It does not compose through `txPriority`. `TestApplySignedError_OversizeKeepsTheVote` refuses an over-cap message that was already built; it does not show the gateway leaving that event out of the diff. `TestGateway_NoFrameEmptyStream_NoStrike` does not look for a WARN.

**Fix.** Drive the redundancy helpers with a tail frame, an error envelope, and a violation snapshot. Assert the pending diff, that `RunChallenge` and `HandleErrorMiss` are not called for a real signed error, and that a second snapshot does not append a second `MsgEmptyChunk`.

## 9. Only one context-window phrase is refused

[↑ Summary](#summary)

**Severity:** Low. **Status:** Open.

Apply rejects a terminal error whose message contains `maximum context length is `. That is the vLLM sentence. A body whose message is `context length exceeded` passes `IsTerminalErrorResponse` and is a miss. Step 12 is supposed to own context-window errors.

**Fix.** Share the gateway's context-length predicate, including the short `context length exceeded` form, and refuse those messages in `CheckSignedError`.

## 10. A stream with no frame does not warn

[↑ Summary](#summary)

**Severity:** Low. **Status:** Open.

The plan logs a no-frame empty stream at WARN when signing was expected, and leaves it off the structural path. `emptyChunkPlan(nil)` returns no tx. The gateway has no new log or metric on that path. The named test only checks that the helper returns nil.

**Fix.** When the attempt ends with no verified frame and signing was on, log WARN and increment a counter. Do not queue a proof.
