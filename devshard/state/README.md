# state

The deterministic state machine of a devshard session. The gateway uses it to compose diffs and the hosts use it to verify and apply them, so every rule here has to give every replica the same answer from the same diffs. Sealing of inferences is described in [inference-lifecycle.md](../docs/inference-lifecycle.md), and who may sign for a slot in [signature-verification.md](../docs/signature-verification.md).

## Determinism

No accept or reject decision on apply depends on the local header map, the wall clock or the gateway's polled tip, because replicas differ in all three and a rejection based on them would split them on a signed diff. Apply reads the header map only to log. Checks that need local knowledge run where a transaction is composed or where challenge evidence is judged, and on apply they only log. Arithmetic that affects consensus uses integers, never floating point.

The one chain-dependent decision on apply is admitting an unbound warm key; its result is stored in state and travels with the diff as a warm-key delta, so replay needs no chain access.

## Applying a diff

A diff is accepted when the user signature is valid, its nonce is the next one, it holds at most one start (whose inference identifier equals the nonce) and at most one forced height-sync turn, the height floor is restored, the log-plane checks pass, every transaction applies, the balance covers the per-nonce fee in the active phase, and the computed state root equals the signed post-state root. Anything else undoes the whole diff, the nonce included. Each applied nonce is charged only in the active phase; the finalization request moves the phase before the charge.

Replaying a diff this node already accepted and stored relaxes only the policy checks that guard the creation of new work: such a diff is already part of a recorded root, and refusing it would only keep the node from starting.

Apply mutates the live maps in place and journals the inverse of every write, copying only the records and counters the diff touches. A rejected apply is undone from the journal.

## Persist-first

The order is validate, persist, commit. A trial apply records the post-state of every touched key, undoes itself and returns a handle; committing the handle redoes those writes without applying again. A commit is refused, with no change, when the live nonce already reached the handle's, which means another writer committed it first and the caller treats the diff as applied. A run of contiguous diffs can be trial-applied on top of each other; its handles are committed in order. Observability writes and height-sync marks made during a trial are buffered and flushed on commit, so a diff that never persisted leaves nothing behind.

The gateway composes with a best-effort variant that applies transactions one at a time and drops those that fail. Height-sync transactions that fail the log-plane checks are dropped too, so that a stale acknowledgement in the mempool cannot stall a heartbeat or abort the finalization rounds, and heartbeats and acknowledgements are skipped once finalization starts. A dropped confirm is logged as a warning, because it is queued once and its inference then stays pending; other drops are ordinary.

## Transaction rules

- A start reserves for at least one token; a smaller reservation would be refused by the executor and sit pending. Its executor is the group slot at the inference identifier modulo the group size. A start is not dated before the floor it copies, because the refusal deadline counts from it.
- A confirm may not be dated before the start. When the start carried no floor, the confirm may be stamped at the host's tip, which first raises the floor, or carry no stamp; otherwise it must name the floor's block or a newer one.
- A finish releases the unused reservation. Its cost is capped at the reservation.
- A repeated validation from one address is a no-op. While a challenge is open, a validation or vote counts all slots of the address toward the vote threshold, including a first-phase validation that arrives after the challenge opened.
- Timeout and validation-vote tallies count one vote per address, weighted by its slots.
- Validations, votes and finishes carry the escrow identifier, which blocks replay across sessions.

## Evidence checks

Verifiers and the gateway judge a confirm and a finish against a record with the same code apply uses, in apply order, so that evidence which passes could not then fail apply and leave a timeout that nothing can close. The check mutates nothing and binds no warm key. The gateway's variant never calls the chain, since it runs under the session lock.

Before queueing a finish, its proposer signature can be rejected from local state alone when the slot already has a warm binding or no resolver exists. Otherwise the decision is left to apply.

## Who may sign

The apply path accepts the slot's cold key, the slot's bound warm key, a sibling slot's binding for the same validator while this slot is unbound, and otherwise a warm key the resolver confirms, which is then bound. Read-only callers ask the same question without binding. A bound slot accepts only its own key: asking the chain there would admit a second granted key that apply then rejects.

## Height floor and clocks

Every height written to a diff must not be below the floor, the highest reference height stamped so far. Only host-signed first-party stamps raise it (an acknowledgement, a finish, the executor's confirm); the sequencer's legs are judged against it but do not move it. The floor never falls, including across a chain reorganization: parties carry the floor's value until the live branch passes it. The floor is folded only on apply, never at the transport edge, because two verifiers with different admission histories would otherwise judge later diffs differently. The protocol rules for these stamps are in [height-sync-errors-and-disputes.md](../docs/height-sync-errors-and-disputes.md).

The floor entry keeps the block time the claim carried. A header map row that disagrees is logged, on apply and when the poller later fills the height. Three clocks are read from it:

- The seal and settlement-drain clock is the carried time of the newest floor point at least four blocks behind the floor. While that point does not exist or has no time, auto-seal does not seal finished records.
- A timeout is judged against the carried time of the current floor.
- A pending inference is past its refusal proof window when the floor is past its refusal deadline plus the window. It is a function of journaled state only, so every verifier agrees.

No clock waits for a header map. The stored height-acknowledgement hash is compared with the local header map when composing: an acknowledgement that disagrees is left out and not retried, while a replica applying a committed diff records it and logs the disagreement. A missing row is not a mismatch.

## Composing checks on host stamps

These reject or omit only on the composing gateway or on challenge evidence, not on apply:

- A confirm or finish dated before the newest stored header, at or above that block, is rejected as backdated.
- A host stamp more than 10 blocks past the polled tip is omitted (a finish is omitted whole, because its stamp is inside the proposer signature), so a host cannot pin the floor far ahead of the chain.
- A host stamp dated more than 30 seconds ahead of the installed wall clock is rejected.

The stamp rules that depend on the protocol version are in [types/README.md](../types/README.md#protocol-version).

## Log plane and forced turns

Heartbeats and height acknowledgements are accepted while the session is active, after the log-plane checks. Those checks run on trial prefixes that may be dropped, so they only check warm keys; the binding is written when the transaction is applied. A forced height-sync turn that opens while one already covers the nonce is ignored.

## Restore

Restoring a state rebuilds the turn tracker and floor by replaying the journal page by page, on a private copy and outside the lock, and swaps state, tracker and floor in together. A snapshot's floor is installed only when the journal cannot be replayed. If the session has diffs and neither source works, restore fails, since an empty floor would disable the floor rule and split the escrow from replicas that rebuilt it. A floor that never folded the whole journal is left out of snapshots rather than written empty. Warm-key bindings are injected from stored deltas without overwriting existing ones.

## State root

The root is a hash over host statistics, fees, a rest hash, the protocol version and the phase. The rest hash covers balance, the inferences hash, warm keys and the height-sync turn fields. The chain recomputes the root with the phase fixed to settlement, which rejects any earlier state.

The inferences hash combines the sealed accumulator with a commitment to the live set: the sum, in the Ristretto255 group, of one point per live record (RFC 9380 hash-to-curve of the framed canonical entry). The hash-to-curve domain separation tag (`liveSetDST`) is part of consensus: changing it changes the root. The sum is order-independent and is updated as records change, so computing a root hashes no records. It relies on the canonical entry bytes kept beside each live record; every apply checks the ids it wrote, and restoring a snapshot audits the whole set.

The entry includes the wall-clock start and confirm times, which the legacy timeout clock reads, but not the carried stamp times: the root commits to stamp heights and hashes, so replicas whose header maps differ still agree.

Sealing folds a record into the accumulator as a hash of the previous value, the seal nonce, the identifier and the canonical bytes.

When a host rejects a post-state root it can return every input that went into its own root, and the gateway compares them with its view to name the one that diverged. Up to eight inference rows are carried; larger sets are represented by their hash and counts.

## Finalization and settlement

After the finalization request the session moves to settlement once the nonce is a group size past it. At that transition every live record is drained into the accumulator in identifier order, so the settlement payload carries no inference records. For a record still pending or started: if its timeout is due at the drain it is marked finished and the reserved cost is credited to the executor (without counting it in the executor's finished tally), because only the user sequences confirms and delivery happens before a record is promoted to started, so it cannot be treated as no work; if it is not yet due it is marked timed out and the reservation is refunded. Records in a dispute keep their current status.

Settlement verification recomputes the root from the payload, checks host signatures over the root, escrow and nonce under the signer rule above, counts each validator once for all its slots, and requires more than two thirds of the group.

## Validation obligations

A host samples finished inferences with an integer-only function of its seed and the inference identifier, and must validate challenged ones so that the vote threshold stays reachable. Work it executed or already took part in is not owed. The set of owed identifiers is host-local bookkeeping outside the state root, maintained at each record write and journaled with it.

## Observability

Rows for sealed and challenged inferences are written for the API only, outside the state root. A failed write never fails a transaction or a seal, because recovery rebuilds the rows from the journal. Filling gaps in the sealed index never overwrites a row, and a full rebuild folds the journal before wiping anything, so a failed read leaves the existing rows.
