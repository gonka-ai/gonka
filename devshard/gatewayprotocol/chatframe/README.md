# `chatframe` — join and sign-every on a chat stream

## What it owns

- `Schedule`: the join and sign-every a host applies to one inference's chat frames. `Unset` fields take the defaults. Both fields are then clamped to the caps. The gateway builds the schedule once when it commits the nonce; a host that receives it applies the same numbers when it joins and signs.

## How the gateway uses it

When a request enables chat frames, the registry fills join and sign-every from the frozen session (client request headers are ignored; D2, 2026-12-12), then stores `Schedule` on the inference params. Disabled requests carry no schedule.

## What it does not own

Whether a request enables frames or signatures. The process switch and sample (client chat-frame headers are ignored; D2, 2026-12-12). The signed message, the event-hash chain, and the content-token classifier (`c_i`) — those stay on the host transport / [`sseclass`](../sseclass) ([spec](../../docs/sse-event-token-classification.md); H3).

## Imports

`devshard/host` and `devshard/types`.
