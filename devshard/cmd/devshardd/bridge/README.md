# devshardd bridge

The mainnet bridge of `devshardd`: chain queries, dispute submission and event dispatch.

## Escrow cache fallback

The caching bridge wraps only `GetEscrow`: it asks the chain first and, if that fails, serves the `escrow_cache` row written by the host-event warm-up. A row is refreshed only by an escrow-created event and deleted on settlement, so one older than `DefaultEscrowCacheTTL` is refused as possibly out of date. Rows without a cache time are always stale. The session, bind and payload-authorization lookups read through the cache; settlement checks use the live bridge.

## Escrow events

The websocket escrow-created event does not carry the escrow's terms, so the escrow is fetched once and handed to the warm-up handler, without creating a session. Participant lookups are bounded at 10s because the interface takes no context, and are cached for a minute.

## Warm keys

The bridge keeps the host's copy of the chain's warm-key log, fed by the process Comet socket and also by dapi when it lists warm keys. A granter's copy older than `HostWarmKeyRefresh` (10 minutes) is reloaded in the background on access, which only bounds staleness when events are lost.

Two checks exist on purpose: `VerifyWarmKey` is local admission (transport membership, unbound payload fetches, repair) and honours expiry, while `ConsensusWarmKey` answers from the log alone and ignores expiry.
