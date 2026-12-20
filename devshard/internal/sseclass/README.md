# `sseclass` — one content-token class for a finished SSE event

## What it owns

- `Classify` / `FoldLine`: the `c_i` grammar for a finished SSE event. A content token is 0 or 1.
- `ReplaceNonFiniteNumbers`: `NaN`, `Infinity`, and `-Infinity` outside strings become `null`, so a host bareword and the gateway recount decode the same payload.
- `OpensAsJSONObject`: after JSON whitespace (`SP` / `HT` / `LF` / `CR`), the first byte is `{`. `Classify`, the race, and the client rewriter share this check.
- `StreamLine`: a reduced stand-in for a line that arrives in pieces, without retaining the whole line. It matches `FoldLine` while the JSON outside strings stays within 64 KiB. Past that cap the stand-in is `data: x` (`c_i = 0`). The sink uses it only for a newline-free line it has dropped; the residual is in the spec.
- `vocabulary.go`: `Kind` and its values, `DataPrefix`, the SSE field names `data:` / `event:` / `id:` / `retry:` / `:`, `[DONE]`, the protocol-envelope keys, the JSON spellings of `null` / `""` / `false` / `error`, and the non-finite barewords. The field names live in `common/ssedata`.
- `CutDataPayload`: a line that starts with `data:`, with one optional space after the colon stripped. The cut lives in `common/ssedata`; `sseclass` and `completionapi` wrap it. `FoldLine`, the gateway filters, and live `handleSSELine` share that rule. Writers still emit `DataPrefix`.

`TrimJSONLeft` strips leading `SP` / `HT` / `LF` / `CR`. `TrimJSONSpace` strips both ends. Form-feed and other Unicode spaces stay, unlike `bytes.TrimSpace`. Decode helpers trim both ends with `TrimJSONSpace`. `[DONE]` is an exact match with no trim. Content wins over a later `[DONE]` or error in the same event, and a later `[DONE]` does not stop the remaining `data:` lines from being scanned. Empty `tool_calls` (`[]`, `[null]`, `[{}]`) are not a content token. `Finish` is `finish_reason` or `usage` with no content token.

`streamStringKeep` copies the first 64 raw bytes of each JSON string into the stand-in, which is enough to tell an empty string from a non-empty one and to keep the short keys that decide the class. `streamStructCap` bounds the reduced line at 64 KiB of bytes outside string values. Past that cap `Fold` classifies `streamIgnoreLine` (`data: x`). A `\u` escape keeps `unicodeEscapeDigits` (4) hex digits. A long string stays under the cap; many small keys can still exceed it. The residual is in the spec.

## Who calls it

The host signer and the gateway verifier both call it, so a signed count and a live recount use one grammar. The spec is [sse-event-token-classification.md](../../docs/sse-event-token-classification.md).

## Imports

`common/ssedata`, `devshard/internal/jsonshape`, and `github.com/goccy/go-json`.
