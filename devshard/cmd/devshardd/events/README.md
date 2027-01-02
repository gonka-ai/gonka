# devshardd chain events

A CometBFT WebSocket listener that dispatches escrow-created, escrow-settled, new-block and warm-key events to registered handlers and reconnects on failure.

## Subscriptions

CometBFT's client keeps one channel per query, so a second subscribe for the same query would silently drop the first handler. Handlers on one query therefore share one subscription and one parse, and run in registration order. All registrations must happen before `Start`.

`NewBlock` and the escrow queries are subscribed before the warm-key queries. If sending a warm-key subscription fails it is logged and skipped, and a failed block or escrow send ends the attempt; a refusal from the server arrives later, and the CometBFT client only logs it and resubscribes.

## Block events

The new-block event carries height, hash, header time and chain id, so height-sync uses this feed as its tip and needs no block HTTP endpoint. A grant's expiry is not a chain event: nothing is emitted when the time passes, so readers judge it from the grant's `expires_at`.
