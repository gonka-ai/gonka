# bridge

The boundary between devshard and the mainnet chain: the queries a session needs (escrow, host information, warm-key grants), the notifications the chain sends in, and the actions devshard sends out. The gRPC implementation answers queries only; notifications and actions report that they are not implemented. The host binary does not use it: it has its own chain bridge in `cmd/devshardd/bridge`.

## Escrows and groups

Gateway and hosts map the on-chain escrow row onto bind-time escrow information through one function, so the session configuration, timeouts included, cannot differ between them. The group is built from the slots stored on the escrow, with no re-derivation. The model identifier is used by the gateway to pick a runtime and ignored by hosts at bind. The epoch index is the key storage partitions and prunes by.

## Errors and retries

A transport failure (a dial error, an unknown or internal status) is reported as "chain unavailable", which session creation on demand maps to HTTP 503 so the client can retry. "Not found" stays "escrow not found", and other application errors pass through.

A request for a missing session that would query the chain can be refused because the peer, the process or the origin address (capped by versiond, not here) has used up its budget of unknown-escrow lookups. The budget stops random escrow identifiers from becoming a query flood. The first bind of an escrow the peer is eligible for, as creator or slot member, refunds the charge, and so does a lookup that finds the chain unavailable for a creator this host already knows.

## Calls that cannot be cancelled

Bridge lookups take no context, so a caller cannot cancel one. A host information lookup is bounded at 10 seconds. Paths that must not hang, such as startup recovery and the host-events loop, ask whether an escrow is settled through a helper with its own time budget. It answers yes only on a positive result; a timeout, a failure or a missing bridge answers no with an error, so the caller fails open and keeps serving work it has already bound.

## Host information cache

A host's inference URL is cached for one minute: long enough to absorb the fan-out of recovery and binding, short enough to follow an operator moving the host. "Participant not found" is cached too, so a bad address cannot hammer the query path. Transient errors are not cached. Concurrent misses for one address share one chain query.

## Warm keys

The chain's warm-key log copy lives in this package. Its rules are in [signature-verification.md](../docs/signature-verification.md#the-warm-key-log-copy).

## gRPC bridge

The gateway builds this bridge from its chain client and so inherits that client's CometBFT RPC query fallback. A constructor from a URL dials gRPC only; it exists for tests, where a silent fallback would hide the failure under test. The caller must not close that connection while the bridge is in use.
