# Chat-frame signature gossip and stream QoS

**Status:** proposal. Nothing here is implemented.  
**Related:** [chat-frame-signature-multiplexing.md](./chat-frame-signature-multiplexing.md) (the Merkle batch this reuses), [HEIGHT_SYNC_PROTOCOL_PROPOSAL.md](./HEIGHT_SYNC_PROTOCOL_PROPOSAL.md) (floor, L0, `D_ack`, §11.3), [start-inference-receipt-floor.md](./start-inference-receipt-floor.md), [unified-gateway-challenge.md](./unified-gateway-challenge.md) (span evidence, vote collection), [chat-frame-signature-design.md](../chat-frame-signature-design.md)

Executors stamp chat-frame signatures with a block, and on every block change each executor gossips one signature over everything it streamed in that block. A gateway that says it got nothing, or too little, files a timeout-like shortfall claim on block change. The executor is challenged: it answers with the gossiped commitment and the bytes, or the claim stands. Every claim ends in a decided outcome, and the uncontested commitments are a per-stream throughput record.

## Problem

The hop from executor to gateway has no receipt. A signed `(height, hash)` proves a prefix existed after that block, because nobody can sign a block hash before the block exists. It does not prove when the prefix left the executor or whether the gateway got it.

So two stories fit the same bytes. The gateway says "I had 40 tokens by block 1005." The executor says "I had 400 tokens by block 1003 and sent them." The executor can backdate a height. The gateway can withhold or understate what it received. Height sync calls the same gap inconclusive for a missing ack (§11.3).

Two facts close it:

- **When the executor had the tokens.** Peers who received the executor's block commitment know, by their own height, that it existed. The block hash bounds it from below. Peer arrival bounds it from above.
- **Whether the gateway can have them.** When the executor answers a claim with the bytes, the voters hold them and hand them back to the gateway. A "not delivered" claim cannot survive bytes the gateway now has.

## What the executor signs

### Every stream signature carries its block

`ChatFrameSignatureContent` gains the executor's floor point:

```text
ChatFrameSignatureContent {
  escrow_id,
  inference_id,
  content_hash,
  token_count,
  observed_height,       // new
  observed_block_hash    // new
}
```

The message carries no wall-clock time. Block time is `time(height, hash)` read from the verifier's own chain view, and only when the hash is the canonical block at that height. A height with no header has no time. Chunk timestamps stay inside the chunk hashes.

Checks on these fields, all replayable from signatures:

1. `observed_block_hash` is the canonical block at `observed_height`.
2. `observed_height` is at least the floor in this inference's executor receipt.
3. Within one stream, each signature's height is at least the previous one's, the same rule as `confirm ≤ finish` (L0b).
4. The tail's height is at most the `MsgFinishInference` stamp.

A breach is a height regression, proven by two signatures from the same executor.

A signature that is old but monotonic is valid. "The gateway knew a newer block" is never a reason to reject one, and the gateway never asks for a re-sign.

### Signing on block change

The `SignEvery` schedule stays, so a dispute stays bounded. On top of it, when the executor's floor height changes, every live stream with unsigned bytes is signed at that height. A stream that already signed at this height is skipped.

This gives each stream a signature point at every block it was active in. Those points are the leaves of the block commitment.

### One block commitment per executor

On block change from `h` to `h + 1`, the executor builds one Merkle tree over every stream it signed at height `h`, across all its devshards:

```text
ChatFrameBlockLeaf {
  escrow_id,
  inference_id,
  content_hash,   // the stream signature at height h
  token_count,
  end
}

"devshard.chatframe.block.v1" || protobuf(ChatFrameBlockCommitment{
  executor,
  height,
  block_hash,
  root
})
```

The tree is the one from the multiplexing experiment: leaves sorted by `(escrow_id, inference_id)`, leaf digest `SHA-256(0x00 || leaf)`, node `SHA-256(0x01 || left || right)`, odd node paired with itself. `ChatFrameBatch` and `ChatFrameBatchProof` provide the code. Here the block height takes the place of the one-second tick.

A leaf carries the same `content_hash` and `token_count` as the stream signature at that height. Two different leaves, or a leaf and a stream signature, that name one `(inference_id, height)` with different content are equivocation. Two signatures prove it, with no vote.

## Gossip

The executor sends the commitment, about 160 bytes (height, hash, root, signature, address), to every distinct peer across the devshards it serves. Each peer receives one message per block per executor, whatever number of devshards they share. Leaves stay with the executor, so a peer in one devshard learns nothing about another devshard's streams.

A peer stores `(executor, height, root, signature, arrival_height)`. Here `arrival_height` is the peer's own floor when the message arrived. A commitment for `h` counts only if it arrived by `h + δ_gossip`. A commitment produced after the executor sees a claim arrives too late to count.

Peers keep commitments for `W_keep ≥ W_claim + W_answer` blocks, then drop them.

## The gateway's shortfall claim

On block change, the gateway may claim that one executor's stream fell short over a window of blocks. The claim is gateway-signed, like a timeout, and names what the gateway holds:

```text
StreamShortfallClaim {
  inference_id,
  executor_slot,
  from_height,              // window start, after confirm + W_prefill
  to_height,                // window end, at most the current floor - δ_gossip
  to_block_hash,
  received_token_count,     // content tokens the gateway had by to_height
  received_prefix           // the last executor-signed stream signature the gateway accepted
}
```

The gateway may file it once the window's tokens are below `MinTokensPerBlock × (to_height − from_height)` and the stream has not ended. Nothing received at all is the same claim with `received_token_count` at the receipt prefix. A stream with no traffic past the turn timeout stays on the existing `MsgTimeoutInference` path.

The claim must name a window that ended at least `δ_gossip` blocks ago, so every honest peer has already seen any commitment for it. It must be filed within `W_claim` blocks of `to_height`.

Wrong numbers in bytes the gateway already holds are not a shortfall. A leaf or stream signature whose count does not match its span is the "signed count vs span" kind in [unified-gateway-challenge.md](./unified-gateway-challenge.md). An empty chunk is that doc's "empty chunk" kind. Equivocation needs no vote.

## The executor's answer and the vote

The gateway sends the claim to the voters on the challenge bus. The executor's own vote is refused.

Each voter looks up the executor's commitments for heights in `[from_height, to_height]` that arrived by `h + δ_gossip`:

- **No such commitment, or none with a leaf for this inference.** The voter signs accept. The executor did not commit more than the gateway says it received.
- **A commitment exists.** The voter asks the executor for the answer: the leaf, its Merkle path, and the span from `received_prefix` to the leaf. The executor has `W_answer` blocks to give it. The span is the [span evidence](./unified-gateway-challenge.md#span-evidence) shape, capped by the window's tokens.

The voter then checks the answer:

1. The leaf and path rebuild the stored root, and the commitment signature recovers the executor.
2. The span starts at `received_prefix` and combines to the leaf's `content_hash`.
3. The shared classifier counts the leaf's `token_count` over the span.
4. The leaf's `token_count` is above `received_token_count`, and the tokens committed in the window reach `MinTokensPerBlock`.

If all four pass, the voter signs reject and returns the span with the vote. If the answer fails or never comes, the voter signs accept.

Accept votes over `VoteThreshold` put `MsgStreamShortfall{claim, votes}` in the diff. Below threshold the transaction is refused and nothing is recorded, as with `MsgChallenge` and error-miss. The reject votes have carried the span back, so the gateway now holds the bytes it said were missing.

Contacting the executor is the point of this kind. The claim is about delivery, and delivering the bytes to the voters is the rebuttal. The executor's commitment, which it gossiped before the claim existed, fixes when those bytes were produced.

## Outcomes

| What happened | Commitment seen by peers | Answer | Result |
| --- | --- | --- | --- |
| Executor produced and sent, gateway understates | yes, above the claim | span verifies | Claim refused. The gateway pays the challenge fee |
| Executor produced, the wire dropped it | yes, above the claim | span verifies | Claim refused. The gateway gets the bytes through the voters. QoS counts the delivery late |
| Executor was slow | yes, at or below the claim | — | `MsgStreamShortfall` applies. The executor's own commitment proves the rate |
| Executor produced nothing | none | — | `MsgStreamShortfall` applies |
| Executor commits, then cannot serve the span | yes | missing or wrong | `MsgStreamShortfall` applies |
| Executor commits late, after the claim | arrived after `h + δ_gossip` | ignored | `MsgStreamShortfall` applies |
| Two commitments or signatures for one height disagree | — | — | Equivocation, applied without a vote |
| A leaf's count does not match its span | — | — | Signed count vs span, existing challenge kind |

## What the chain learns about throughput

The gateway's silence is its receipt. A window passes `W_claim` without a claim, and the executor's commitments for it stand as delivered. A refused claim also leaves them standing.

Per stream and per block, throughput is the change in leaf `token_count` from one commitment to the next. Per host it is the sum over its streams. The inference chain already counts cancelled and failed inferences per host. The proposed addition is three more per-host counters: blocks committed, shortfalls applied, and claims refused. Rewards or selection weight can read these counters. This proposal does not choose a policy.

Time to first token sits inside `W_prefill` and is out of scope. Block granularity measures throughput. It does not measure latency inside a block.

## Costs

Executor, per block:

- one extra stream signature per live stream with unsigned bytes (about 2.5 ms per 200 streams on one core, from the multiplexing measurements)
- one Merkle tree and one commitment signature (about 0.36 ms per 200 streams)
- one gossip message of about 160 bytes to each distinct peer

Peer, per block:

- one signature check per executor it shares a devshard with
- storage of about 160 bytes × executors × `W_keep`. For 100 executors and 64 blocks, that is about 1 MB.

Gateway, per block:

- one stream signature check per live stream, already parallel on the stream goroutines

The span moves only when a claim is answered, and its size is capped by the window's tokens.

## Parameters

Proposed starting values, to be measured:

| Name | Meaning | Start |
| --- | --- | --- |
| `δ_gossip` | Blocks a commitment may take to reach peers | 2 |
| `W_prefill` | Blocks after confirm before a shortfall window can start | 2 |
| `W_claim` | Blocks after `to_height` the gateway may still file | 16 |
| `W_answer` | Blocks the executor has to answer a voter | 4 |
| `W_keep` | Blocks a peer retains a commitment | `W_claim + W_answer + δ_gossip` |
| `MinTokensPerBlock` | QoS rate floor, per model | per model config |

Heights are judged in blocks, so every replica reaches the same verdict on replay.

## Tests

| Test | What it locks |
| --- | --- |
| `TestChatFrameSignature_HeightRegressionIsProvable` | Two signatures on one stream with a falling height are a regression. An old but rising height verifies |
| `TestChatFrameSignature_HeightAtLeastReceiptFloor` | A stream signature below the receipt floor is rejected |
| `TestChatFrameSigner_SignsOnBlockChange` | A floor change signs every stream with unsigned bytes once, and skips streams already signed at that height |
| `TestChatFrameBlockCommitment_LeafMatchesStreamSignature` | The leaf for a stream equals its stream signature at that height. A mismatch is equivocation |
| `TestChatFrameBlockCommitment_CrossDevshardProofOpensOneLeaf` | A proof opens one `(escrow_id, inference_id)` leaf and reveals other devshards only as hashes |
| `TestGossipStore_LateCommitmentDoesNotCount` | A commitment that arrives after `h + δ_gossip` is ignored by the vote |
| `TestStreamShortfall_NoCommitmentAccepts` | No commitment in the window gives an accept vote |
| `TestStreamShortfall_AnswerRefusesUnderstatedClaim` | A commitment above the claim plus a verifying span gives a reject vote carrying the span |
| `TestStreamShortfall_SlowExecutorAccepts` | A commitment at or below the claim, under `MinTokensPerBlock`, gives an accept vote |
| `TestStreamShortfall_UnservedSpanAccepts` | A commitment with no answer in `W_answer` gives an accept vote |
| `TestStreamShortfall_WindowRules` | A window inside `W_prefill`, ending later than `floor − δ_gossip`, or filed after `W_claim` is refused |
| `TestStreamShortfall_BelowThresholdRecordsNothing` | Accept votes under `VoteThreshold` are refused, and no counter moves |

## Open questions

- **Where gossip runs.** It could reuse the host-to-host repair-probe connection from height sync or use a dedicated stream. Either way the cost is one message per peer per block.
- **Peer collusion.** Voters who drop commitments make an honest executor look silent. The vote threshold is the same defense timeouts rely on.
- **Penalties.** This proposal decides whether a claim holds and counts it. How an applied shortfall affects payment or selection is left to a later change.
- **Wire version.** The two new fields in `ChatFrameSignatureContent` change the signed preimage, so they need a protocol version gate.
