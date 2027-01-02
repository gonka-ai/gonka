# `probe` — the token budget of a probe

## What it owns

- `MaxTokens`: the output reservation of a probe, the smallest the host's state machine accepts.
- `Params`: the params of a probe for a model and a start time, declaring the prompt's byte length as the input length.

Rules and edge cases: [probe budget](../../docs/gateway-protocol-library.md#probe-budget).

## What it does not own

The probe prompt, when a probe or a ghost burn is sent, and how it is settled.

## Imports

`devshard/state`, `devshard/user` and the standard library.
