# `streamevidence` — the evidence of an error stream

## What it owns

- `DataLines`: which lines of a read of SSE events are evidence.
- `IsDoneLine`: the `[DONE]` terminator.
- `Payload`: the response payload of an error-miss claim.
- `ProvesErrorMiss`: whether a payload proves the error.
- The envelope keys, in `vocabulary.go`.

Rules, edge cases and fixtures: [error stream evidence](../../docs/gateway-protocol-library.md#error-stream-evidence).

## What it does not own

The retainer and how much it holds, which error events count as terminal, and where the claim's Finish comes from.

## Imports

`common/completionapi` and the standard library.
