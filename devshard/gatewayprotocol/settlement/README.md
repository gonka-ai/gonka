# `settlement` — the settle message, its signatures and its root

## What it owns

- `Message`, `HostStat` and `SlotSignature` hold the decoded settlement payload. The signer supplies the settler address. `HostStat` includes `Validated`, `Finished` and `Assigned`, which the runtime includes in the host-stats hash.
- `NewFile` builds the JSON settlement file that `inferenced tx inference settle-devshard-escrow` reads. It writes the escrow ID as a decimal string, bytes as standard base64, and preserves list order. The optional host-stats counters `required_validations`, `completed_validations`, `validated`, `finished` and `assigned` are omitted when zero.
- `Root`: the settlement state root, `state.ComputeHostStatsHash` over the payload's host stats followed by `state.ComputeStateRootFromRestHash` in `types.PhaseSettlement` with the payload's rest hash, fees and version. It hashes the host stats exactly as given and never filters them, so a caller gets the root of the map it passed.
- `PresentStats`: a copy of a host-stats map without its nil entries.
- `HostStatsBySlot` and `SignaturesBySlot`: the two lists of the message in ascending slot order. `HostStatsBySlot` expects every entry to be non-nil.
- `ChooseSignatures` over a `SignatureSource`, which `*user.Session` satisfies: the signatures a settle posts, as `Signatures`. It posts the session's re-checked set (`SettlementSignatures`) when the re-check passes. When the re-check errors, it posts every signature the session holds at the nonce (`SignaturesAt`) when they cover at least the chain's quorum of slots, more than two thirds of them, and reports the shortfall beside them in `Shortfall`; below that it returns an error wrapping the shortfall and the settle posts nothing.

## How the gateway uses it

The gateway takes the signatures of its payload from `ChooseSignatures`, with the escrow's slot count from the snapshot's group, and narrates the shortfall of a set posted unchecked. It drops nil entries with `PresentStats` first, then takes the root, the host stats and the signatures of that copy; the chain recomputes the root over the host stats the transaction carries, so both must come from the same map. It lists its host stats and signatures with the two `BySlot` functions, so both lists go out in ascending slot order.

The chain needs signatures for more than two thirds of the escrow's slots. It checks every submitted signature against the slot address or a live grant at execution time. One invalid signature rejects the whole message. The failed transaction is fee-exempt and leaves the escrow unchanged. If the escrow never settles, pruning pays its group in full and the creator gets no refund.

The gateway first checks the signatures against its local root. A read-only session can consult historical grants during v7 recovery. The local payload check uses the bindings at the signed nonce, so a grant that ends before execution can still cause an on-chain rejection. A missing local root can also prevent a local check even though the chain can reconstruct the root from the payload.

If the checked signatures fall short, the gateway submits the signatures held for the nonce only when they cover the required number of slots. A rejected settlement can be retried.

The order of the host stats is protocol: the chain gives every host-stats entry its share of the fees and the remainder of the fees over the slot count one coin per entry in list order, so a fixed order is what makes the same payload pay the same validators every time the gateway builds it. The order of the signatures does not change what the chain accepts or pays, since it checks each signature on its own, refuses duplicates and counts the votes; the gateway sorts them as well, so the same payload always yields the same settle message.

## What it does not own

Escrow-id parsing, collecting signatures, narrating a settlement the chain would refuse, and the wire encoding, which is [`settlementwire`](../settlementwire/README.md).

## Imports

`devshard/state`, `devshard/types` and the standard library.
