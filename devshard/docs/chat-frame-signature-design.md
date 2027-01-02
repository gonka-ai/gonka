# Chat frame signatures and chunking

**Status:** design. Sparse signing is implemented on `devshard/v7`.

Gzip `ChatFrame`s are **transport only** (`Join`, 16 KiB spill, coalesce). Attestation binds **finished SSE events**, not gzip frame cuts. Each finished event is hashed; each signature chains those event hashes from the previous signature (or the stream seed) and binds a cumulative content-token count for that prefix. A later dispute opens one finished event plus sibling event hashes — not a spilled mid-event frame — so honest spills cannot false-strike.

## Chunks (transport)

One vLLM event is one token: a `data:` line ended by a blank line (`\n\n` or `\r\n\r\n`). A role-only delta, an empty delta, and **empty `tool_calls`** (`[]`, `[null]`, `[{}]`) are not tokens: they stay on the wire so the gateway's received hash matches the executor's served hash, but they do not open a chunk, do not fill one, and do not add to the token count (`c_i = 0`). A hybrid JSON object with both `"error"` and `choices` content is an error event (`c_i = 0`), not an answer, including `"error":0` and `"object":"Error"`. A `data:` line that is not a decodable JSON object is not a content token (`c_i = 0`). It is hashed into the event chain, so it cannot drop out of a signature, and it does not advance `Join` or `SignEvery`. **Normative classifier:** [sse-event-token-classification.md](./sse-event-token-classification.md) / `internal/sseclass` — every honest node uses the same `c_i` grammar. A newline-free line the sink drops past 1,064,960 bytes is classified from a reduced copy; no current writer produces that line ([Newline-free line past the scan cap](./sse-event-token-classification.md#newline-free-line-past-the-scan-cap)).

A wire chunk is sent only once the next content token has already arrived. That next token is not part of the chunk. It opens the following one.

- The first chunk is the first content token. It is sent when the second content token arrives. It does not wait to fill a group. Time to the first byte on the wire is time to the second token.
- Each later chunk gathers `Join` content tokens (default 5) and is sent when the content token after that group arrives, **or after 15 seconds** if the group is still short. A fast host still flushes as soon as `Join` fills. A slower host must not sit silent for the whole `Join`: stall detection is 10 tok/min on a 60s sliding window, and `SlowOutput` trips after 30s sustained under-floor or the 3rd under-floor strike; hold time `(Join − 1) / rate` at `Join` 32–64 exceeds that window even for an honest host near the floor. The 15s flush delivers tokens already produced so the gateway measures production rate, not buffer delay. A host that is actually under 10 tok/min still looks under-floor.
- `[DONE]` is not a content token and does not open a chunk. It is written onto the chunk already held, and that chunk is sent immediately, even when it has fewer than `Join` tokens. One content token followed by `[DONE]` is one chunk. `[DONE]` with nothing held is not sent.
- An error event closes and signs the held chunk the same way `[DONE]` does.

`Join` holds tokens, so it is capped at 64. The cap stays 64. Post-content stall is content-token throughput, not silence between frames; Join does not widen `engine_inter_chunk_stall_ms`. There is no 280s long-response exemption; Finish-await holds samples for completed `Won` and `Lost` until Finish or the execution vote; a tripped under-floor signal cancels a departed crowned winner’s drain early (`DecodeStalled`) while a completed `TerminalWon` stays Success.

Mid-event spills at 16 KiB (and 1 MiB folded lines) emit **unsigned** transport frames with empty `event_token_counts`. The unfinished event is hashed once when its blank line arrives. A complete line is classified from its full bytes and then dropped. A newline-free line past 1,064,960 bytes is classified from `StreamLine`'s reduced copy, which can disagree with the full line; no current writer reaches it ([Newline-free line past the scan cap](./sse-event-token-classification.md#newline-free-line-past-the-scan-cap)).

## How it is signed now

`SignEvery` counts **content tokens**, not chunks or gzip frames. Default **61**: a signature fires once content tokens since the last signature reach 61 (and always on the tail / `FlushNow`). Floor **11**, cap **4096**. Eleven is the smallest window that stays inside the verifier's cadence: after the first four signatures, each further signature needs 512 uncompressed bytes, and the shortest content event is 47 bytes (`11 × 47 = 517`). A schedule below 11 is raised to 11. Zero still means 61. The default preserves the earlier “~65 tokens” cadence (old: ~13 chunks × Join 5 with a 1-token first chunk ≈ 61 tokens).

On the wire, every `ChatFrame` carries gzip `chunk`, an unsigned `stream_bytes` cursor, and `timestamp_unix_ms`. Frames between signatures leave `sig` empty and omit cumulative claims. The next signature still covers every finished event through the hash chain. `timestamp_unix_ms` on a signed frame is transport close time for that gzip member; event digests do not bind the transport timestamp.

Per finished SSE event (local; the 32-byte digest is not a `ChatFrame` field):

```text
h_i = ChatFrameEventHash(event_bytes)   // domain-tagged SHA-256; event through terminating blank line
c_i = 1 if content token, else 0
```

`ChatFrameEventHash`: length-prefixed domain `"devshard.chatframe.event.v1"` then the raw event bytes. The event is the whole remainder of the preimage, so it has no length prefix of its own, and the signer hashes it as the bytes arrive. This is **not** raw `SHA-256(event)`.

Every finished event is hashed (content, role-only, protocol, finish, error, `[DONE]`) so non-content wire bytes stay bound after spills. `sum(c) == window` for the signed window.

At each signature, chain from the previous signed content hash (or the stream seed: domain, escrow, inference, prompt hash):

```text
content_hash        = ChatFrameCombine(prev_content_hash, h_a, h_b, …)  // every finished event since the last signature
token_count         = cumulative content tokens in that same prefix
event_token_counts  = (c_1, …, c_k)  // per-event 0|1 claims since prev; sum(c) == window
```

`ChatFrameCombine`: length-prefixed domain `"devshard.chatframe.combine.v1"`, then `len‖prev`, then each `len‖h_i`. `prev` and each `h_i` are 32-byte digests. `ChatFrameSeed` keeps `"devshard.chatframe.v1"` unchanged. Domains keep seed / event / combine preimages distinct (closes Seed↔Combine byte collisions).

The signed bytes are the domain string followed by the protobuf message.

```text
"devshard.chatframe.v1" || protobuf(ChatFrameSignatureContent{
    escrow_id,
    inference_id,        // inference nonce, not the diff nonce
    content_hash,        // chain of per-event hashes since the previous signature
    token_count,         // cumulative content tokens in that prefix
    event_token_counts   // per-event 0|1 since the previous signature
})
```

The content token held back to open the next wire chunk is not counted for Join until its event is finished; attestation hashes it when the event finishes. `stream_bytes` stays on the frame as an unsigned cursor for gzip/chunking only; it does not close event digests. Live verify still requires the cursor to cover the signed event prefix and not reach the end of a later finished event.

The signature itself is 64 bytes, `R` then `S`. Steady state: SHA per finished event, one secp256k1 sig every `SignEvery` content tokens — not 32 bytes of hash on the wire per event.

`token_count` and `event_token_counts` are also cleartext fields on the signed frame. The verifier copies them into the preimage. Changing them without re-signing fails verification. The gateway does not recount the SSE in order to *accept* or *reject* the client response; the signature freezes the executor's claim. Live recount is for observability and for **starting challenges** (below) — not for unilateral slashing.

### Live recount vs decentralized challenge (why the gateway only logs)

This is a decentralized protocol. One gateway is an asymmetric observer of one stream: it can see a `TokenCountMismatch` (or a bad signature) against the bytes it received, but it must **not** decide on its own that the executor is guilty for the rest of the network. Other participants did not see that stream; they only accept what can be **proven** from signed artifacts plus opened preimage.

So the shipped live path intentionally:

1. **Accepts the wire and serves the client** even when counts disagree with the signature (a bad claim does not rewrite the answer).
2. **Counts and logs / classifies locally** (`TokenCountMismatch`, bad `sig`, incomplete coverage) so operators and challenge tooling can act — without treating the gateway’s observation as network-final guilt.
3. **Does not slash from the log line alone.** Settlement fault is a **challenge** other participants can re-verify from signed artifacts (+ opened preimage where needed).

| Live observation | Today | Decentralized strike |
| --- | --- | --- |
| Count lie (`TokenCountMismatch`) | log | count-open evidence |
| Malformed signed cleartext | warn `chat_frame_evidence_invalid` | residual: [attestation challenge residual § A](./chat-frame-attestation-challenge-residuals.md) |
| Incomplete coverage (signed early window, answer left unsigned) | **local classify** (`ChatFrameCheck.Invalid`, warn `chat_frame_signature_invalid`; still serve) | residual: [attestation challenge residual § B](./chat-frame-attestation-challenge-residuals.md) |

Incomplete coverage is especially asymmetric: the answer was **never signed**, so there is no bad window to open. Only this gateway saw the unsigned finished events. Until a future challenge binds “signatures were required here and absent” (e.g. expected cadence / tail vs what was signed, plus a response-wide commitment), the network must not slash on the gateway’s word alone.

That is why early evidence helpers looked “weak” next to the live verifier: live delivery only needed boolean flags for logs/classification, while dispute apply was still landing. The protocol intent was never “gateway judgment is final.” It was “gateway detects and records; challenges prove.” Evidence APIs used in challenges must therefore be **sound and fail-closed** (digest lengths, `c_i ∈ {0,1}`, single finished event, window sum) so a challenger cannot false-strike an honest host and a liar cannot evade with multi-event opens. Shared SSE blank-line detection (`internal/sseframe`, strict `\n\n` / `\r\n\r\n`) keeps executor schedule, live `NoteEvent`, filters, and evidence recount on one predicate so a mismatch means a real count disagreement, not a framing desync.

The verifier rebuilds event hashes via `NoteEvent` (event boundaries), not from `stream_bytes` chunk cuts. It still rejects a non-empty signature that is not 64 bytes before it is queued, requires each signature to cover a strictly longer prefix, binds a signed `stream_bytes` cursor to the classified event-end prefix (it may sit on stray blanks between events; it must not reach the end of a later finished event), bounds live secp256k1 verification to a per-stream cadence and count ceiling (initial slack of 4 signatures for receipt / first event / error / tail, then `verified <= 4 + streamBytes/512` and at most `4096` verified signatures per stream, failing verification cleanly when exceeded), and checks the recovered key against the executor once at the end of the stream. If any signature verified and finished events remain unsigned at a clean close (or the unsigned tail overflowed the event window), the check is **incomplete coverage** (`Invalid`, `chat_frame_signature_invalid`) — local classify, not a slash. An unsigned stream (no signatures at all) is not a failure. High-S signatures that Recover accepts but `VerifyCompact` rejects are filtered so live verify matches evidence verify.

What this binds:

- **`content_hash`** — commitment to every finished event’s bytes in the window since the last signature.
- **`token_count`** — cumulative claim for that prefix.
- **`event_token_counts`** — per-event 0|1 claims for the same window.

## Evidence

Someone who already knows which inference this is can check the signature without the gzip body of the whole answer.

| Piece | Role | Size |
| --- | --- | --- |
| `token_count` | cumulative content tokens in the hashed prefix | uint64 |
| `event_token_counts` | per-event 0\|1 since the previous signature | `k` varints |
| `content_hash` | chain identity of that prefix | 32 bytes |
| `sig` | executor signature over the message above | 64 bytes |
| `escrow_id`, `inference_id` | inside the signed protobuf, supplied by the vote or the request | string, uint64 |

`ChatFrameEvidence` in `devshard/transport/chat_frame_evidence.go` holds those values. `Preimage()` returns the signed bytes. Two checks stay separate:

| Call | Meaning |
| --- | --- |
| `Verify(pubkey)` | Authenticity only — this key signed this cleartext. |
| `Validate()` | Structure only — `content_hash` is 32 bytes; `event_token_counts` non-empty, `≤ maxEventsPerSignature`, each `c_i ∈ {0,1}`, sum does not exceed `token_count`. |

`Validate` does **not** re-read the SSE answer or run the content classifier. A claim can be `Verify && !Validate`: the executor signed an **illegal attestation shape**. That is not a `CountMismatch` open; it is a distinct fault usable as a challenge strike against the executor (residual plan: [chat-frame-attestation-challenge-residuals.md](./chat-frame-attestation-challenge-residuals.md)). Operators / tooling **warn-log** invalid evidence (`chat_frame_evidence_invalid`) when `Validate` fails on an evidence helper.

### Per-event counts: one failed event is enough

`event_token_counts = c` is signed and cleartext on signed frames. `sum(c)` must equal the window (`token_count` minus the previous signed count). The live verifier recounts per finished event and flags `TokenCountMismatch` when any `c_i` disagrees — a signal to log and to raise a challenge, not a network-final verdict by itself.

**Example.** Three finished events in a window, claims `c = (1, 0, 1)` and window `N = 2`. Lie is on event 2 (`c_2 = 0`, stream is a content token).

| Field | Role |
| --- | --- |
| `sig` + bound `(H, N, c)` | proves the claim |
| `h_1`, `h_3` | 32 B each — not SSE |
| open event_2 bytes | only failed finished event |
| reveal `c` | claimed per-event counts |

`ChatFrameEventCountEvidence` (alias `ChatFrameChunkCountEvidence`) opens one finished event:

1. **`Validate()`** — proof shape: 32-byte prev/sibling digests, `0 < k ≤ maxEventsPerSignature`, `c_i ∈ {0,1}`, `sum(c) == WindowTokenCount`, `OpenEvent` exactly one finished SSE event under `sseframe` (`\n\n` / `\r\n\r\n`). Failures are **malformed opens or illegal claimed windows** (challenger or bad cleartext), not count strikes. Callers warn-log and fail closed.
2. **`ContentHash()`** — after Validate, rebuild `H` by hashing `OpenEvent` into the open slot.
3. **`CountMismatch()`** — after Validate, `sseEventContentToken(OpenEvent)` (0 or 1) ≠ `ClaimedCounts[i]`. That is the count lie.

So Validate mostly does **not** check the stream’s semantic content; it gates the artifact. Count strikes need a valid open. Spilled mid-event transport frames are not openable units. The live verifier names the first disagreeing event: `ChatFrameCheck.TokenCountEvent` (1-based) with claimed/actual; journal `chat_frame_token_count_*` fields distinguish per-event lies from cumulative mismatch.

Empty-content faults local to one event use the same binding. A zero at `[DONE]` still uses the signed **tail** window, not an early receipt alone.

**Cost.** No per-event digests on the wire and no extra signature per event. Challenge traffic is one finished event plus `O(events in SignEvery window)` sibling hashes. Span-open (`ChatFrameSpanEvidence` on `ak/devshard-unified-gateway-challenge`) remains for full-window faults that are not local to one event. Malformed signed cleartext is a separate challenge class — see the residual plan.

## Example

`Join = 2`, `SignEvery = 3`, seven content tokens, then `[DONE]`.

| When | What is sent | Signed | `token_count` |
| --- | --- | --- | --- |
| token 1 arrives | nothing; it is held | | |
| token 2 arrives | frame: token 1 | | |
| tokens 3 | held with token 2 | | |
| token 3 lands (SignEvery) | frame: tokens 2–3 | yes | 3 |
| tokens 4–5 | held / joined | | |
| token 6 arrives | frame: tokens 4–5; then token 6 may sign early | yes (window to 6) | 6 |
| token 7, then `[DONE]` | frame: token 7 and `[DONE]` | yes, tail | 7 |

Exact frame packing still follows Join; SignEvery may flush the open content group once enough content tokens have been attested since the last signature. Mid-window unsigned Join frames still carry empty `sig`; their finished events are in the next signature’s chain.

The same rules at the defaults (`Join = 5`, `SignEvery = 61`), ten tokens, then `[DONE]`:

| Frame | Body | Signed |
| --- | --- | --- |
| 1 | token 1, sent when token 2 arrives | |
| 2 | tokens 2–6, sent when token 7 arrives | |
| 3 | tokens 7–10 and `[DONE]` | yes, tail. `token_count` 10 |

No SignEvery checkpoint before the tail, because 61 content tokens are never reached.

## Sink and verifier rules

- Gzip frames are transport. A signature covers the finished events recorded so far, so an unsigned spill in the middle of an event carries none. A blank line `\n\n` or `\r\n\r\n` finishes an event; `\r\n\n` does not.
- A content chunk that is released is the tail of what the sink holds. The receipt holds no content token, so it is signed without taking a chunk number.
- The first content chunk waits for the next content token, a terminal event or the 15 s maximum hold. After it has left, `SignEvery` may flush without waiting for `Join`.
- On an unsigned stream the first finished event after the receipt is the first model token and leaves even under the coalesce cut. After it a cut of zero flushes every finished event, and a positive cut holds events until that many bytes.
- A role-only or finish line longer than the scan cap is not a content token, and its bytes are not kept. An unfinished line at close has no class and is not a token.
- The verifier treats `[DONE]` without a `finish_reason` as a bad close, unless the stream ended with an error object, which is its own close.
- A stream cursor may sit in the gap between events but must not reach the end of the next finished event, so an inflated `stream_bytes` cannot swallow a later window.
- The first signature yields every key it recovers as candidates, and each later signature keeps only those it verifies under; a signature that matches none fails the stream. Incomplete coverage still authorizes, so the count of signed frames reflects those that did verify. `signing.RecoverCompactPubKeys` and `signing.VerifyCompact` reject high-S signatures from the first one.
- A finalize or catch-up send has no answer to check. A request with a payload that names a signer but omits the prompt hash is an error, because the verifier would otherwise skip every frame. An early abort ignores signatures still in the unread buffer.

## Where this sits in the code

| Piece | Where it is now | What the design does with it |
| --- | --- | --- |
| Frame on the wire | `ChatFrame` in `devshard/proto/devshard/transport/v1/session.proto`: `chunk`, `sig`, `stream_bytes`, `token_count`, `timestamp_unix_ms`, `event_token_counts` | `token_count` / `event_token_counts` set on a signed frame. `stream_bytes` stays an unsigned cursor. |
| Signed message | `ChatFrameSignatureContent` in `devshard/proto/devshard/v1/diff.proto`: `escrow_id`, `inference_id`, `content_hash`, `token_count`, `event_token_counts` | `content_hash` is the per-event hash chain; `event_token_counts` binds per-event claims for one-event evidence. `ChatFrameCheck.TokenCounts` records verified counts up to the per-stream verifier ceiling (`<= 4096`), and gateway log rendering caps `chat_frame_token_counts` at 64 entries (head/tail sample). |
| Domain | `devshard.chatframe.v1` in `devshard/types/signed_preimage.go` | Unchanged (wire not shipped under the old chunk preimage). |
| Event / chain hash | `ChatFrameEventHash`, `ChatFrameEventHasher`, `ChatFrameCombine` in `devshard/types` | Event: `len‖"devshard.chatframe.event.v1"` then the raw event bytes (no length prefix on the event). Combine: length-prefixed domain `combine.v1`, then `len‖prev`, then each `len‖h_i`. `prev` and each `h_i` are 32 bytes; other lengths are rejected. Seed stays `devshard.chatframe.v1`. |
| Schedule | `ChatFrameSchedule.Join` and `SignEvery` in `devshard/host/host.go`. Session / chain params via `HostRequest.ChatFrames`. Client HTTP headers are ignored. | The sink applies both. `sign()` takes the cumulative content-token count the preimage binds. |
| Cutting and signing | `ChatFrameSink` in `devshard/transport/chat_frame_sink.go` | Role-only deltas, empty deltas, comments, finish/usage events, and protocol envelopes stay on the wire and are hashed into the event chain with count 0; they do not open or fill a chunk and do not move `Join` / `SignEvery`. One content token is held back. SignEvery content tokens and the tail are signed. Spills are unsigned. |
| SSE blank line | `internal/sseframe.IndexEventEnd` | Shared by sink, live `NoteEvent`, filters, and evidence recount: only `\n\n` / `\r\n\r\n`. |
| SSE → `c_i` | `internal/sseclass` | Shared content-token classifier; [spec](./sse-event-token-classification.md). |
| Evidence | `ChatFrameEvidence` (sig check); `ChatFrameEventCountEvidence` | `Verify` checks `sig`. Count lies open one finished event + sibling hashes. Live mismatch → log + challenge path; gateway does not slash alone. |
| Live completeness | `ChatFrameVerifier.close` / `verify` in `devshard/transport/chat_frame_verifier_close.go` | Signed stream with an unsigned finished tail is incomplete coverage (`Invalid`). Cursor bound to event-end offsets. Unsigned stream is not a failure. |

Gzip stays level 2, one member across flushes. The warm-key check at the end of the stream stays.

## Gateway schedule (no client headers)

`GATEWAY_CHAT_FRAMES_ENABLED` and `GATEWAY_CHAT_FRAMES_SAMPLE_PERCENT` decide enablement, and `/v1/admin/settings` keys `chat_frames_enabled` and `chat_frames_sample_percent` override them. `Join` / `SignEvery` come from the frozen session config. The gateway applies the schedule as `HostRequest.ChatFrames`. `X-Devshard-Chat-Frames` and `X-Devshard-Chat-Frame-Join` are ignored for all callers and must not affect the host schedule.

**Hosts trust that wire schedule:** authenticated gateway → executor `ChatFrames` is authoritative for enablement and `(Join, SignEvery)`. The host applies that wire schedule. `SignEvery` below 11 is raised to 11 so a window of the shortest content events still clears the verifier's 512-byte cadence. That raise is the compiled cadence floor. Frozen `SessionConfig` does not replace the wire value. Values from 11 through 4096 are honored. B2 is escrow-owner trust.
