# Proposal: signed Chat frames and empty-stream handling

**Status:** [#2425](https://github.com/gonka-ai/gonka/pull/2425) proposes the signed Chat frame format and its new-gateway integration for `devshard/v7`.
**Issues:** #1808 (per-chunk stream signatures), #1841 (stream chunk signatures and empty stream detection), milestone Devshard v7
**Base:** `devshard/v7`

## Where each piece is

| Piece | PR | State |
|---|---|---|
| Chat gzip at level 2 | #2095 | merged into `devshard/v7` |
| New gateway executable | #2166 | merged into `devshard/v7` |
| Signed Chat frames, shared RPC verification and gateway reporting | [#2425](https://github.com/gonka-ai/gonka/pull/2425) | open on `devshard/v7`, incorporates the work from #2102 and #2317 |
| Escrow parameters for chunk size and signature frequency | [#2424](https://github.com/gonka-ai/gonka/pull/2424) | companion PR against `devshard/v7-inference-chain` |
| `EMPTY_STREAM` challenge reason (vitaly-andr) | #2088 | open; its gateway integration still targets `cmd/devshardctl` |
| Verdict-gated empty-stream strike | #2137 | legacy gateway implementation on #2088. Whether the new gateway needs a port is open. |

## Summary

Item 3 was "sign stream chunks and detect empty streams". Three decisions came out of the review on this PR.

1. **An empty body proves nothing on its own.** After #1972 dropped the always-on `min_tokens = 64` floor, an honest engine returns a complete empty stream in several ways the client controls. An empty stream is not a `MsgErrorMiss`. That revision is **withdrawn**.
2. **#2088 detects empty streams.** Its voters judge the stored body by its generated positions, not its text. The proposed gateway-local strike waits for that verdict (#2137); this is not implemented in the merged new gateway.
3. **The executor signs prefixes of the peer RPC stream.** In #2425, a signature covers timestamped chunk hashes and a cumulative count of content events. The new gateway verifies the signatures as it reads the stream.

## Background: what was signed before

```
client ◄── SSE ── gateway(cmd/gateway) ◄── Chat frames ── executor ◄── MLNode(vLLM)
```

The executor signed the receipt (`MsgConfirmStart.ExecutorSig`) and the Finish. Nothing in between was signed. Payment comes from the Finish's `InputTokens`/`OutputTokens` alone, capped at the reservation, and only a sampled GPU replay (`state.ShouldValidate`) compares them with the body.

Before signed Chat frames, the gateway's binding covers the whole stream. After the stream ends, it hashes what it received and compares that with the Finish's `ServedHash` (`user/served_binding.go`). A cut stream leaves the gateway holding an unsigned prefix.

## Empty streams

### Why an empty stream is not a miss

The withdrawn revision relied on `min_tokens = 64`. These three facts break it:

- **The floor is gone.** #1972 keeps only a caller's `min_tokens`, and drops even that under a grammar (`EnforceTokenBudget`, `GrammarConstrained` in `common/completionapi/request.go`). `stop_token_ids` survive a vocabulary check. An honest engine returns an empty complete stream whenever EOS, or a requested stop token, comes first.
- **A `stop` match at offset 0 empties the text.** vLLM holds back `max(len(stop)) - 1` characters from each delta. A `logit_bias` that forces a repeated token, together with a long `stop` string built from it, streams `""` deltas and ends with `finish_reason: "stop"` and a non-zero `completion_tokens` (cyberdelamain's trace on this PR).
- **A caller's `min_tokens` doesn't close it either.** A forced lone-byte token leaves the decoded text ending in U+FFFD, which the incremental detokenizer never emits. An honest `</think>` followed by EOS streams nothing on a reasoning model.

A carve-out keyed on any one request field covers one route and misses the others:

| Key | Why it fails |
|---|---|
| `stop_reason` | The host reports it, so a host that sent nothing can copy a `stop` entry into it. |
| Exempt requests with `stop` | EOS, `stop_token_ids`, a grammar or the thinking knobs need no `stop`. |
| Exempt only long `stop` entries | Needs a per-tokenizer lower bound on characters per token. The split-UTF-8 case puts it near 16. |

What a host can still lie about is the number of tokens it claims. That is #2000's count dispute.

### `EMPTY_STREAM` in #2088

This section describes the pending challenge protocol, not a capability already merged into the new gateway.

The gateway starts a challenge with the inference id and a reason. Every voter fetches the request and the stored body from the executor and checks them against the signed Finish. A voter votes `EMPTY_STREAM` only when the stored body matches the Finish and has **no generated positions** (`logprobs.content` entries). No text is not enough (`host/challenge.go`). A body with tokens and no text gets `NONE`. That covers all three honest cases above, each of which keeps one stored position per generated token. The executor forces `logprobs` and `return_token_ids` on every request, and the logprob compression drops fields of each entry but never the entry itself. The model `isModelBurnEmpty` names is the one exception: its documented outcome is no positions with completion tokens claimed, so the voter votes `NONE` there too.

This branch adds nothing to the vote.

### The gateway-local strike (#2137)

The legacy gateway's `recordSample` applied an empty-stream strike through `ObserveEmptyStreamForModelWithStats`. Three strikes put the participant into a 30-minute shadow quarantine. #2137 implements a verdict-gated strike in `cmd/devshardctl/empty_stream_strike.go`. Whether this behavior needs a port to `cmd/gateway` is [open on #2425](https://github.com/gonka-ai/gonka/pull/2425#issuecomment-7621896725).

At #2137 head `799e0524b`, the strike is held only when the received stream binds an applied Finish or a queued Finish the session can actually apply. Only a no-fault verdict for that same Finish clears it. A verdict for another Finish, a fault or an unsuccessful check retains the strike. Cut or unbound streams and sessions without challenge support retain the immediate path.

The pending implementation handles both arrival orders, including an early `STREAM_UNBOUND` result, and honors outcomes already owned by finalizers during shutdown. Expiry follows the protocol's vote-collection deadline plus one hour of fallback grace. The early-verdict loss and fixed one-hour lifetime described in an earlier revision are therefore not current limitations of #2137. Its shared SSE receipt-field fix is transport support and must stay separate from a gateway-only migration.

The merged gateway already classifies empty answers, narrows participant windows and gates crowning (`cmd/gateway/engine/outcome.go`, `cmd/gateway/engine/crown_strikes.go`). That policy is not the legacy three-strike quarantine and is not yet conditioned on #2088's challenge verdict. This proposal does not claim those mechanisms are equivalent.

### Production shape

Historical observations from a legacy production gateway's `empty_stream` log stage over one day, as shares only; these are not measurements of the new gateway:

| Shape | Share of empty streams |
|---|---|
| Receipt only, no body after it | about 98.5% |
| A body followed the receipt | about 1.5% |

- **Receipt only.** No Finish, so the timeout path decides (#1823). In the new gateway, receipt and first-token deadlines, the streaming backstop and timeout votes are distinct from the inter-chunk stall; a stream with no first event has no stall anchor. No Finish-bound challenge can decide it.
- **A body followed.** The nonce finished and the host was paid. This is the shape `EMPTY_STREAM` and #2137 address. It has two sub-shapes the logs can't explain yet. Most are 1–3 chunks with no content the gateway recognises and `usage_tokens = 0`. A handful are GLM-5.3-Flash streams of thousands of chunks with `usage_tokens` in the thousands. That second shape is why reading positions instead of text matters.

## Signed Chat frames in #2425

The executor signs the escrow ID, inference ID, content hash and cumulative content-token count. Each chunk hash covers its uncompressed bytes and closing timestamp. The content hash combines the ordered chunk hashes with the previous signed hash. The first group starts from a seed bound to the escrow, inference and prompt. The peer RPC frame carries the 64-byte signature outside gzip. Its `stream_bytes` field tells the reader where the chunk ends in the inflated stream. [Wire format and hash construction](https://github.com/gonka-ai/gonka/blob/906419a5f30d79f7e4c0fc3ad77958850bf9c7f1/devshard/types/chat_frame_hash.go)

### What one opened chunk proves

A verifier can recompute one chunk's hash from its bytes and timestamp, supply the other chunks as ordered 32-byte hashes, reconstruct the signed prefix hash and verify the executor's signature. Here a content token means a completed SSE event that the transport counts as content. The executor's billed output-token count in the Finish is a separate quantity.

| Evidence available | What the verifier can establish |
|---|---|
| The signed count is 0 and the opened chunk contains a content event. | That event alone contradicts the signed count for the prefix. |
| The signed count is 2 and the opened chunk contains one content event. | The remaining hashes authenticate the hidden chunks but reveal no event counts. The opening verified both when the full stream contained 2 events and when it contained 3. Distinguishing those cases requires more evidence. |
| A signed receipt has count 0. | Both a normal response and an empty response started with this receipt. When only `[DONE]` followed the receipt, the sink emitted no further signature. |
| The opened, signed tail contains `finish_reason` and `[DONE]`, with count 0. | The executor signed a count of 0 at termination. This establishes its terminal claim. Independently recounting any hidden chunks or deciding a billing dispute requires additional evidence. |

The local checks used complete SSE events and opened one chunk at a time. The full-stream recount served as an independent check of the hidden-event examples. All six cases passed on `f23edceb` and again on `906419a5`. [Original test results on #2425](https://github.com/gonka-ai/gonka/pull/2425#issuecomment-7621896725)

### Schedule and gateway verification

The gateway in #2425 takes `Join` and `SignEvery` from the session. The defaults are 5 content events per joined chunk and a signature every 13 chunks. The receipt is flushed with a signature, the first content chunk leaves separately, and the sink signs the remaining tail. The companion chain change freezes the schedule on escrow creation. [#2424](https://github.com/gonka-ai/gonka/pull/2424)

The shared RPC reader hashes the inflated chunks and recounts the content events it actually sees. The gateway records signature failures, count mismatches and `[DONE]` without a finish reason. It accepts unsigned hosts. After the first content event, it measures content-token throughput to account for chunks containing multiple events. A warning on this path does not apply a challenge verdict or an empty-stream strike. [Gateway and transport changes in #2425](https://github.com/gonka-ai/gonka/pull/2425)

During the read, the verifier narrows the candidate public keys recovered from the compact signatures. On close it checks the remaining key against the executor’s authorized cold or warm key. [Verifier and authorization checks](https://github.com/gonka-ai/gonka/blob/906419a5f30d79f7e4c0fc3ad77958850bf9c7f1/devshard/transport/chat_frame_sign.go)

### Historical comparison with #1917

#1917 changes only the deprecated gateway. Its cancellation algorithm is not a drop-in port: the new gateway separates deadline observations, escalation, concurrent-attempt limits and cancellation. The behavior comparison is against merged `devshard/v7` commit `b8eb22696` and legacy #1917 head `38214e068`.

| Legacy #1917 concern | Gateway behavior at `b8eb22696` |
|---|---|
| A role-only first event must wake and arm the timer | The first event emits `AttemptFirstToken`; the coordinator records the anchor and replans its timer. `TestARoleChunkFollowedBySilenceFallsBackOnTheStall` covers fallback. |
| Role/empty/error drips must not keep moving the deadline | Only `facts.Content` emits later `AttemptChunk` events. Role, error and terminator-only traffic do not refresh that anchor; reasoning and tool-call content do. |
| `[DONE]` without an answer must not disarm fallback | `[DONE]` does not clear the coordinator's stall deadline. A contentless attempt can still trigger a rescue when the attempt budget permits. |
| A successful answer waiting after `[DONE]` must survive the stall window | Stall marks the attempt but does not cancel it. A successful Finish after the window can still complete the winner; the hard backstop remains armed. |
| Disabled cancellation / expired log deadlines must not spin | The new public `engine_inter_chunk_stall_ms` requires a positive value; internally a zero policy arms no stall. There is no separate legacy log deadline, and a marked stall is not re-armed. |
| A failure arriving as the last attempt ends must still permit retry | Attempt completion is applied by the coordinator before it plans the next deadline. `TestRunRaceEscalatesAfterItsLastAttemptFailed` verifies the replacement. |
| A slow downstream write must not become a failed executor | Stall alone does not cancel the winner. The stream records silence after writes/flushes return; `TestAClientHoldingAWriteIsNotBookedAsTheWinningHostsSlowChunk` covers successful completion and excludes client wait from the longest-gap observation. |
| A stalled attempt must release capacity for a later host | **Not equivalent.** Stalled attempts stay live. The default two-live-attempt budget can prevent a healthy third host from being tried when the first two remain open. A total started-attempt cap of three does not free either occupied slot. |

At the audited revision, two role-only hosts could occupy both live slots until the streaming backstop ended the race. The subsequently merged #2367 changed attempt accounting so a silent host can release budget for another attempt. The table records the earlier comparison. [#2367](https://github.com/gonka-ai/gonka/pull/2367)

The comparison was checked with the engine/config race suites and local virtual-clock cases for repeated role/error/terminator events, DONE-tail completion, the winner's stall-versus-backstop boundary, zero policy and the occupied-budget case. The error-drip and winner-deadline checks fail when the corresponding behavior is deliberately reversed. See [the gateway race design](../../cmd/gateway/docs/race.md) and `engine/deadline.go`, `engine/attempt.go`, `engine/report.go` for the implementation boundaries.

### Compatibility

- An old host ignores `chat_frames` and sends unsigned per-event frames.
- An old gateway ignores `sig` and `stream_bytes`, which are unknown protobuf fields. It can still read a joined frame, because frames are opaque slices of one gzip stream.
- Unsigned streams retain gzip coalescing. The signed path groups content events according to the session schedule.
- Only the peer RPC Chat path is signed. The HTTP inference path writes plain SSE with no frame, so it has nowhere to carry a signature and stays unsigned.

## Size and cost

### Why gzip level 2 (#2095)

An earlier revision of this proposal put the per-token cost on the sync flush itself. That was wrong. `gzip.BestSpeed` resets its window on every `Flush`, so each token can only match within its own frame and pays again for the repeated `id`, `object`, `created` and `model`. Level 2 is the lowest level that keeps the 32 KiB window across a sync flush. `Flush` still ends the block, so the gateway can read each frame immediately. A K's measurement on a real `QwQ-32B` completion (100 content tokens, 104 SSE events):

| Writer | Flush | Bytes/token |
|---|---|---|
| BestSpeed (production before #2095) | every event | 58.1 |
| Level 2 | every event | 17.0 |
| Level 2 | every 5 events | 10.0 |
| Level 2 | at the end | 7.0 |

The open level-2 writer takes less heap than BestSpeed (about 794 KiB against 1,176 KiB per open Chat).

### Historical measurements from #2102

Historical protocol measurement on the same completion, level 2; this is not a new gateway throughput benchmark. The bytes are the marshalled `ChatFrame` messages, so each signature costs its 64 bytes plus the field tags and the `stream_bytes` varint.

| Schedule | Frames | Signed | Bytes/token |
|---|---|---|---|
| unsigned, one frame per event (old host on #2095) | 105 | 0 | 18.8 |
| **signed, joined every 5 (default)** | 24 | 23 | **26.2** |
| signed, joined every 10 | 14 | 13 | 18.2 |
| signed, separate, every 5 | 105 | 23 | 34.7 |
| signed, separate, every 64 | 105 | 4 | 21.5 |

The production stream before #2095 was 56.4 bytes/token on this answer. With signing and level 2 together it is 26.2. Executor CPU for the whole answer, gzip and signing included, is about 0.5 ms. On the gateway, a 64-byte signature costs at most two recoveries (about 32 µs) until the key is known, and about 12 µs per verification after that.

The historical `make citest-peerrpc-chat` run reported 9 signed frames out of 10, with no signature warning. The earlier #2317 gateway tests used the schedule from #2102: `TestE2E_GatewayVerifiesSignedChatFrames` exercises real peer-RPC hosts in joined and separate modes, with streaming and buffered requests. Each response must produce a signed observation from a newer nonce in the same escrow, and no `chat_frame_signature_invalid` warning. The old frame-count measurement is not asserted as a property of the new gateway.

## Out of scope

- **Dynamic chunk sizing.** #2425 measures throughput with the configured join size. Adapting that size to the measured rate is separate work.
- **Challenge adjudication.** #2425 provides frame evidence. Whether a challenge warrants a strike or changes payment depends on the challenge protocol and its verdict.
- **Receipt then silence (#1823).** Without a Finish, receipt and first-token deadlines, the streaming backstop and timeout votes govern recovery.
- **Changing `MsgFinishInference`.** Binding the final stream hash in the Finish would be a state-root change. Nothing here needs it.
- **Gateway-side tokenization.** Per A K, the count stays on the MLNode, and the recount belongs to #2000's CPU voters.

## Open questions

1. **Verdict-gated strikes in the new gateway.** Does the unified challenge work cover the local strike in #2137, or should it be ported? [Discussion on #2425](https://github.com/gonka-ai/gonka/pull/2425#issuecomment-7621896725)
2. **The two production shapes** with a body but no recognised content. Do the GLM bodies carry positions? If they do, #2137 stops striking them once #2088 votes `NONE`.
3. **The HTTP inference path.** It stays unsigned. Is that acceptable for v7, or should a gateway that wants signatures always use peer RPC?
