# Public server

This package is the API node's participant-facing HTTP server. The section below is for anyone who adds a route to it or changes how its routes query the chain.

## Chain gate

The chain gate (`chain_gate.go`) limits how many requests may query the chain node at once, so that a burst of public reads cannot occupy the node. A gated request takes a slot before its handler runs and gives it back when the response starts. It waits up to 2 seconds for a slot, with at most 256 requests waiting per gate, and is otherwise answered 503 `chain queries busy`.

| Limit | Chain reads at once | What it covers |
| --- | --- | --- |
| `chainReads` | 16 | gated routes, for callers that come through the proxy |
| `localChainReads` | 16 | the same routes, for a private or loopback peer without the `X-Real-IP` header (`isLocalCaller`) |
| `inferenceReads` | 8 | the inference lookup behind `GET /v1/inference/payloads` |
| shared reads in `common/queryapi` | 11 | the two participants routes in `ungatedRoutes`: 1 load for all participants, 1 for the current epoch, 8 for numbered epochs, 1 for the current epoch number |

The limits add up: callers that come through the proxy can cause up to 27 chain reads at once on the gated and the participants routes together. A new or larger limit adds to the load on the node.

`ungatedRoutes` lists the `GET` routes of `common/queryapi` that take no slot. A route belongs there only if it never queries the chain (`/v1/status`) or queries it only inside a shared read (`sharedRead`), which has slots of its own. Callers of a shared read can wait up to 20 seconds for a load that another caller started, and with a gate slot each they would shut out the gated routes. How many callers wait there is limited only per client, by the proxy. Nothing checks the list against the handlers, so a direct chain query added to a listed route is not limited. Every `POST` route of `common/queryapi` is gated, and `isLocalCaller` has no effect on an ungated route.

A slot held for a minute is freed for the next request, and the log says `Chain query is hung, slot released`. A gate does this for at most 64 requests that are still running. Past that, a hung request keeps its slot and nothing is logged.
