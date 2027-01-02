# mock-dapi

Stands in for dapi: the NodeManager gRPC service (runtime settings, ML node locks, the `GetHostEvents` feed, block headers), chainoracle HTTP routes, the gateway public-API stubs and `/testenv` fault proxies to mock-chain.

Block feed, ML node pool, tracing and stub rules are in [testenv constraints](../../docs/testenv.md#mock-dapi).
