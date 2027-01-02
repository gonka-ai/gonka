# gossip

Gossip spreads awareness of applied nonces, host signatures and stale transactions across the hosts of a session, and lets a host that missed diffs catch up without the user.

## Channels

- Nonce gossip goes to a few random peers (10 by default). After a successful request a host sends the nonce, state hash, signature and slot. A peer that sees a nonce for the first time records it, forwards it to its own random peers, and keeps the signature if it has applied that nonce.
- Transaction gossip goes to every peer, because stale transactions are rare and critical. Each peer is sent a given transaction once. A send that fails is queued per peer and retried every two seconds. The retry queue holds 10000 entries per peer and an overflow is refilled from the mempool. Delivered entries of the per-peer set of sent transactions can be pruned after finalization; forgetting one costs at most a redundant send. A transaction larger than the wire limit is dropped with a warning, and batches are cut to the wire limit and the transaction count limit of a peer message.

A seen nonce that stays older than the stale time (120 seconds) is re-sent once, on a 30-second loop.

## Equivocation

Two different state hashes for one nonce mean a host computed a divergent state; the notification is rejected with an error and the conflict is logged. The seen map is pruned after finalization, keeping a margin of 100 nonces for late equivocation evidence.

## Accept window

A gossiped nonce more than 4096 past the host's last applied nonce is dropped: it is not stored, does not raise the recovery target and is not forwarded. A host that far behind catches up through its own requests. This bounds the memory and work a peer can cause with an announced number.

## Recovery

Every 60 seconds, a host whose highest seen nonce is past its last applied one, and that has had no user request for 60 seconds, fetches the missing diffs from a peer, applies them (which verifies the user signatures), signs each nonce and gossips its own signatures.

- One attempt covers at most 4096 nonces past the applied nonce, fixed when it starts; a later announcement does not extend it.
- Diffs arrive one nonce window at a time, in ascending order, at most eight windows per tick. The resume point is saved, so the next tick continues. An empty window advances it; a failed page leaves it at the first nonce that was not applied.
- Each applied page is published (signatures recorded and gossiped) before the next one is fetched.
- Reaching the end of an attempt counts as activity, so the same gap is retried only after the recovery delay.

`NonceStatus` returns clones of the stored hash and signature, so a caller cannot change the record through them. `Stop` may be called more than once and without a prior `Start`.
