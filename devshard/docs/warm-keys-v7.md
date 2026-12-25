# Warm-key rotation at a verified height

## Scope

The gateway proposes binding changes at each authenticated mainnet
checkpoint (#2271). Hosts check these changes independently. The state
root commits to the binding history so replay can verify older signatures.
This changes the protocol and snapshot format. Deploy matching v7 binaries
for new sessions. Do not mix versions within an escrow.

## Example

A participant has one slot and runs two replicas, A and B. Each has its own
warm key. The participant grants B permission before retiring A. The gateway
sees the following changes in the participant's on-chain grant log.

| Diff nonce | Verified height | Grant log | Binding changes | Eligible warm signers |
| --- | --- | --- | --- | --- |
| 1 | 10 | Grant 1 to A | Bind A to 1 | A |
| 2 | 11 | Grant 2 to B | Bind B to 2 | A, B |
| 3 | 12 | Revoke 1 | Revoke A on 1 | B |
| 4 | 13 | Replace 2 with 3 | Revoke B on 2, bind B to 3 | B |

A host that downloads the log after height 13 can verify a signature by A
at nonce 2 and reject it at nonce 3. It uses the block time at the signed
nonce to evaluate expiration. Equality with expiration is valid. An entry
revoked at height H is already inactive at H.

## Reading the log

The first full query for a participant establishes the baseline from the
SDK response header `x-cosmos-block-height`. A later query can establish a
new baseline. The trusted local dAPI feed extends coverage only when a BLOCK
event closes a contiguous block. A single grant event, an entry lookup or
the node's wall clock cannot establish completeness. A gap or reset makes
the reader obtain a fresh baseline. Treat missing coverage as a retryable
error. The reader trusts its chain endpoint and configured local dAPI.
It does not verify a Merkle proof of the authz store.

When the gateway uses Comet verification, it waits for a verified header
with the same height and hash before closing each block. It buffers up to
32,768 pending events in delivery order. A rejection, a hash mismatch or
an overflow discards pending events and invalidates feed coverage. During
the block penalty, only chain queries can establish historical coverage.
A missing or invalid response height produces a warning once per log copy.

For a known grant ID, the reader looks up that entry in the confirmed
map and applies matching changes from the bounded feed window. It hides
grants and revocations that happened after the requested height. If the
local view falls behind, the reader can query `WarmKeyEntry` directly.
The response must include a single valid `x-cosmos-block-height` at least
as high as the checkpoint. This establishes coverage for that ID alone.
A feed reset invalidates these cached point reads.

A missing ID is conclusive only when a chain query covers the requested
height. For a miss inferred from the feed, query the entry. If a missing
entry has no response height, fall back to a full query. A discovered gap
invalidates older live points and full coverage for that participant.
The verifier retries the participant's grants once to avoid mixing answers
from before and after the correction. A second correction delays the diff.

## Using the rotation package

1. Authenticate the diff's mainnet height and time against the escrow's trust
   anchor. Use this checkpoint and the diff nonce for planning and verification.
2. On the gateway, `warmkeys.PlanAt` proposes changes in slot and grant order.
   A replacement retires the old grant before binding its successor.
   When a participant's full log is unavailable, the gateway skips rotation
   for that participant. Starts still take their assigned turns. Preview
   accepts messages signed by the cold key or a valid bound key. A recovered
   signer that may need a new binding waits for the log. Malformed signatures
   are rejected. A deferred receipt holds its dependent result and timeout.
   If a result has to wait, the gateway keeps the corresponding error-miss
   votes so it can apply the refund when the result is recorded.
   The gateway spends no active nonce on deferred work alone.
   Once the log is available, a bind and the first receipt can share a diff.
3. The state machine checks every active binding and every proposed bind at
   the authenticated height. If even one required grant cannot be checked,
   the entire diff waits, including during finalization and replay.
   The state machine applies the binding transactions in wire order.
   A still-live grant requires consent signed by the participant or its
   bound key. The signature covers the escrow, slot, address and grant ID.
   A grant which the chain has ended or allowed to expire needs no consent.
4. The host checks each candidate signing slot with `HostSlotActorsAt` for
   the signed nonce. A key can sign at its first bound nonce. If it loses
   all eligible slots, the host withholds the signature even during recovery.
   A signature sent to peers names an authorized slot. Before marking a
   nonce finalized, the host verifies stored signatures against its root and
   counts each participant's weight once.

## History and rollout

Each slot can record up to 128 bindings over the lifetime of an escrow.
Revoking a binding leaves its entry available for replay. A full history
still allows revocations but cannot accept another binding. Planning,
application and snapshot restoration enforce the same limit.

Before installing a snapshot, the host checks the size, slot IDs and
addresses of the entire original roster, including slots without warm keys.
An invalid roster or binding history leaves the previous state intact.
If the height-sync floor cannot be reconstructed, the installed state
remains blocked until recovery succeeds.

SQLite to PostgreSQL migration preserves the legacy `warm_keys_json` column
verbatim and checks it on resume. V7 derives signing rights from the diff
history and ignores this column.

Before rollout, check newly submitted work against a fresh tip (#2279) to prevent
the sender from selecting an old checkpoint after revocation.

Run `go test ./warmkeys ./bridge ./hostevents ./signing ./types ./state ./user`
from `devshard`.

## Rotation across running replicas

A participant can run two hosts against one Postgres store while changing
keys. Grant the replacement key first and wait for its binding to appear in
the gateway's `/devshard/{id}/v1/debug/state` response. During the overlap,
each replica signs with its own key. Once the new replica serves requests,
retire the previous key. A restart is not required for a replica to learn
that its signing permissions have changed.

For new host messages, a replica chooses an authorized slot of its participant.
If the message names a specific executor slot, it must be authorized for that
slot. For a state signature, the replica uses the signed nonce to choose the
slot it advertises to peers. An unavailable grant lookup keeps a queued
proposal local until the host can check it again. A definitive revocation
removes the invalid proposal. A valid alternative signature can still prove
the same work.

When publication is interrupted after execution, the host retries the
completed result. Concurrent challenges share a storage-only recovery after
restart. A partial response can carry both evidence and `evidence_pending`.
A verifier checks the evidence it needs for the challenged inference. The
flag alone cannot postpone a due timeout.

### Testing recovery

Run both tests from `devshard`. The first uses an in-process gateway and
host with the mock chain over gRPC. The host misses a grant event and the
gateway loses the final response after streaming. The gateway polls the
host again, holds the receipts until it can bind the key, then commits
them. The test compares the gateway, host and replay state roots.

```sh
go test -count=1 -run '^TestWarmKeyRotationAfterMissedGrantAndLostResponse$' ./testenv/mockchain/grpcface
```

The cluster test checks streaming while both keys are valid, after revocation
and after the gateway restarts. It requires Docker and a Linux v7 binary
at `build/devshardd` in the repository root, built with the `devshard_testenv` tag.

```sh
TESTENV_CITEST=1 go test -tags testenvci -timeout 30m -count=1 \
  -run '^TestWarmKeyRotationAcrossHAReplayAndSnapshot$' ./testenv/citest
```
