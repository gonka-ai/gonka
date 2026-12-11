# Chat frame signatures and chunking

**Status:** design. Sparse signing on `devshard/v7` is summarized in [sparse-chat-frame-signatures-pr.md](./sparse-chat-frame-signatures-pr.md). Steps and status: [chat-frame-sparse-signature-plan.md](./chat-frame-sparse-signature-plan.md). Challenge apply is on `ak/devshard-unified-gateway-challenge` ([unified-gateway-challenge-plan.md](./unified-gateway-challenge-plan.md)).

A Chat stream is cut into chunks. Some chunks carry a signature. Each chunk is hashed on its own (with its close time); each signature chains those hashes from the previous signature (or the stream seed) and binds a cumulative content-token count for that prefix. A later dispute proves a bad count or an empty span from that artifact plus opened bytes — not the gzip body of the whole answer.

## Chunks

One vLLM event is one token: a `data:` line ended by a blank line. A role-only delta and an empty delta are not tokens: they stay on the wire so the gateway's received hash matches the executor's served hash, but they do not open a chunk, do not fill one, and do not add to the token count. A `data:` line that is not JSON still counts as a token, so a junk line cannot skip the schedule.

A chunk is sent only once the next content token has already arrived. That next token is not part of the chunk. It opens the following one.

- The first chunk is the first content token. It is sent when the second content token arrives. It does not wait to fill a group. Time to the first byte on the wire is time to the second token.
- Each later chunk gathers `Join` content tokens (default 5) and is sent when the content token after that group arrives.
- `[DONE]` is not a content token and does not open a chunk. It is written onto the chunk already held, and that chunk is sent immediately, even when it has fewer than `Join` tokens. One content token followed by `[DONE]` is one chunk. `[DONE]` with nothing held is not sent.
- An error event closes and signs the held chunk the same way `[DONE]` does.

A chunk with no content token, or a chunk that is only `[DONE]`, is a miss. A correct executor does not produce one. This design does not open a challenge from it. #2102 logs a bad signature and stops there, and that boundary stays.

`Join` holds tokens, so it is capped at 64. Post-content stall is content-token throughput, not silence between frames; Join does not widen `engine_inter_chunk_stall_ms`.

## How it is signed now

`SignEvery` counts chunks, not tokens. Default 13: chunks 13, 26, 39, and so on are signed. The tail is always signed. The tail is the chunk that contains `[DONE]` or an error, and the bytes still open at `Close`.

On the wire, every `ChatFrame` carries gzip `chunk`, an unsigned `stream_bytes` cursor, and `timestamp_unix_ms`. Chunks between signatures leave `sig` empty and omit `token_count`. The next signature still covers them through the hash chain.

Thirteen chunks is the earlier "sign about every 65 tokens" interval, counted in chunks so the signature lands on a frame boundary. The first chunk is one token, so chunk 13 attests `1 + 12×5 = 61` content tokens under the defaults. The number in the signature is that real total.

`SignEvery` does not hold tokens. Its cap is 4096.

Per chunk (local; the 32-byte digest is not a `ChatFrame` field):

```text
h_i = SHA-256(uncompressed_chunk_i ‖ timestamp_be8)
```

At each signature, chain from the previous signed content hash (or the stream seed: domain, escrow, inference, prompt hash):

```text
content_hash       = ChatFrameCombine(prev_content_hash, h_a, h_b, …)  // every chunk since the last signature
token_count        = cumulative content tokens in that same prefix
chunk_token_counts = (c_1, …, c_k)  // per-chunk claims since prev; sum(c) == window
```

The signed bytes are the domain string followed by the protobuf message. `||` here is concatenation.

```text
"devshard.chatframe.v1" || protobuf(ChatFrameSignatureContent{
  escrow_id,
  inference_id,        // inference nonce, not the diff nonce
  content_hash,        // chain of per-chunk hashes since the previous signature
  token_count,         // cumulative content tokens in that prefix
  chunk_token_counts   // per-chunk content tokens since the previous signature
})
```

The content token held back to open the next chunk is not hashed and not counted until its chunk is sent. `seq` is gone. `stream_bytes` stays on the frame as an unsigned cursor so the verifier can hash one chunk at a time; a cursor that names the wrong prefix fails the hash check.

The signature itself is 64 bytes, `R` then `S`. With the protobuf tag and length, a signed chunk grows by about 68 bytes plus a few varints for `chunk_token_counts`. Steady state stays cheap: SHA per chunk, one secp256k1 sig every `SignEvery` chunks — not 32 bytes of hash on the wire per chunk.

`token_count` and `chunk_token_counts` are also cleartext fields on the signed frame. The verifier copies them into the preimage. Changing them without re-signing fails verification. The gateway does not recount the SSE in order to *accept* the frame; the signature freezes the executor's claim. Recount (cumulative and per-chunk) is for `TokenCountMismatch` logging and for challenges (below).

The verifier still rejects a non-empty signature that is not 64 bytes before it is queued, requires each signature to cover a strictly longer prefix, and checks the recovered key against the executor once at the end of the stream. An unsigned stream is not a failure.

What this binds:

- **`content_hash`** — commitment to every chunk’s bytes in the window since the last signature.
- **`token_count`** — cumulative claim for that prefix.
- **`chunk_token_counts`** — per-chunk claims for the same window.

## Evidence

Someone who already knows which inference this is can check the signature without the gzip body of the whole answer.

| Piece | Role | Size |
| --- | --- | --- |
| `token_count` | cumulative content tokens in the hashed prefix | uint64 |
| `chunk_token_counts` | per-chunk content tokens since the previous signature | `k` varints |
| `content_hash` | chain identity of that prefix | 32 bytes |
| `sig` | executor signature over the message above | 64 bytes |
| `escrow_id`, `inference_id` | inside the signed protobuf, supplied by the vote or the request | string, uint64 |

`ChatFrameEvidence` in `devshard/transport/chat_frame_sign.go` holds those values. `Preimage()` returns the signed bytes. `Verify` checks `sig` against a public key. That only proves the executor said `(content_hash, token_count, chunk_token_counts)`. It does **not** prove the counts correctly describe the bytes under the hash. A challenge must open enough preimage to re-run the shared content-token classifier.

### Per-chunk counts: one failed chunk is enough

`chunk_token_counts = c` is signed and cleartext on signed frames. `sum(c)` must equal the window (`token_count` minus the previous signed count). The live verifier recounts per chunk (content token belongs to the chunk that contains the event’s blank line) and flags `TokenCountMismatch` when any `c_i` disagrees.

**Example.** Three chunks, two tokens each. Executor claims `c = (2, 5, 2)` and window `N = 9`. Lie is in chunk 2 (`c_2 = 5`, stream has 2).

| Field | Role |
| --- | --- |
| `sig` + bound `(H, N, c)` | proves the claim |
| `h_1`, `h_3` | 32 B each — not SSE |
| open `chunk_2` bytes | only failed chunk’s uncompressed SSE |
| reveal `c` | claimed per-chunk counts |

`ChatFrameChunkCountEvidence` rebuilds `H` from the opened chunk plus sibling hashes and reports `CountMismatch` when recount(`chunk_2`) ≠ `c_2`.

Empty-content faults local to one chunk use the same binding. A zero at `[DONE]` still uses the signed **tail** window, not an early receipt alone.

**Cost.** No per-chunk digests on the wire and no extra signature per chunk. Challenge traffic is one chunk plus `O(SignEvery)` sibling hashes. Span-open (`ChatFrameSpanEvidence` on `ak/devshard-unified-gateway-challenge`) remains for full-window faults that are not local to one chunk.

## Example

`Join = 2`, `SignEvery = 3`, seven content tokens, then `[DONE]`.

| When | What is sent | Signed | `token_count` |
| --- | --- | --- | --- |
| token 1 arrives | nothing; it is held | | |
| token 2 arrives | chunk 1: token 1 | | |
| tokens 3–4 | held as tokens 2–3 | | |
| token 4 arrives | chunk 2: tokens 2–3 | | |
| tokens 5–6 | held as tokens 4–5 | | |
| token 6 arrives | chunk 3: tokens 4–5 | yes, chunk 3 | 5 |
| token 7, then `[DONE]` | chunk 4: tokens 6–7 and `[DONE]` | yes, tail | 7 |

Chunk 3's `content_hash` chains `h_1`, `h_2`, and `h_3` (each chunk hashed with its timestamp). Token 6 is not in that window. Chunk 4's signature chains onward through the tail chunk and binds `token_count` 7. Chunks 1 and 2 have an empty `sig`.

The same rules at the defaults (`Join = 5`, `SignEvery = 13`), ten tokens, then `[DONE]`:

| Chunk | Body | Signed |
| --- | --- | --- |
| 1 | token 1, sent when token 2 arrives | |
| 2 | tokens 2–6, sent when token 7 arrives | |
| 3 | tokens 7–10 and `[DONE]` | yes, tail. `token_count` 10 |

No chunk is signed before the tail, because chunk 13 is never reached.

## Where this sits in the code

#2102, now on this branch, is the mechanism this design changes.

| Piece | Where it is now | What the design does with it |
| --- | --- | --- |
| Frame on the wire | `ChatFrame` in `devshard/proto/devshard/transport/v1/session.proto`: `chunk`, `sig`, `stream_bytes`, `token_count`, `timestamp_unix_ms` | `token_count` is set on a signed frame. `stream_bytes` stays an unsigned cursor. |
| Signed message | `ChatFrameSignatureContent` in `devshard/proto/devshard/v1/diff.proto`: `escrow_id`, `inference_id`, `content_hash`, `token_count`, `chunk_token_counts` | `content_hash` is the per-chunk hash chain; `chunk_token_counts` binds per-chunk claims for one-chunk evidence. Each verified `token_count` is on `ChatFrameCheck.TokenCounts`. |
| Domain | `devshard.chatframe.v1` in `devshard/types/signed_preimage.go` | Unchanged. |
| Chunk / chain hash | `newChatStreamHash`, `ChatFrameCombine` in `devshard/transport/chat_frame_sign.go` / `devshard/types` | Per-chunk `SHA-256(chunk ‖ ts)`; signatures chain those hashes. The held-back token is not fed in until its chunk is sent. |
| Schedule | `ChatFrameSchedule.Join` and `SignEvery` in `devshard/host/host.go`. Session / chain params; gateway request header overrides Join when set. | The sink applies both. `sign()` takes the cumulative content-token count the preimage binds today. |
| Cutting and signing | `ChatFrameSink` in `devshard/transport/chat_gzip.go` | Empty choices are dropped. One content token is held back. Chunk `SignEvery`, `2×SignEvery`, and the tail are signed. |
| Evidence | `ChatFrameEvidence` (sig check); span / per-chunk proofs on the unified-challenge path | `Verify` checks `sig`. Count lies need span-open today, or one chunk + sibling hashes once per-chunk counts are signed. |

Gzip stays level 2, one member across flushes. The warm-key check at the end of the stream stays.
