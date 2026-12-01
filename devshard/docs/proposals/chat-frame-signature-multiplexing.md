# Signature multiplexing

**Status:** proposal. The rules below are exercised by the experiment in `devshard/transport/chat_frame_batch.go` on `ak/stream-signature-multiplexing`. The live `ChatFrameSink` still signs each stream on its own. This document is the design that experiment is measured against, and the tests that have to stay green before the sink uses it.  
**Related:** [chat-frame-signature-gossip-qos.md](./chat-frame-signature-gossip-qos.md) reuses this Merkle batch once per block as a gossiped commitment for stream QoS.

Keep the per-stream hash chain from [chat-frame-signature-design.md](../chat-frame-signature-design.md). Replace the repeated secp256k1 signature with one signature per second for every stream that executor is sending to that gateway.

## What stays

Each stream still joins tokens and still folds every uncompressed chunk into its own hash chain, seeded with the escrow, the inference, and the prompt hash. A chunk hash is the uncompressed bytes with the chunk's timestamp appended. `content_hash` is `ChatFrameCombine` of the previous content hash and the chunk hashes since the last signature. The first signature chains from `ChatFrameSeed`.

A challenge span still proves a bad chunk against that chain. The bytes between the previous attested prefix and this one do not change. What changes is the signature attached to the prefix.

Chunks are not held for the tick. `Join` is unchanged. Gzip stays one member per stream at level 2. The signature names prefixes that have already left.

A connection with a single live stream keeps today's schedule: sign every 13th chunk (`SignEvery`), and sign the tail, under `devshard.chatframe.v1`. One stream gains nothing from a shared signature, and a one-second tick would sign it more often.

## When one signature is made

The executor keeps a batch for each gateway connection. A stream joins that batch when it has sent bytes the previous signature does not cover. The batch is signed when any of these is true:

- a second has passed and at least two streams are waiting
- one stream's unsigned chunk count has reached `SignEvery`, so the next chunk would pass the span a lone stream would already have signed
- a stream closes and its tail is still unsigned

The second is measured from the moment two streams are both waiting, and again from each batch. A tick with only one waiting stream does not sign. That stream waits for another, for the span bound, or for its own close.

After a stream closes, a connection that has one live stream left returns to the per-stream schedule. The next signature on that stream chains from the content hash the batch leaf already committed.

Streams toward another gateway are a different batch. Streams from another executor are a different key.

## What is signed

The signed message is the Merkle root of one list, sorted by inference id, of the streams in that batch. A leaf is:

```text
ChatFrameBatchLeaf {
  inference_id,
  content_hash,   // that stream's chunk-hash chain at the prefix already sent
  token_count,    // content tokens in that prefix
  end             // set when the prefix is the tail
}
```

A leaf digest is SHA-256 of `0x00` followed by the deterministic protobuf of the leaf. An internal node is SHA-256 of `0x01` followed by the left child and the right child. An odd node is paired with itself. Both sides build the same tree because the order is fixed.

The signature is over the root, not over the leaf list. A dispute can then open one leaf with a path.

```text
"devshard.chatframe.batch.v1" || protobuf(ChatFrameBatchSignature{
  escrow_id,
  tick,    // monotonic, starting at 1, so a batch cannot be replayed
  root
})
```

The packet on the wire carries the tick, the 64-byte signature, and, per stream, the inference id, the token count, the end flag, and the unsigned byte cursor. It does not carry the hashes. The gateway already has the bytes and recomputes them. Sending the hashes again would cost more than today's per-stream signatures.

`ChatFrameBatchLeaf` is hashed into the tree. It is not a secp256k1 preimage. `ChatFrameBatchSignature` is the preimage, and its domain is not `devshard.chatframe.v1`, so a batch signature does not verify as a per-stream frame.

## The one check

The gateway files the batch against the streams it is reading. When every named stream has reached its cursor, the gateway recomputes each chunk-hash chain and the content-token count at that cursor, rebuilds the tree, and recovers the signature once. The recovered key must be the executor of every stream in the list. The token count and the end flag in the leaf are the gateway's own, not the numbers printed on the packet. A lie about either one changes the root and the recovery fails.

Until those cursors arrive, other streams keep flowing. The next tick does not wait forever. A new batch abandons one that is still open. A stream that has not reached its cursor fails closed and accepts no further chunks. A stream that had already reached its cursor is not failed. The abandoned batch is not accepted, so those prefixes stay unattested until a later batch that does recover.

A stream that sent chunks and is missing from the batch fails that batch, checked once every named cursor is ready. A hash that does not match the cursor fails that batch the same way. Prefixes are committed only after the one recovery succeeds. A tick that does not follow the last accepted tick is rejected.

## A dispute of one stream

The span proof is unchanged: the bytes between the previous attested prefix and this one, the token count, and the hash. The signature attached to it is the batch signature. The proof carries this stream's leaf, the Merkle path, and that one signature. The other streams' bytes and ids stay out of the dispute. A verifier rebuilds the root from the leaf and the path and checks that one signature.

The tail of a stream that closed is a leaf with `end` set, so an empty chunk, a signed count, or a false end still has a signed prefix to stand on.

## Why the chunk hashes stay a list

The signature is one 32-byte digest either way. `ChatFrameCombine` hashes the previous content hash and each new chunk hash as its own input, and the signer keeps that list until the signature. A dispute opens one chunk: the voter recomputes that chunk's hash from its bytes and timestamp, leaves the other chunks in the group as 32-byte hashes, and combines them again. `TestChatFrameCombine_OpensOneChunk` does this with the middle chunk.

Folding the group into one aggregate first, `SHA-256(previous content hash, all of the new bytes)`, is a smaller thing to store and the signature is the same size. The slot for each chunk is gone. A voter who wants to check one chunk then has to be given every chunk in the group. With `SignEvery` at 13 and a chunk up to 16 KiB, that is the whole span, about 200 KiB, instead of one chunk plus a few hundred bytes of neighbor hashes. A running fold that throws away the intermediate hashes has the same shape. Keeping those hashes for the proof is the list this design already hashes in one step.

## Measurements

Machine: Apple M4 Max, 16 cores advertised (`GOMAXPROCS` 16). `go test -benchtime=400ms`. Two hundred streams, one signature each. The parallel columns use 16 workers. That is the live gateway shape: each stream is checked on its own goroutine, and one stream's signatures stay in order on that goroutine. There is no shared verifier pool. One core doing the whole burst is the sequential column.

The whole operation includes the hash chain, allocations, and, for the batch, the Merkle tree. The signature columns are secp256k1 only. The preimages are built before the timer.

| Work, 200 streams | Per stream, one core | One batch, one core | Per stream, 16 cores |
| --- | ---: | ---: | ---: |
| Hash, allocate, and sign | 2.55 ms | 0.36 ms | |
| Sign only | 2.47 ms | 0.012 ms | 0.35 ms |
| Verify a known key | 2.57 ms | 0.012 ms | 0.36 ms |
| Recover the key (first signature on a stream) | 6.34 ms | 0.030 ms | 0.80 ms |

The first signature on a stream recovers the key. Later signatures verify that key. A batch recovers once. Recovery tries both recovery ids, so it is the slow check.

The whole operation is about seven times faster for the batch (2.55 ms against 0.36 ms). The signature itself is about two hundred times faster (2.47 ms against 0.012 ms). The batch's 0.36 ms is almost all the other work: opening the streams, hashing the chunks, building the tree, and allocating 532 KB. Removing 199 signatures saves about 2.4 ms, and the tree puts about 0.3 ms back.

Sixteen cores speed the 200 checks by about seven or eight times, not sixteen. Parallel recovery of 200 first signatures is 0.80 ms. The one batch recovery is 0.030 ms, about 27 times less. Both are a small slice of a signature interval of a few seconds. At one burst every 5 seconds, 0.80 ms is well under one percent of a core.

The benchmarks are `BenchmarkChatFrameBatch_Sign200`, `BenchmarkChatFrameBatch_Sign200Individually`, and `BenchmarkChatFrameCrypto_*` in `devshard/transport/chat_frame_crypto_bench_test.go`.

## What the numbers decide

Multiplexing cuts the signature work sharply, and the live gateway already spreads per-stream checks across cores, so the remaining cost of two hundred signatures is under a millisecond of a burst. The batch then wants a check about once a second, and a dispute carries a Merkle path instead of the per-stream signature. That proof change is the expensive part. At a signature every few seconds the per-stream signatures are cheap enough that the speedup does not pay for it.

The batch does pay for itself in another role. Once per block, one signature over every stream an executor served gives peers a commitment to hold as proof of when tokens were produced. The stream signatures on the wire stay per stream. [chat-frame-signature-gossip-qos.md](./chat-frame-signature-gossip-qos.md) builds the shortfall claim and the per-stream throughput record on that commitment, with the block height in place of the tick.

## Tests

The experiment tests are in `devshard/transport/chat_frame_batch_test.go`. They drive the batch directly. They do not go through `ChatFrameSink`.

| Test | What it locks |
| --- | --- |
| `TestChatFrameBatch_SingleStreamKeepsThePerStreamSchedule` | One live stream signs on chunk 13 and on close, under `devshard.chatframe.v1`. A one-second tick signs nothing. Chunks before chunk 13 carry no signature. |
| `TestChatFrameBatch_TwoStreamsShareOneSignaturePerSecond` | Two waiting streams sign once when the second elapses, and not at half a second. The packet is ordered by inference id. The wire bytes do not contain either content hash. The next batch's hash for a stream is `ChatFrameCombine` of the previous leaf and the new chunk. |
| `TestChatFrameBatch_SpanBudgetSignsBeforeTheTick` | The stream that reaches `SignEvery` signs the batch immediately, and the other waiting stream is in that same signature. |
| `TestChatFrameBatch_ClosePutsTheTailInTheBatch` | Close puts the unsigned tail in the batch with `end` set. A stream that is still open is in the same batch with `end` clear. |
| `TestChatFrameBatch_GatewayRecoversOnce` | The checker recovers one signature after both cursors arrive, and a replay of that tick does not recover again. |
| `TestChatFrameBatch_SlowStreamFailsClosed` | A stream behind its cursor does not block the other stream's chunks. The next batch fails the slow stream closed and does not accept the abandoned batch. Further chunks on the failed stream are refused. |
| `TestChatFrameBatch_MissingStreamAndHashMismatchFailTheBatch` | A stream with unsigned chunks left out of the batch fails it. A same-length chunk that differs from the signed bytes fails the recovery. Neither commits a prefix. |
| `TestChatFrameBatch_DisputeOpensOneLeaf` | One leaf, its path, and the batch signature verify. Another key, a changed token count, and a missing path do not. The path is sibling hashes. |
| `TestChatFrameBatch_TwoHundredStreamsSignOnce` | Two hundred streams, twelve chunks each, then the thirteenth chunk of one stream: one signature covering all two hundred. Signing those prefixes one stream at a time is two hundred signatures. |

`TestAllDevshardProtoMessagesClassified` and `TestSignedProtoPreimagesAreNotInterchangeable` already cover the new messages: `ChatFrameBatchSignature` is a signed preimage under `devshard.chatframe.batch.v1`, and `ChatFrameBatchLeaf` is not a secp256k1 preimage.

Run the experiment with:

```text
cd devshard && go test ./transport/ -count=1 -run 'TestChatFrameBatch|TestChatFrameCombine'
```

## Before the sink uses it

The experiment is the specification's stand-in. Replacing `ChatFrameSigner.sign` on the live path is a separate change, and these checks belong to that change:

- A connection with two live inferences emits chunk frames with an empty `sig`, and one batch packet per trigger above. The batch is a message on the gateway connection, not a field inside each inference's gzip body.
- Dropping back to one live stream resumes `SignEvery` and the tail, and the content hash chains from the last batch leaf.
- The gateway's existing frame verifier accepts the unsigned chunks, files the batch, and records one recovered executor for every stream in it.
- A span opener checks a chunk under a content hash that was committed by a batch leaf, with the Merkle proof standing in for the per-stream signature.
- A fake clock drives the one-second boundary. The test does not sleep.
