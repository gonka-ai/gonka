# `chatframe` — join and sign-every on a chat stream

## What it owns

- `Schedule`: the join and sign-every a host applies to one inference's chat frames. `Unset` fields take the defaults. Both fields are then clamped to the caps. The gateway builds the schedule once when it commits the nonce; a host that receives it applies the same numbers when it joins and signs.

## How the gateway uses it

When a request enables chat frames, the registry fills join from the session (or a request override other than `Unset`) and sign-every from the session, then stores `Schedule` on the inference params. Disabled requests carry no schedule.

## What it does not own

Whether a request enables frames or signatures. The request header and process sample. The signed message, the chunk-hash chain, and the token count — those stay on the host transport.

## Imports

`devshard/host` and `devshard/types`.
