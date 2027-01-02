# mock-dapi

Stands in for dapi: the NodeManager gRPC service (runtime settings, ML node locks, the `GetHostEvents` feed, block headers), chainoracle HTTP routes, the gateway public-API stubs and `/testenv` fault proxies to mock-chain.

## Block feed and headers

Header lookups come from the mock chain, so a host asking for a height it never observed gets the hash and time its peers carry; heights above the tip are not found. With `OmitBlockRoutes` set it emulates a dapi without `/block/*`: `GetBlockHeader` and `ProveBlockPath` answer `Unimplemented`, `/healthz` and `/versions` stay, and failover skips it for `NMUnimplementedReprobe`.

`GetHostEvents` reads an append-only in-memory ring with the production cursor behaviour: bumping the generation starts a new one at the current tip with no rows below it, and stalling returns `Unavailable`. While the dapi client is stopped, heights that progress are not appended to its log although the `NewBlock` subscription keeps running.

## ML node pool

`MOCK_ML_NODE_HOSTS` binds nodes to hosts and `MOCK_DAPI_HOST_ADDRS` maps caller addresses (IPs or DNS names) to host ids, so that an ML fault lands on one participant as in production, where each participant's dapi owns its nodes. Names are resolved lazily because hosts start later with dynamic IPs; an unknown caller triggers a re-resolve at most one time a second per IP while it stays unmapped, and a name that fails keeps its previous addresses. A mapped caller with bound nodes draws only from them; every other caller shares the unbound nodes, or all nodes when none are unbound. `GET /testenv/host-stats` reports per-host counts, including unmapped callers.

## Tracing

The W3C propagator is installed even when export is off, so inbound `traceparent` reaches the acquire and release log lines, and gRPC spans continue the caller's trace. Logs default to JSON so the `stage` field is queryable in Loki, and the service name matches the compose label Alloy stamps.

## Gateway public API stubs

`gatewayphase` serves `/v1/epochs/latest` and current participants for the gateway's phase gate. By default it follows the mock chain's block height and epoch; a phase schedule (`MOCK_DAPI_PHASE_SCHEDULE`, `POST /testenv/phase`) overrides the phase, and `Inference` blocks nothing. Each participant gets one ML node with PoC weight 10,000,000, while a published participant group defaults to weight 1000 unless the scenario sets one. The gateway scales its token limits by weight, in tokens per 10,000 weight (`cmd/gateway/limits`).
