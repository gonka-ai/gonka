# `chatframe` — join and sign-every on a chat stream

## What it owns

- `Schedule`: the join and sign-every a host applies to one inference's chat frames. It calls `types.NormalizeChatFrameSchedule`, the same fill-and-clamp the session config and the host transport use. `Unset` fields take the defaults. Join is clamped to its cap. Sign-every is clamped to 11–4096: 11 is the fewest content tokens that keep a window of the shortest events inside the verifier's 512-byte cadence. The gateway builds the schedule once when it commits the nonce; a host that receives it applies the same numbers when it joins and signs.
- The defaults, caps and the `Unset` sentinel in `vocabulary.go`. They alias the constants of `devshard/types`, so a host that never imports this package applies the same numbers.

## How the gateway uses it

When a request enables chat frames, the registry fills join and sign-every from the frozen session (client request headers are ignored), then stores `Schedule` on the inference params. Disabled requests carry no schedule.

## What it does not own

Whether a request enables frames or signatures. The process switch and sample (client chat-frame headers are ignored). The signed message, the event-hash chain, and the content-token classifier (`c_i`) — those stay on the host transport / [`sseclass`](../../internal/sseclass) ([spec](../../docs/sse-event-token-classification.md)).

## Imports

`devshard/host` and `devshard/types`.
