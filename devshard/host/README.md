# host

The per-escrow host: it applies the user's diffs, signs state, signs executor receipts, runs and validates inferences, persists the journal and answers other hosts.

## What lives here

- Request handling: apply the new diffs, answer heartbeats, sign the receipt and the state, queue validation work. Execution is returned to the caller.
- The diff writer: one applier per host that batches, persists first, then commits, and heals gaps from storage.
- The mempool of transactions the user has not sequenced yet, with recovery gossip for finishes.
- Height-sync duties: acks, repair probes and close-ready arming.
- Timeout verification: refused, execution and error-miss votes.

## Before changing code here

Authorization comes from applied state, never from bytes in a request, and anything the host signs must stay byte-identical to what `state` verifies. Read the document for the area you edit:

| Area | Document |
|---|---|
| Requests, receipts, execution, mempool, height-sync duties, validation and leases | [host.md](../docs/host.md) |
| Diff writer, persistence, gaps, snapshots, challenge claims and pages | [host-diff-writer.md](../docs/host-diff-writer.md) |
| Refused, execution and error-miss votes | [host-timeout-verification.md](../docs/host-timeout-verification.md) |
| Rules diffs are applied under | [state-machine.md](../docs/state-machine.md) |

The default execution budget is listed in [types/README.md](../types/README.md#session-configuration).
