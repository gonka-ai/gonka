# StoreCommit timing near the deadline

D is the exchange deadline: the last block that accepts a StoreCommit for the stage.
The chain accepts at most one commit per participant, stage and model in a block,
and only with a higher count.

## When a commit is sent

The commit worker acts on every new block height (it polls the phase tracker every
250 ms) and on its interval ticker (`poc_commit_interval_seconds`), which is kept
for retries. Before a commit it flushes the stage stores, so the count includes all
delivered artifacts.

## Mid-stage (height < D-3)

One batched commit per height. The next one is sent only after the previous is
confirmed or expired. `timeout_height = min(height + 3, D - 3)`.

## Final window (D-3 .. D-1)

One commit per model every block, without waiting for the previous one.
`timeout_height = height + 1`.

## Why the timeouts are tight

A commit that misses its block must expire. If it lands a block later, it shares
that block with the next commit and the chain rejects the newer one, so the stage
keeps the older count. The cap at D-3 keeps a late mid-stage commit out of the
final window for the same reason.

## Known limitation

If the commits sent at D-2 and D-1 are both late, the stage keeps the D-3 count.
Fixing this needs a handler change: accept a higher count in the same block.

Challenge commits follow the same rules, with the challenge finish block minus one
as the deadline.

Background: #2201, #2310, #2428.
