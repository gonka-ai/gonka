# `settlementwire` — the settle message on the wire

## What it owns

`Marshal` maps a `settlement.Message` and the settler's address onto the chain's generated `MsgSettleDevshardEscrow`. Host-stats entries use the generated type, including `validated = 7`, `finished = 8` and `assigned_inferences = 9`. Zero-valued counters are omitted. The entire message uses generated protobuf encoding, retaining the existing wire goldens.

The chain selects the hash and accounting rules by the signed protocol tag; see [inference accounting](../../docs/inference-accounting.md). The new fields do not change legacy settlement hashes when omitted.

## What it does not own

The transaction around the message (the `Any` wrapper, body, auth info, sign doc), signing and broadcasting stay in `devshard/cmd/gateway/chain`; the create-escrow message too.

## The goldens

`testdata/` holds six base64 goldens: three whole messages (`settle_msg_full`, `settle_msg_empty_optional`, and `settle_msg_zero_scalars`, whose slot 0 and counters are zero) checked through `Marshal`, and two host-stats entries (`settlement_host_stats`, and `settlement_host_stats_validated_finished`, whose bytes were written out by hand from the field numbers) and one slot-signature entry checked through the package's mappings, all from the fixed inputs `marshal_test.go` repeats. `settle_msg_zero_scalars` is `Marshal`'s own output for that message, not an independent encoding. No generator writes them, so a golden here changes only by hand and with a reason.

## Imports

`devshard/gatewayprotocol/settlement`, `github.com/productscience/inference/x/inference/types`, and the standard library. It is the one package in the tree that imports chain types.
