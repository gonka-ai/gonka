# chainoracle — block oracles, verification and the mock chain

`devshard/chainoracle` is where devshard processes get block headers and chain parameters, plus the HTTP surface and the mock chain used in tests. This document records the rules a change can break. The header-time map and timeout decisions are in [header-time-map.md](./header-time-map.md).

A `BlockOracle` serves the latest header, a header by height and, for some producers, a proof.

| Package | Source | Use |
| --- | --- | --- |
| `blocks/tipcache` | Comet `NewBlock` observations | Live tip and the last 100 heights; never HTTP `/block/latest` or a block stream |
| `blocks/failover` | Comet cache, NodeManager, chain | The oracle hosts and the gateway use |
| `blocks/direct` | gRPC, then Comet RPC | Hash-only headers straight from the chain |
| `blocks/client` | unary `GET /block/:height` and `/prove` | Consumer of the HTTP wire protocol |
| `blocks/verifier` | none | Header integrity checks |
| `blocks/observer`, `blocks/standalone` | fabricated | Mock chain for tests |

Direct-chain headers have an empty commit, so they can never serve as a strong proof. `GetBlockByHeight` is not an ABCI query, so it does not use the chain client's query-fallback connection.

## Failover

### Order of sources for Latest

`Latest` serves the Comet cache only while `SetCometConnected(true)` holds and the last observation is younger than `CometMaxAge` (20s), then asks NodeManager `GetBlockHeader`, then the chain's latest block, reusing a successfully read chain header for `ChainRefresh` (10s). A failed chain read is not cached, and concurrent calls can each read the chain. HTTP `GET /block` is not used.

Keep: a new oracle starts disconnected, so a cached header is not served until the subscription reports up, and a dropped subscription must stop it being served. Failover judges age by `LastObservedAt`; the cache's own `Stale()` budget does not cut `Latest`.

### NodeManager backoff

A failing NodeManager backs off from 1 to 5 minutes, and an `Unimplemented` one (an old dapi) is probed again after 5 minutes, so an upgrade is picked up without a restart. A not-found, dummy or wrong-height NodeManager answer for one `At` does not put the backend into backoff; `At` then tries the chain and caches a miss for that height only if that yields nothing either. Transport failure and `Unimplemented` do back off.

Test (a wrong-height answer does not back off `Latest`): `TestOracle_AtNotFoundDoesNotBackoffLatest`.

### Heights At will fetch

`At` prefers the cached window, then the NodeManager, then the chain. A height above the known tip or `AtLookback` (100, the size of the cached window) or more below it returns a dummy header without a call. Misses are cached for 5s, concurrent requests for one height share one call, and dummy headers are never cached.

### Staleness and debug

The oracle is stale when the last `Latest` failed and there is neither a fresh Comet observation nor a chain header younger than `ChainRefresh`. `StaleDetails` reads cached state and must make no RPC, because it runs inside debug logging. `Legacy` is always false, since the tip no longer depends on dapi HTTP.

## Tip cache

Observations at or above the tip become the tip; older heights inside the window are kept for `At` without moving it or refreshing its age. `Remember` fills the window and never moves the tip or its freshness: only `Observe` does. The bootstrap wrapper serves the chain's latest block until the first `NewBlock` arrives; its subscription is cache-only.

One WebSocket client subscribes to `NewBlock` first and then any extra queries such as the warm-key ones, with duplicates and empties dropped, so warm-key handlers see the same deliveries. Subscribers of the cache and of the mock have a bounded buffer (16); a slow one is dropped, never waited for.

## HTTP client and server

The unary client returns a dummy header when the `/block/:height` route does not exist (an old dapi); a `501` on prove is not such a miss. The dial-time SSRF guard belongs to the default transport, so a caller that injects its own `HTTPClient` must supply the guard with it. The verifier checks the producer's headers; auditors set one.

The server mounts block lookup and the `/versions` route that `versiond` polls. It can omit `/block/*` to stand in for an old dapi.

## Verification

A verifier is bound to a chain id and a pinned validator set. A header must match the chain id, every commit signature must recover to a pinned validator over the canonical digest, and the verified power must be strictly more than two thirds of the pinned total. `ErrStale` (a height at or below the last verified one, when the caller passes one) is ordering, not an integrity failure. The same verifier runs in producer and consumer.

## Mock chain

`blocks/observer` here is a testenv mock; production Comet observation lives in `common/chainoracle/blocks/observer`, so that dapi does not compile signing.

- The same seed and validators give byte-identical headers, including which signatures are dropped and the block-time jitter. Signatures keep the configured validator order.
- Each block drops a deterministic subset of signatures to exercise the partial-quorum path, while keeping strictly more than three quarters of the power. That is stricter than the verifier's rule, to leave headroom. With one to three equal validators everything signs, and a validator whose removal would break the floor is never dropped.
- The proof binds path and height to the app hash and is not a real state proof.
- A subscriber first replays history and only then receives live headers. The switch to live happens under the same lock as the last catch-up read, so a block produced in between is neither lost nor reordered. The `Subscribe` goroutine is the only closer of its channel; fan-out and `Close` only cancel.

`standalone` wires the mock observer and the server into one HTTP service, used only by its own tests. `Run` receives from each of its two goroutine error channels exactly once; receiving an already-consumed one again blocks forever.

Tests: `TestMockObserver_MultiValidator_QuorumFloor`, `TestMockObserver_PowerWeighted_HeavyAlwaysSigns`, `TestMockObserver_Subscribe_CatchUpThenLiveMonotonic`, `TestService_RunReturnsOnContextCancel`.

## Chain parameters

`params` is the NodeManager gRPC stand-in for parameter long-polls and ML node acquisition in testenv. Its cached source refreshes from chain and wakes waiters when a refresh or set advances `params_block_height`, or when a block or revision changes lane-C content or the epoch (a revision also wakes them by advancing the height). A refresh or set that does not advance replaces fields in place, and an unchanged block or revision is ignored. The ML pool is read from `MOCK_ML_NODES` (`id=url,...`) or `MOCK_ML_ENDPOINT`; releasing an unknown lock is a logged no-op.
