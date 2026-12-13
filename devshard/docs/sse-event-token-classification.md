# SSE event → content-token classification

**Status:** normative for chat-frame attestation **and** gateway race crowning / `outputWindow` content events.  
**Code:** [`gatewayprotocol/sseclass`](../gatewayprotocol/sseclass) (single `c_i` implementation). Race uses the same predicates (`JSONArrayHasElements`, error vs content) in `engine/classify.go`.  
**Blank-line framing:** [`gatewayprotocol/sseframe`](../gatewayprotocol/sseframe) (`\n\n` / `\r\n\r\n` only).  
**Security:** [H3](./chat-frame-sparse-signature-security-audit.md#h3-sse-and-json-classifier-differentials-between-foldselinebytes-handleseline-receivedresponsehasher-and-engineclassifygo-allow-smuggling-content-at-c_i--0) (shared grammar); [H4](./chat-frame-sparse-signature-security-audit.md#h4-hybrid-errorchoices-events-crown-malicious-hosts-while-being-dropped-and-multi-data-events--degenerate-tool_calls-inflate-outputwindow) (hybrid error, packed `data:`, empty `tool_calls`).

Honest executors, gateways, and challengers must agree on `c_i` for each finished SSE event. Signing, live recount, evidence `CountMismatch`, race crowning, and throughput sampling call **this** grammar — not a private copy.

## One finished event

An event is the bytes from the previous blank line through the next shared terminator (`sseframe.IndexEventEnd`). Classification runs on the event’s `data: ` lines (prefix `data: ` with a space). Other SSE fields (`:`, `event:`, …) do not change `c_i`.

**Cap.** One finished event is at most **one** content token: `c_i ∈ {0,1}` and engine `ContentEvents` increments by at most **1** for that event, even if several `data:` lines sit inside the same `\n\n`. Packed lines must not clear the 10 tok/min floor by themselves.

## `c_i` (content token)

| Kind | `c_i` | When |
| --- | --- | --- |
| **Content** | **1** | Non-empty `content` / `reasoning` / `reasoning_content`, or a **real** `tool_calls` array (below); **or** a `data:` payload that is not a JSON object starting with `{` (after JSON whitespace only) — including junk and top-level `NaN` / `Infinity` / `null` (**R2**) — **and** the payload is not an upstream error |
| **Terminal** | 0 | Exact payload `[DONE]` (no trim), or a present non-falsy `error` / `"object":"error"` on this event (hybrid: choices in the **same** JSON object do not make it Content) |
| **Protocol** | 0 | JSON object with top-level `devshard_receipt` / `devshard_meta`, or choices-less non-error JSON, when not Content |
| **Finish** | 0 | `finish_reason` or `usage` without Content (held with `[DONE]` on the wire) |
| **Ignore** | 0 | Role-only / empty delta / comments / **empty `tool_calls`** — stay on the wire for the served hash |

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

**Multi-line events (H3).** Content **wins** over a later `[DONE]` in the same event. A later `data: [DONE]` does **not** stop scanning remaining `data:` lines for content. Flags `Done` / `Failed` may still be set. A later `data:` that is only an error object, with no content line, stays Terminal.

**Whitespace.** `[DONE]` is an **exact** match after `data: ` (same as live `handleSSELine` and `ReceivedResponseHasher`). Line terminators are LF or CRLF: a trailing `\r` before `\n` is part of the terminator, not the payload. Only SP/HT/LF/CR are stripped before requiring `{` for JSON. Form-feed / NBSP-padded “`[DONE]`” is **not** terminal.

**Live forward.** After an exact `data: [DONE]` event has been observed, further inference `data:` lines are **not** forwarded to the client. Protocol envelopes (`devshard_receipt` / `devshard_meta`, including the mempool tail after `[DONE]`) are still drained and applied.

## Race vs attestation (must not diverge)

| Question | Attestation (`sseclass`) | Race (`engine/classify.go`) |
| --- | --- | --- |
| Finished-event boundary | `sseframe` `\n\n` / `\r\n\r\n` | same; `ContentEvents` ≤ 1 per event |
| Hybrid error+choices | Terminal, `c_i = 0` | `crownsWinner() == false`; `errorBlamesHost` may be true |
| Empty `tool_calls` | `c_i = 0` | no `ContentSource`, no throughput token |
| Real content / real tool call | `c_i = 1` | may crown; counts toward 10 tok/min |
| Role / empty delta / comments | `c_i = 0`, stay on wire | noise: no first-token, no crown |

`crownsWinner()` is content **and not** an error on that chunk: `ContentSource != "" && !Error.present()`.

## Call sites (must use `sseclass`)

| Caller | Use |
| --- | --- |
| Executor `ChatFrameSink` / `ChatFrameSigner` | schedule `c_i`, SignEvery |
| `ChatFrameVerifier` / `ContentTokens` / evidence | live recount + `CountMismatch` |
| `HTTPClient.handleSSELine` | exact `[DONE]`; stop forward after done |
| Gateway engine | skip error payloads in `scanChunk`; `FinishReason` as `json.RawMessage`; `JSONArrayHasElements` from `sseclass` |
| `filters/sse.go` | `"data: "` prefix; `DropUpstreamErrorEvents` agrees with Terminal |

## Tests

H3: multi-line content+`[DONE]`, padded `[DONE]` / odd whitespace, top-level non-finite / `null`, type-mismatched `object` / `finish_reason`.

H4: hybrid error+choices (no crown, `c_i = 0`); ten `data:` lines one event (`ContentEvents <= 1`); `tool_calls` `[null]` / `[{}]` / `[]` are 0 tokens; a real tool-call object is 1.
