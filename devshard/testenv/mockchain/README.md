# mock-chain

The in-memory chain of the testenv stack: gRPC queries and tx service, a CometBFT RPC face and admin routes for fault injection, all over one shared store.

## gRPC face

- The per-address `unavailable` participant mode answers `DeadlineExceeded`, because `common/chain` reads `codes.Unavailable` as "gRPC down" and moves every query to CometBFT RPC for 30 minutes, and the mock serves no such queries there. The switches that fault all escrow or participant queries do answer `Unavailable`.
- Auth and bank queries and the tx service are registered only when the RPC face is wired. Every wallet can spend: the mock never refuses a transaction for money.
- `GetNodeInfo` answers the chain id as the network, which the gateway reads before signing anything.
- With RPC attached, blocks carry the same time and hash over gRPC as over CometBFT, so hosts reading either way stamp the same pair. Without it, `GetBlockByHeight` is unimplemented.

## Headers and epochs

Headers are fabricated and signed by one validator generated at start, so a light client that checks signatures accepts them. `NewBlock`, `/header`, `/commit`, `/validators` and `BlockchainInfo` share that chain; block intervals are deterministic with symmetric jitter. `/testenv/epoch` with `advance=true` fast-forwards blocks to the next PoC start before committing the transition, and every model snapshot is carried into the new epoch unless one is already set.

## Admin routes

`adminface` mutates the store for citest fault injection; `mock-dapi` proxies them when it runs as a separate process. Publishing params stamps `params_block_height`, a dedicated field, with the current tip, or with the previous value plus one when the tip is not higher. Escrow queries can be faulted or made to answer `found=false`, as a node behind the create height does. Each participant query mode (`ok`, `unavailable`, `absent`) is set per address; listing participants shows every seeded one regardless of mode, like the chain's active set, which only changes at an epoch boundary. A published participant group keeps everyone preserved unless the scenario names the set that leaves one out, and until published it stays empty.

`ledgerface` serves read-only views of committed transactions and escrows for load-test invariants. One message is admitted per transaction.

## Store

Setting grantees keeps the warm-key log in step: a new live grantee gets an entry at the current height, a removed one is ended, ids are assigned in a fixed order. Seeds that write grantees directly call the log sync. The seeded timeout clock is written on params and on every escrow, since the bridge binds escrow rows. The ledger lists transactions in commit order and identical bytes broadcast twice appear one time.
