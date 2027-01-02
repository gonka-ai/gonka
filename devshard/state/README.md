# state

The deterministic state machine of a devshard session. The gateway uses it to compose diffs and the hosts use it to verify and apply them, so every rule here has to give every replica the same answer from the same diffs.

## What lives here

- Applying diffs: a diff applies whole or not at all, through a journal of inverse writes. Persist-first callers validate, store, then commit.
- Composing diffs: a best-effort variant that drops transactions which fail, with checks on host stamps that only the composer can make.
- Transaction rules for starts, confirms, finishes, validations, votes and timeouts, and who may sign for a slot.
- The height floor and the block-time clocks read from it.
- The state root, sealing of inferences, finalization and settlement.
- The set of inferences this host still owes a validation for, which is host-local and outside the state root.

## Before changing code here

No accept or reject decision on apply may depend on the local header map, the wall clock or the gateway's polled tip, and anything that feeds the state root is consensus. Read the document for the area you edit:

| Area | Document |
|---|---|
| Apply, journal, persist-first, compose, transaction rules, signers, settlement, locks | [state-machine.md](../docs/state-machine.md) |
| Root layout, live set, sealing, sealed index, mismatch report | [state-root.md](../docs/state-root.md) |
| Height floor, clocks, stamp checks, log plane, restore | [height-floor.md](../docs/height-floor.md) |
| When an inference is sealed | [inference-lifecycle.md](../docs/inference-lifecycle.md#4-seal-triggers--when-an-inference-leaves-live-ram) |
| Warm keys and signature verification | [signature-verification.md](../docs/signature-verification.md) |

The stamp rules that depend on the protocol version are in [types/README.md](../types/README.md#protocol-version).
