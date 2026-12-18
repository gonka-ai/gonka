# `sseclass` — one content-token class for a finished SSE event

## What it owns

- `Classify` / `FoldLine`: the `c_i` grammar for a finished SSE event. A content token is 0 or 1.
- `StreamLine`: the same class for a line that arrives in pieces, without retaining the whole line.

## Who calls it

The host signer and the gateway verifier both call it, so a signed count and a live recount use one grammar. The spec is [sse-event-token-classification.md](../../docs/sse-event-token-classification.md).

## Imports

`devshard/internal/jsonshape` and `github.com/goccy/go-json`.
