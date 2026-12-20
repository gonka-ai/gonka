# `sseclass` — one content-token class for a finished SSE event

## What it owns

- `Classify` / `FoldLine`: the `c_i` grammar for a finished SSE event. A content token is 0 or 1.
- `ReplaceNonFiniteNumbers`: `NaN`, `Infinity`, and `-Infinity` outside strings become `null`, so a host bareword and the gateway recount decode the same payload.
- `OpensAsJSONObject`: after JSON whitespace (`SP` / `HT` / `LF` / `CR`), the first byte is `{`. `Classify`, the race, and the client rewriter share this check.
- `StreamLine`: a reduced stand-in for a line that arrives in pieces, without retaining the whole line. It matches `FoldLine` while the JSON outside strings stays within 64 KiB. Past that cap the stand-in is `data: x` (`c_i = 0`). The sink uses it only for a newline-free line it has dropped; the residual is in the spec.

## Who calls it

The host signer and the gateway verifier both call it, so a signed count and a live recount use one grammar. The spec is [sse-event-token-classification.md](../../docs/sse-event-token-classification.md).

## Imports

`devshard/internal/jsonshape` and `github.com/goccy/go-json`.
