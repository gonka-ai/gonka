# Warm-key rotation at a verified height

## Scope

The host and gateway keep a historical grant view. The rotation package can
plan and validate binding changes using this view. The existing session
state machine still rejects the new transactions. Activation needs an
authenticated mainnet checkpoint for every diff (#2271). This extraction
does not change the live state root, snapshot format or inference-chain.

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

## Activation work

Connect the authenticated checkpoint to gateway composition, host apply and
persisted replay together. Commit the ordered history to the state root and
validate it on snapshot restoration. Before activation, bound the number
of historical entries per slot and enforce the same limit during planning,
apply and snapshot restoration. Apply the same rule to gossip, delayed
signatures and HA retries. A separate admission check (#2279) is needed
for newly submitted work that claims an older checkpoint.

Run `go test ./warmkeys ./bridge ./hostevents ./signing ./types ./state` from
`devshard` to exercise the example and the activation guard.
