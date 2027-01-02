# `settlementwire` — the settle message on the wire

## What it owns

`Marshal` maps the settlement message and settler address onto the generated `MsgSettleDevshardEscrow`. The goldens in `testdata/` pin the bytes.

Rules and edge cases: [settle message on the wire](../../docs/gateway-protocol-library.md#settle-message-on-the-wire).

## What it does not own

The transaction around the message, signing, broadcasting and the create-escrow message, which stay in `devshard/cmd/gateway/chain`.

## Imports

`devshard/gatewayprotocol/settlement`, `github.com/productscience/inference/x/inference/types` and the standard library. It is the one package in the tree that imports chain types.
