# chainoracle

Where devshard processes get block headers and chain parameters from, plus the HTTP surface and the mock chain used in tests. Block header times and timeout decisions are in [headertime](blocks/headertime/README.md).

## Block oracles

A `BlockOracle` serves the latest header, a header by height and, for some producers, a proof.

| Package | Source | Use |
| ------- | ------ | --- |
| `blocks/tipcache` | Comet `NewBlock` observations | Live tip and the last 100 heights; never HTTP `/block/latest` or a block stream |
| `blocks/failover` | Comet cache, NodeManager, chain | The oracle hosts and the gateway use |
| `blocks/direct` | gRPC, then Comet RPC | Hash-only headers straight from the chain; the commit is empty, so strong proof is impossible |
| `blocks/client` | unary `GET /block/:height` and `/prove` | Consumer of the HTTP wire protocol |
| `blocks/verifier` | none | Header integrity checks |
| `blocks/observer`, `blocks/standalone` | fabricated | Mock chain for tests |

## Failover order

`Latest` serves the Comet cache only while the subscription is up and the last observation is younger than `CometMaxAge` (20s), then asks NodeManager `GetBlockHeader`, then the chain's latest block at most once per `ChainRefresh` (10s), reusing the last chain header inside that window. A failing NodeManager backs off from 1 to 5 minutes, and an `Unimplemented` one (an old dapi) is probed again after 5 minutes, so an upgrade is picked up without a restart.

`At` prefers the cached window, then the NodeManager, then the chain. A height above the known tip or `AtLookback` (100) or more below it returns a dummy header without a call, which L6 treats as still pending. Misses are cached for 5s, concurrent requests for one height share one call, and dummy headers are never cached. A single missing height does not put the whole NodeManager backend into backoff. The oracle is stale when a `Latest` was attempted and no backend can serve.

`Stale` details and debug output come from cached state and make no calls. `Legacy` is always false, since the tip no longer depends on dapi HTTP.

## Tip cache

Observations at or above the tip become the tip; older heights inside the window are kept for lookups without moving it or refreshing its age. `Remember` fills the window without ever moving the tip. The bootstrap wrapper serves the chain's latest block until the first `NewBlock` arrives; its subscription is cache-only. One WebSocket client subscribes to `NewBlock` and any extra queries such as the warm-key ones, so warm-key handlers see the same deliveries.

## HTTP client and server

The unary client returns a dummy header when `/block/:height` does not exist (an old dapi), so L6 stays quiet; a `501` on prove is not such a miss. The dial-time SSRF guard belongs to the default transport, so a caller that injects its own `HTTPClient` supplies the guard itself. Without a verifier it trusts the producer, which is right for hosts and the gateway; auditors should set one.

The server mounts block lookup and the `/versions` route that `versiond` polls. It can omit `/block/*` to stand in for an old dapi.

## Verification

A verifier is bound to a chain id and a pinned validator set. A header must match the chain id, every commit signature must recover to a pinned validator over the canonical digest, and the verified power must be strictly more than two thirds. `ErrStale` (a height at or below the last verified one) is ordering, not an integrity failure.

## Mock chain

`blocks/observer` here is a testenv mock; production Comet observation lives in `common/chainoracle/blocks/observer`. The mock fabricates multi-signed headers: the same seed and validators give byte-identical headers. Each block drops a deterministic subset of signatures, to exercise the partial-quorum path, while keeping strictly more than three quarters of the power, which is stricter than the verifier's rule to leave headroom. With one to three equal validators everything signs. Its proof binds path and height to the app hash and is not a real state proof. A subscriber first catches up and only then receives live headers; a slow one is dropped.

`standalone` wires the mock observer and the server into one HTTP service. It is used only by its own tests.

## Chain parameters

`params` is the NodeManager gRPC stand-in for parameter long-polls and ML node acquisition in testenv. Its cached source refreshes from chain and wakes waiters when a refresh or set advances `params_block_height`, or when a block or revision changes lane-C content or the epoch (a revision also wakes them by advancing the height). A refresh or set that does not advance replaces fields in place, and an unchanged block or revision is ignored. The ML pool is read from `MOCK_ML_NODES` (`id=url,...`) or `MOCK_ML_ENDPOINT`; releasing an unknown lock is a logged no-op.
