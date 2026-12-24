# SSE event → content-token classification

**Status:** normative for chat-frame attestation **and** gateway race crowning / `outputWindow` content events.  
**Code:** [`internal/sseclass`](../internal/sseclass) (single `c_i` implementation). The `data:` cut and exact `[DONE]` check live in [`common/ssedata`](../../common/ssedata). Race uses the same predicates (`JSONArrayHasElements`, error vs content) in `engine/classify.go`.  
**Blank-line framing:** [`internal/sseframe`](../internal/sseframe) (`\n\n` / `\r\n\r\n` only).  
**Security:** one shared grammar for what hosts sign. Hybrid error+choices, packed `data:` lines, empty `tool_calls`, and a payload that is not a decodable JSON object are not content tokens.

Honest executors, gateways, and challengers must agree on `c_i` for each finished SSE event. Signing, live recount, evidence `CountMismatch`, race crowning, and throughput sampling call **this** grammar — not a private copy. They agree on every line a current writer finishes. A newline-free line the sink drops past its scan cap is classified from a reduced copy, and no current writer produces that line ([Newline-free line past the scan cap](#newline-free-line-past-the-scan-cap)).

## One finished event

An event is the bytes from the previous blank line through the next shared terminator (`sseframe.IndexEventEnd`). Classification runs on the event’s `data:` lines. One optional space after the colon is stripped; a second space stays in the payload. Other SSE fields (`:`, `event:`, …) do not change `c_i`.

**Cap.** One finished event is at most **one** content token: `c_i ∈ {0,1}` and engine `ContentEvents` increments by at most **1** for that event, even if several `data:` lines sit inside the same `\n\n`. Packed lines must not clear the 10 tok/min floor by themselves.

## `c_i` (content token)

| Kind | `c_i` | When |
| --- | --- | --- |
| **Content** | **1** | Non-empty `content` / `reasoning` / `reasoning_content`, or a **real** `tool_calls` array (below), and the payload is a decodable JSON object that is not an upstream error |
| **Terminal** | 0 | Exact payload `[DONE]` (no trim), or an error object: `error` present and not `null`, `""`, or `false` (so `"error":0`, `true`, `[]` count), or `"object"` equal to `error` in any case (`"object":"Error"` counts). Choices in the **same** JSON object do not make it Content |
| **Protocol** | 0 | JSON object with top-level `devshard_receipt` / `devshard_meta`, or choices-less non-error JSON, when not Content |
| **Finish** | 0 | `finish_reason` or `usage` without Content (held with `[DONE]` on the wire) |
| **Ignore** | 0 | Role-only / empty delta / comments / **empty `tool_calls`**, and a `data:` payload that is not a decodable JSON object (junk, top-level `null` / `NaN` / `Infinity`, a broken `{`). It is hashed into the event chain and does not advance `Join` or `SignEvery`. The client rewriter drops what it cannot decode; a JSON value that parses, such as an array, is still rewritten and is still `c_i = 0` |

### `tool_calls` (0 unless a real call)

Empty tool-call payloads are **not** content. Treat them as **0 tokens** (`c_i = 0`, no crown, no `outputWindow` credit):

| Payload | Content? |
| --- | --- |
| missing, `null`, `[]` | no |
| `[null]`, `[null, null]` | no |
| `[{}]`, `[{}, {}]` | no (empty objects) |
| `[{"id":"…"}]` / `{"type":"function",…}` / any array with ≥1 **non-null, non-empty JSON object** | yes (`c_i = 1`) |

`JSONArrayHasElements` must implement that table. A host must not mint a content token from junk `tool_calls` to join, sign, crown, or look busy.

### Hybrid `error` + `choices` (same JSON object)

If `DecodeUpstreamError` matches the payload, the event is **Terminal** (`c_i = 0`). Do **not** crown, do **not** increment `ContentEvents`, even when `choices[].delta.content` is non-empty. The client filter drops the whole event (`DropUpstreamErrorEvents`); counting it as an answer would crown a host whose bytes never reach the user.

A **later** finished event that is only an error does not rewrite an earlier content event’s `c_i`. Hybrid is one payload, not the whole stream.

**Multi-line events.** Content **wins** over a later `[DONE]` in the same event. A later `data: [DONE]` does **not** stop scanning remaining `data:` lines for content. Flags `Done` / `Failed` may still be set. A later `data:` that is only an error object, with no content line, stays Terminal.

**Whitespace.** `[DONE]` is an **exact** match after `data:` and one optional space (same as live `handleSSELine`, `ReceivedResponseHasher`, `HasSSEDone`, and `IsDoneLine`). `data:[DONE]` and `data: [DONE]` are terminal. `data:  [DONE]` is not. Line terminators are LF or CRLF: a trailing `\r` before `\n` is part of the terminator, not the payload. Only SP/HT/LF/CR are stripped before requiring `{` for JSON. `sseclass.OpensAsJSONObject` is that check; the race `UnreadablePayloads` scan and the client rewriter call it too. Form-feed / NBSP-padded “`[DONE]`” is **not** terminal.

**Live forward.** After an exact `[DONE]` payload has been observed, further inference `data:` lines are **not** forwarded to the client. Protocol envelopes (`devshard_receipt` / `devshard_meta`, including the mempool tail after `[DONE]`) are still drained and applied.

## Race vs attestation

They agree on every row, including a payload that is not a decodable JSON object and the error spellings `"error":0` and `"object":"Error"`. Both count those as 0. The race also records an undecodable payload in `UnreadablePayloads` and the attempt finish warns once, naming the host. That warning is not a count disagreement.

| Question | Attestation (`sseclass`) | Race (`engine/classify.go`) |
| --- | --- | --- |
| Finished-event boundary | `sseframe` `\n\n` / `\r\n\r\n` | same; `ContentEvents` ≤ 1 per event |
| Hybrid error+choices, including `"error":0` and `"object":"Error"` | Terminal, `c_i = 0` | `crownsWinner() == false`; `errorBlamesHost` may be true |
| Empty `tool_calls` | `c_i = 0` | no `ContentSource`, no throughput token |
| Real content / real tool call | `c_i = 1` | may crown; counts toward 10 tok/min |
| Role / empty delta / comments / undecodable `data:` | `c_i = 0` | no crown, `ContentEvents` stays 0; an undecodable payload increments `UnreadablePayloads` |

`crownsWinner()` is `ContentSource != ""`. An undecodable payload never sets it, and neither does an error payload. The client rewriter drops a payload it cannot decode, including one that does not start with `{`, and drops top-level `NaN` / `Infinity`. Exact `[DONE]` stays. A JSON value that parses, such as an array, is still rewritten.

## Newline-free line past the scan cap

**Status:** accepted residual. The 1 MiB newline-free bound stays. No current writer reaches the disagreement, so the bound is not raised to close it.

`ChatFrameSink` classifies a finished line with `FoldLine` on its bytes. One line is the exception. When a single line arrives with no `\n` and grows past `maxChatFrameNewlineFreeScan` (`maxChatFrameEventScan` + `chatGzipCoalesceMax` = 1 MiB + 16 KiB = 1,064,960 bytes), `releaseOversizeLine` commits the bytes, drops the body, and keeps the class of a reduced copy from `StreamLine`.

`StreamLine` keeps the line's structure and the first 64 bytes of each string (`streamStringKeep`). Classification only needs to tell an empty string from a non-empty one, and the keys and short values that decide the class are shorter than that keep. Bytes inside strings do not count toward `streamStructCap` (64 KiB). A long string therefore stays under the cap. Past the cap, `Fold` classifies the stand-in `data: x`, which is Ignore (`c_i = 0`). The full line can still be a content token when its structure alone exceeds the cap. The gateway recount and a count-open classify that same finished event from its full bytes, up to `DefaultMaxSSEEventBytes` (16 MiB). The race uses `Classify` on the full event and never sees the stand-in.

The signed count and the recounted count differ when all three hold:

| Condition | What it takes |
| --- | --- |
| The line is split across writes | No `\n` in the bytes already buffered, and none in the write that crosses 1,064,960 bytes. `releaseOversizeLine` is the only caller of the reduced class. |
| Structure outside strings exceeds 64 KiB | A wide `logprobs` or `tool_calls` array does. A long string does not. |
| The full line is a content token | The host signs `0`. The gateway counts `1` and sets `TokenCountMismatch`. A count-open of the full event agrees with the gateway, so the evidence names the honest host. |

A wide role-only, finish, protocol, or error line stays `0` on both sides.

The same copy skips the rest of each string after 64 bytes and does not check it. A raw control character or a bad escape in that tail makes the full line undecodable (`c_i = 0`) while the stand-in can still be Content (`c_i = 1`). vLLM emits valid JSON, so this takes a malformed upstream.

**Current writers stay on the full-line path.** Each writer into the signing sink delivers the line and its newline in one `Write`:

- the inference proxy, `fmt.Fprintln` of each scanned line, and its processor-error event (`cmd/devshardd/inference/proxy.go`);
- the non-streamed relay, one `data:` event plus `[DONE]`, which is the wide logprobs body (`cmd/devshardd/inference/execute.go`);
- stored-response replay and the receipt and meta events (`transport/server.go`);
- the stub engine (`cmd/devshard-host/stub_engine.go`).

A line of any length on those paths is classified from its full bytes, in `flushSigned` or `releaseFoldedLines`. The HTTP echo sink does not sign.

**A later writer that feeds the sink in pieces owns the fix.** `io.Copy` of the upstream body, or a buffer smaller than the line, is what makes this a false `TokenCountMismatch` against an honest host. That writer classifies the finished line with `FoldLine` on the bytes it signs. Until then the grammar above is what every current caller signs and what the gateway recounts.

## Call sites (must use `sseclass`)

| Caller | Use |
| --- | --- |
| Executor `ChatFrameSink` / `ChatFrameSigner` | schedule `c_i`, SignEvery |
| `ChatFrameVerifier` / `ContentTokens` / evidence | live recount + `CountMismatch` |
| `HTTPClient.handleSSELine` | exact `[DONE]`; stop forward after done |
| Gateway engine | skip error payloads in `scanChunk` (`DecodeUpstreamError` follows `sseclass.PayloadIsError`); count undecodable data payloads without crowning; `FinishReason` as `json.RawMessage`; `JSONArrayHasElements` from `sseclass` |
| `filters/sse.go` | `data:` prefix with one optional space; skip only an exact `[DONE]` with no further trim; `DropUpstreamErrorEvents` agrees with Terminal |

## Tests

Multi-line content+`[DONE]`, padded `[DONE]` / odd whitespace, top-level non-finite / `null`, type-mismatched `object` / `finish_reason`.

Hybrid error+choices (no crown, `c_i = 0`), including `"error":0` and `"object":"Error"`. Ten `data:` lines one event (`ContentEvents <= 1`); `tool_calls` `[null]` / `[{}]` / `[]` are 0 tokens; a real tool-call object is 1. `data: not-json`, `data: NaN`, and a broken `{` object: both sides `c_i = 0`, no `TokenCountMismatch`, race `UnreadablePayloads` set, client receives nothing.
