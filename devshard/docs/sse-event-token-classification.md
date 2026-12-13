# SSE event → content-token classification

**Status:** normative for chat-frame attestation.  
**Code:** [`gatewayprotocol/sseclass`](../gatewayprotocol/sseclass) (single implementation).  
**Blank-line framing:** [`gatewayprotocol/sseframe`](../gatewayprotocol/sseframe) (`\n\n` / `\r\n\r\n` only).  
**Security:** closes classifier differentials in [H3](./chat-frame-sparse-signature-security-audit.md#h3-sse-and-json-classifier-differentials-between-foldselinebytes-handleseline-receivedresponsehasher-and-engineclassifygo-allow-smuggling-content-at-c_i--0).

Honest executors, gateways, and challengers must agree on `c_i` for each finished SSE event. Signing, live recount, evidence `CountMismatch`, and (where applicable) stream/`[DONE]` detection call **this** grammar — not a private copy.

## One finished event

An event is the bytes from the previous blank line through the next shared terminator (`sseframe.IndexEventEnd`). Classification runs on the event’s `data: ` lines (prefix `data: ` with a space). Other SSE fields (`:`, `event:`, …) do not change `c_i`.

## `c_i` (content token)

| Kind | `c_i` | When |
| --- | --- | --- |
| **Content** | **1** | Non-empty `content` / `reasoning` / `reasoning_content`, or a non-empty `tool_calls` array; **or** a `data:` payload that is not a JSON object starting with `{` (after JSON whitespace only) — including junk and top-level `NaN` / `Infinity` / `null` (**R2**) |
| **Terminal** | 0 | Exact payload `[DONE]` (no trim), or a present non-falsy `error` / `"object":"error"`, **and** no Content line was already seen in this event |
| **Protocol** | 0 | JSON object with top-level `devshard_receipt` / `devshard_meta`, or choices-less non-error JSON, when not Content |
| **Finish** | 0 | `finish_reason` or `usage` without Content (held with `[DONE]` on the wire) |
| **Ignore** | 0 | Role-only / empty delta / comments — stay on the wire for the served hash |

**Multi-line events.** Content **wins** over a later `[DONE]` or `error` in the same event. `[DONE]` / `error` do **not** stop scanning remaining `data:` lines for content. Flags `Done` / `Failed` may still be set.

**Whitespace.** `[DONE]` is an **exact** match after `data: ` (same as live `handleSSELine` and `ReceivedResponseHasher`). Line terminators are LF or CRLF: a trailing `\r` before `\n` is part of the terminator, not the payload. Only SP/HT/LF/CR are stripped before requiring `{` for JSON. Form-feed / NBSP-padded “`[DONE]`” is **not** terminal.

**Live forward.** After an exact `data: [DONE]` event has been observed, further inference `data:` lines are **not** forwarded to the client. Protocol envelopes (`devshard_receipt` / `devshard_meta`, including the mempool tail after `[DONE]`) are still drained and applied.

## Call sites (must use `sseclass`)

| Caller | Use |
| --- | --- |
| Executor `ChatFrameSink` / `ChatFrameSigner` | schedule `c_i`, SignEvery |
| `ChatFrameVerifier` / `ContentTokens` / evidence | live recount + `CountMismatch` |
| `HTTPClient.handleSSELine` | exact `[DONE]`; stop forward after done |
| Gateway engine | `FinishReason` as `json.RawMessage`; `JSONArrayHasElements` from `sseclass` |

## Tests

Golden vectors for the four H3 smuggling classes live in `gatewayprotocol/sseclass` and transport classifier tests: multi-line content+`[DONE]`, padded `[DONE]` / odd whitespace, top-level non-finite / `null`, and type-mismatched `object` / `finish_reason`.
