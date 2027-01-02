# runtimeparams

The live view of operational governance parameters shared by the host binary and the gateway: a background provider fed by the dAPI long-poll or by chain polling. Consensus fields are not read from here; they come from the escrow row at bind. The flow and its configuration are described in [params-dataflow.md](../docs/params-dataflow.md). Environment variables prefixed `DEVSHARDD_` take precedence over their `DEVSHARD_` aliases. The `runtimeconfig` package only re-exports the common snapshot types.

`NewGRPCChainFetcher` uses the `common/chain` gRPC client, so that runtime params and bridge queries share one transport.
