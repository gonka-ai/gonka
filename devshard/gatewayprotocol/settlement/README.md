# `settlement` — the settle message, its signatures and its root

## What it owns

- `Message`, `HostStat`, `SlotSignature`: the decoded settle payload.
- `NewFile`: the JSON settlement file the chain command reads.
- `Root` and `PresentStats`: the settlement state root.
- `HostStatsBySlot` and `SignaturesBySlot`: the slot order of the lists.
- `ChooseSignatures`: which signatures a settle posts.

Rules and edge cases: [settlement message and file](../../docs/gateway-protocol-library.md#settlement-message-and-file), [root and list order](../../docs/gateway-protocol-library.md#settlement-root-and-list-order), [choosing signatures](../../docs/gateway-protocol-library.md#choosing-signatures).

## What it does not own

Escrow-id parsing, collecting signatures, narrating a settlement the chain would refuse, and the wire encoding, which is [`settlementwire`](../settlementwire/README.md).

## Imports

`devshard/state`, `devshard/types` and the standard library.
