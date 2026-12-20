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

## Using the rotation package

1. Authenticate the diff's mainnet height and time against the escrow's trust
   anchor. Pass both values and the diff nonce to `warmkeys.At`. Never use an
   unchecked value from the gateway.
2. On the gateway, `View.Plan` proposes changes in slot and grant order.
   A replacement retires the old grant before binding its successor.
3. On each host, use `View.Apply` on the binding transactions in wire order.
   A still-live grant requires consent signed by the participant or its
   bound key. The signature covers the escrow, slot, address and grant ID.
   A grant which the chain has ended or allowed to expire needs no consent.
4. Check signatures with `View.Actors` and select eligible local slots with
   `View.SigningSlots`. These checks use the staged history, so a new key
   can sign at its first nonce. Publish the new history only if the entire
   diff succeeds. Recreate the view at each signed nonce during replay.

## History and rollout

Each slot can record up to 128 bindings over the lifetime of an escrow.
Revoking a binding leaves its entry available for replay. A full history
still allows revocations but cannot accept another binding. Planning,
application and snapshot restoration enforce the same limit.

The host validates the roster, binding order and grant references before
installing a snapshot. A failed restore leaves the previous session intact.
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

Run the rotation scenario from `devshard` with Docker and a Linux v7
`build/devshardd` built with the `devshard_testenv` tag at the repository root.

```sh
TESTENV_CITEST=1 go test -tags testenvci -timeout 30m -count=1 \
  -run '^TestWarmKeyRotationAcrossHAReplayAndSnapshot$' ./testenv/citest
```
