# hostevents

The single `GetHostEvents` long-poll of a process, shared by `devshardd` and the gateway. It delivers escrow events, block headers, escrow load and warm-key log entries.

## Subscribed kinds

Blocks and warm keys are always subscribed; the escrow kinds only when the process includes them (the gateway does not). Maintenance events are never requested. The escrow load snapshot replaces the load map on every successful response, including an unchanged timeout; idle escrows are already omitted by dapi and an empty snapshot blanks the map.

## Delivery and recovery

A failed sink call redelivers from that event, up to `MaxDispatchAttempts` (10), then skips it so one wedged escrow cannot stall the stream. Locally active sessions are checked against the chain, and settled ones finalized, at loop start, when dapi lacks the RPC (`Unimplemented`, which keeps the loop running on fallbacks), after a skipped event and on `needs_reset`; escrows whose created event was lost are not warmed by this sweep.

## Blocks

The poller writes dapi `BLOCK` events into the [header-time map](../chainoracle/blocks/headertime/README.md). `devshardd` writes them as verified because the dapi is its own; a gateway trusts them only when the Comet seed failed and `NODE_MANAGER_ADDR` is set, and otherwise verifies them, walking pending pages down from a trusted header. A header that fails verification suppresses dapi blocks for 5 minutes while warm-key and escrow events still apply. In `devshardd`, holes in the feed are filled by header-only chain reads in batches of 20. The epoch floor follows `BLOCK` payloads.

With no high-water mark and no floor, a poller started at head asks for events after head; otherwise it would replay the oldest retained events. The gateway does this whenever `NODE_MANAGER_ADDR` is set, which also names a dapi its operator trusts for warm-key events; unset, dapi is never contacted.

## Warm keys

Warm-key entries arrive from dapi and from the process Comet socket, which adds two queries to the subscription that already carries blocks. A replacement emits revoke and grant in one transaction, and expiry emits no event and is judged from the grant's expiry time. Applying is idempotent and an ended id stays ended, so the socket's entries are kept even while dapi is the live writer. Expiry attributes are Unix nanoseconds. A new Comet session dialed by the process, or a skipped block height, marks the copy incomplete, and the next read of a granter loads it from chain; the first height seen is not a gap.

In a test, read the copy by the granted ids rather than through `WarmKeyEntry`: for an absent id it falls through to a chain poll, which can hide a grant that arrives while the poll waits.
