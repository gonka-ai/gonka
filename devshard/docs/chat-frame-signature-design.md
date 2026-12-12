# Chat frame signatures and chunking

**Status:** design. Sparse signing on `devshard/v7` is summarized in [sparse-chat-frame-signatures-pr.md](./sparse-chat-frame-signatures-pr.md). Steps and status: [chat-frame-sparse-signature-plan.md](./chat-frame-sparse-signature-plan.md). Challenge apply is on `ak/devshard-unified-gateway-challenge` ([unified-gateway-challenge-plan.md](./unified-gateway-challenge-plan.md)).

Gzip `ChatFrame`s are **transport only** (`Join`, 16 KiB spill, coalesce). Attestation binds **finished SSE events**, not gzip frame cuts. Each finished event is hashed; each signature chains those event hashes from the previous signature (or the stream seed) and binds a cumulative content-token count for that prefix. A later dispute opens one finished event plus sibling event hashes — not a spilled mid-event frame — so honest spills cannot false-strike.

## Chunks (transport)

One vLLM event is one token: a `data:` line ended by a blank line (`\n\n` or `\r\n\r\n`). A role-only delta and an empty delta are not tokens: they stay on the wire so the gateway's received hash matches the executor's served hash, but they do not open a chunk, do not fill one, and do not add to the token count. A `data:` line that is not JSON still counts as a token, so a junk line cannot skip the schedule.

A wire chunk is sent only once the next content token has already arrived. That next token is not part of the chunk. It opens the following one.

- The first chunk is the first content token. It is sent when the second content token arrives. It does not wait to fill a group. Time to the first byte on the wire is time to the second token.
- Each later chunk gathers `Join` content tokens (default 5) and is sent when the content token after that group arrives.
- `[DONE]` is not a content token and does not open a chunk. It is written onto the chunk already held, and that chunk is sent immediately, even when it has fewer than `Join` tokens. One content token followed by `[DONE]` is one chunk. `[DONE]` with nothing held is not sent.
- An error event closes and signs the held chunk the same way `[DONE]` does.

`Join` holds tokens, so it is capped at 64. Post-content stall is content-token throughput, not silence between frames; Join does not widen `engine_inter_chunk_stall_ms`.

Mid-event spills at 16 KiB (and 1 MiB folded lines) emit **unsigned** transport frames with empty `event_token_counts`. The unfinished event is hashed once when its blank line arrives.

## How it is signed now

`SignEvery` counts **content tokens**, not chunks or gzip frames. Default **61**: a signature fires once content tokens since the last signature reach 61 (and always on the tail / `FlushNow`). Cap stays 4096. The default preserves the earlier “~65 tokens” cadence (old: ~13 chunks × Join 5 with a 1-token first chunk ≈ 61 tokens).

On the wire, every `ChatFrame` carries gzip `chunk`, an unsigned `stream_bytes` cursor, and `timestamp_unix_ms`. Frames between signatures leave `sig` empty and omit cumulative claims. The next signature still covers every finished event through the hash chain. `timestamp_unix_ms` on a signed frame is transport close time for that gzip member; event digests do not bind the transport timestamp.

Per finished SSE event (local; the 32-byte digest is not a `ChatFrame` field):

```text
h_i = SHA-256(event_bytes)   // through the terminating blank line
c_i = 1 if content token, else 0
```

Every finished event is hashed (content, role-only, protocol, finish, error, `[DONE]`) so non-content wire bytes stay bound after spills. `sum(c) == window` for the signed window.

At each signature, chain from the previous signed content hash (or the stream seed: domain, escrow, inference, prompt hash):

```text
content_hash        = ChatFrameCombine(prev_content_hash, h_a, h_b, …)  // every finished event since the last signature
token_count         = cumulative content tokens in that same prefix
event_token_counts  = (c_1, …, c_k)  // per-event 0|1 claims since prev; sum(c) == window
```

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

The content token held back to open the next wire chunk is not counted for Join until its event is finished; attestation hashes it when the event finishes. `stream_bytes` stays on the frame as an unsigned cursor for gzip/chunking only; it does not close event digests.

The signature itself is 64 bytes, `R` then `S`. Steady state: SHA per finished event, one secp256k1 sig every `SignEvery` content tokens — not 32 bytes of hash on the wire per event.

`token_count` and `event_token_counts` are also cleartext fields on the signed frame. The verifier copies them into the preimage. Changing them without re-signing fails verification. The gateway does not recount the SSE in order to *accept* the frame; the signature freezes the executor's claim. Recount (cumulative and per-event) is for `TokenCountMismatch` logging and for challenges (below).

The verifier rebuilds event hashes via `NoteEvent` (event boundaries), not from `stream_bytes` chunk cuts. It still rejects a non-empty signature that is not 64 bytes before it is queued, requires each signature to cover a strictly longer prefix, bounds live secp256k1 verification to a per-stream cadence and count ceiling (initial slack of 4 signatures for receipt / first event / error / tail, then `verified <= 4 + streamBytes/512` and at most `4096` verified signatures per stream, failing verification cleanly when exceeded; D3, 2026-12-12), and checks the recovered key against the executor once at the end of the stream. An unsigned stream is not a failure. High-S signatures that Recover accepts but `VerifyCompact` rejects are filtered so live verify matches evidence verify.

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

`ChatFrameEvidence` in `devshard/transport/chat_frame_sign.go` holds those values. `Preimage()` returns the signed bytes. `Verify` checks `sig` against a public key. That only proves the executor said `(content_hash, token_count, event_token_counts)`. It does **not** prove the counts correctly describe the bytes under the hash. A challenge must open enough preimage to re-run the shared content-token classifier.

### Per-event counts: one failed event is enough

`event_token_counts = c` is signed and cleartext on signed frames. `sum(c)` must equal the window (`token_count` minus the previous signed count). The live verifier recounts per finished event and flags `TokenCountMismatch` when any `c_i` disagrees.

**Example.** Three finished events in a window, claims `c = (1, 0, 1)` and window `N = 2`. Lie is on event 2 (`c_2 = 0`, stream is a content token).

| Field | Role |
| --- | --- |
| `sig` + bound `(H, N, c)` | proves the claim |
| `h_1`, `h_3` | 32 B each — not SSE |
| open event_2 bytes | only failed finished event |
| reveal `c` | claimed per-event counts |

`ChatFrameEventCountEvidence` (alias `ChatFrameChunkCountEvidence`) rebuilds `H` from the opened event plus sibling hashes and reports `CountMismatch` when classifier(open event) ≠ `c_i`. Spilled mid-event transport frames are not openable units of attestation, so an honest 20 KiB spill cannot produce a false strike by opening a closing gzip fragment alone. The live verifier names the first disagreeing event: `ChatFrameCheck.TokenCountEvent` is its 1-based index in the verified window, with `TokenCountEventClaimed` and `TokenCountEventActual`; the gateway's `chat_frame_token_count` warning logs them as `chat_frame_token_count_event`, `chat_frame_token_count_event_claimed`, and `chat_frame_token_count_event_actual`, so a per-event lie that keeps `sum(c) == window` is distinguishable from a cumulative mismatch (L2, 2026-12-12).

Empty-content faults local to one event use the same binding. A zero at `[DONE]` still uses the signed **tail** window, not an early receipt alone.

**Cost.** No per-event digests on the wire and no extra signature per event. Challenge traffic is one finished event plus `O(events in SignEvery window)` sibling hashes. Span-open (`ChatFrameSpanEvidence` on `ak/devshard-unified-gateway-challenge`) remains for full-window faults that are not local to one event.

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

## Where this sits in the code

#2102, now on this branch, is the mechanism this design changes.

| Piece | Where it is now | What the design does with it |
| --- | --- | --- |
| Frame on the wire | `ChatFrame` in `devshard/proto/devshard/transport/v1/session.proto`: `chunk`, `sig`, `stream_bytes`, `token_count`, `timestamp_unix_ms`, `event_token_counts` | `token_count` / `event_token_counts` set on a signed frame. `stream_bytes` stays an unsigned cursor. |
| Signed message | `ChatFrameSignatureContent` in `devshard/proto/devshard/v1/diff.proto`: `escrow_id`, `inference_id`, `content_hash`, `token_count`, `event_token_counts` | `content_hash` is the per-event hash chain; `event_token_counts` binds per-event claims for one-event evidence. `ChatFrameCheck.TokenCounts` records verified counts up to the per-stream verifier ceiling (`<= 4096`), and gateway log rendering caps `chat_frame_token_counts` at 64 entries (head/tail sample; D3, 2026-12-12). |
| Domain | `devshard.chatframe.v1` in `devshard/types/signed_preimage.go` | Unchanged (wire not shipped under the old chunk preimage). |
| Event / chain hash | `ChatFrameEventHash`, `ChatFrameCombine` in `devshard/types` | Per finished event `SHA-256(event)`; signatures chain those hashes. |
| Schedule | `ChatFrameSchedule.Join` and `SignEvery` in `devshard/host/host.go`. Session / chain params via `HostRequest.ChatFrames`. Client HTTP headers are ignored. | The sink applies both. `sign()` takes the cumulative content-token count the preimage binds. |
| Cutting and signing | `ChatFrameSink` in `devshard/transport/chat_gzip.go` | Role-only deltas, empty deltas, comments, finish/usage events, and protocol envelopes stay on the wire and are hashed into the event chain with count 0; they do not open or fill a chunk and do not move `Join` / `SignEvery` (L2, 2026-12-12). One content token is held back. SignEvery content tokens and the tail are signed. Spills are unsigned. |
| Evidence | `ChatFrameEvidence` (sig check); `ChatFrameEventCountEvidence` | `Verify` checks `sig`. Count lies open one finished event + sibling hashes. |

Gzip stays level 2, one member across flushes. The warm-key check at the end of the stream stays.

## Gateway schedule (no client headers)

`GATEWAY_CHAT_FRAMES` and `GATEWAY_CHAT_FRAMES_SAMPLE_PERCENT` decide enablement. `Join` / `SignEvery` come from the frozen session config. The gateway applies the schedule as `HostRequest.ChatFrames`. `X-Devshard-Chat-Frames` and `X-Devshard-Chat-Frame-Join` are **not** a public or admin HTTP control surface and must not affect host schedule.
