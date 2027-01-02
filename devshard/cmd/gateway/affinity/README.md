# `affinity` — which host holds a conversation's prefix

The `affinity` package remembers which participant last won each conversation, so its next turn can be sent back to the host whose prefix cache holds it. Read this before you change how a conversation is keyed, pinned or counted. What a caller sees is in [`docs/routing.md`](../docs/routing.md), "Host affinity"; the bounds and their measurements are in [gateway-prefix-affinity.md](../../../docs/proposals/gateway-prefix-affinity.md).

## Keys

- `Key` names one conversation within one caller's namespace. It is a digest, so no client string is kept. `KeyFor` derives it from the client's `prompt_cache_key` when it sent one, else from the leading messages, always under the caller's own namespace and the model; a request with neither gets `NoKey`.
- `NewSession` mints the session key for a client that sent none: `crypto/rand.Text`, at least 128 bits.
- `Key.Hex` is the key as a host is told it: the digest in hex, never a client string.

## The tracker

`Tracker` maps a key to the participant that last won it, newest first, within the bounds of `Limits`. Every limit is read on every use, so a change reaches a running tracker. `ShareCap` is a percentage of a participant's slot share of the pins. `MinCachedTokens` is the expected cached prefix below which a hit is not worth burning nonces for, and 0 turns it off. `Weights` answers how many slots each participant holds in the groups the gateway routes over, read-only; without weights the share cap is not applied.

- `Lookup` answers the participant that last won the key, and what it found as a `Status`: `StatusHit`, `StatusNew`, `StatusExpired`, `StatusPinAged`, `StatusShareCapped` or `StatusBelowMinCached`. With no host to give it answers `NoParticipant`. A pin that is expired, aged out or a share-capped marker is dropped on the way.
- `Session` answers the session key issued with the key's last win, `NoSession` when it holds none. It leaves an expired pin for `Lookup` to count.
- `Record` makes the participant the key's last winner and remembers the prompt it won with, unless that would take it past its share, and sheds what has expired or no longer fits. A win by another participant is ignored while the pin is live, not capped and holds a longer cached prefix of at least `MinCachedTokens`. A record with `NoSession` keeps the session key the pin already holds.
- `Alias` gives the pin a key holds a second name, and drops any pin that name held by itself.
- `Len` is the number of keys held, aliases included.

An `Exception` is why a request was dispatched without the host guarantee; `ExceptionNone` is a request that kept it or never had a key.

## Rules to keep

- One conversation is one pin, however many names reach it. The share cap counts pins; `affinity_max_entries` bounds keys, except that the newest pin is never shed for that bound alone, so a bound smaller than one pin's names still holds it. Removing a pin removes every name it has, and a re-pin carries every name over, so a pin is never counted twice or left unreachable by one of its names.
- Only a pin that is not capped is counted in a participant's share.
