# `chatframe` — join and sign-every on a chat stream

## What it owns

- `Schedule`: the join and sign-every a host applies to one inference's chat frames.
- The defaults, caps and the `Unset` sentinel in `vocabulary.go`, aliases of the `devshard/types` constants.

Rules and edge cases: [chat frame schedule](../../docs/gateway-protocol-library.md#chat-frame-schedule).

## What it does not own

Whether a request enables frames or signatures, the signed message, the event-hash chain and the content-token classifier, which stay on the host transport and [`sseclass`](../../internal/sseclass).

## Imports

`devshard/host` and `devshard/types`.
