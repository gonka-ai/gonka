# SSE event → content-token classification

**Status:** normative for chat-frame attestation **and** gateway race crowning / `outputWindow` content events.  
**Code:** [`gatewayprotocol/sseclass`](../gatewayprotocol/sseclass) (single `c_i` implementation). Race uses the same predicates (`JSONArrayHasElements`, error vs content) in `engine/classify.go`.  
**Blank-line framing:** [`gatewayprotocol/sseframe`](../gatewayprotocol/sseframe) (`\n\n` / `\r\n\r\n` only).  
**Security:** one shared grammar for what hosts sign. Hybrid error+choices, packed `data:` lines, empty `tool_calls`, and a payload that is not a decodable JSON object are not content tokens.

Honest executors, gateways, and challengers must agree on `c_i` for each finished SSE event. Signing, live recount, evidence `CountMismatch`, race crowning, and throughput sampling call **this** grammar — not a private copy.

## One finished event

An event is the bytes from the previous blank line through the next shared terminator (`sseframe.IndexEventEnd`). Classification runs on the event’s `data: ` lines (prefix `data: ` with a space). Other SSE fields (`:`, `event:`, …) do not change `c_i`.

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

**Whitespace.** `[DONE]` is an **exact** match after `data: ` (same as live `handleSSELine` and `ReceivedResponseHasher`). Line terminators are LF or CRLF: a trailing `\r` before `\n` is part of the terminator, not the payload. Only SP/HT/LF/CR are stripped before requiring `{` for JSON. Form-feed / NBSP-padded “`[DONE]`” is **not** terminal.

**Live forward.** After an exact `data: [DONE]` event has been observed, further inference `data:` lines are **not** forwarded to the client. Protocol envelopes (`devshard_receipt` / `devshard_meta`, including the mempool tail after `[DONE]`) are still drained and applied.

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

## Call sites (must use `sseclass`)

| Caller | Use |
| --- | --- |
| Executor `ChatFrameSink` / `ChatFrameSigner` | schedule `c_i`, SignEvery |
| `ChatFrameVerifier` / `ContentTokens` / evidence | live recount + `CountMismatch` |
| `HTTPClient.handleSSELine` | exact `[DONE]`; stop forward after done |
| Gateway engine | skip error payloads in `scanChunk` (`DecodeUpstreamError` follows `sseclass.PayloadIsError`); count undecodable data payloads without crowning; `FinishReason` as `json.RawMessage`; `JSONArrayHasElements` from `sseclass` |
| `filters/sse.go` | `"data: "` prefix; `DropUpstreamErrorEvents` agrees with Terminal |

## Tests

Multi-line content+`[DONE]`, padded `[DONE]` / odd whitespace, top-level non-finite / `null`, type-mismatched `object` / `finish_reason`.

Hybrid error+choices (no crown, `c_i = 0`), including `"error":0` and `"object":"Error"`. Ten `data:` lines one event (`ContentEvents <= 1`); `tool_calls` `[null]` / `[{}]` / `[]` are 0 tokens; a real tool-call object is 1. `data: not-json`, `data: NaN`, and a broken `{` object: both sides `c_i = 0`, no `TokenCountMismatch`, race `UnreadablePayloads` set, client receives nothing.
