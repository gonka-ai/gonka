# `settlementwire` — the settle message on the wire

## What it owns

`ToProto` maps the settlement message and settler address onto the generated `MsgSettleDevshardEscrow` for preflight validation. `Marshal` encodes that same mapping. The generated types encode `Validated`, `Finished` and `Assigned` as fields 7, 8 and 11 of each host-stats entry and omit zero-valued counters.

## What it does not own

The transaction around the message (the `Any` wrapper, body, auth info, sign doc), signing and broadcasting stay in `devshard/cmd/gateway/chain`; the create-escrow message too.

## The goldens

`testdata/` holds six base64 goldens: three whole messages (`settle_msg_full`, `settle_msg_empty_optional`, and `settle_msg_zero_scalars`, whose slot 0 and counters are zero) checked through `Marshal`, and two host-stats entries (`settlement_host_stats`, and `settlement_host_stats_validated_finished`, whose bytes were written out by hand from the field numbers) and one slot-signature entry checked through the package's mappings, all from the fixed inputs `marshal_test.go` repeats. `settle_msg_zero_scalars` is `Marshal`'s own output for that message, not an independent encoding. No generator writes them, so a golden here changes only by hand and with a reason.

## Imports

`devshard/gatewayprotocol/settlement`, `github.com/productscience/inference/x/inference/types` and the standard library. This package owns the mapping from gateway settlements to chain settlement types.
