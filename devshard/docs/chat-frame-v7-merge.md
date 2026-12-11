# Chat-frame merge onto devshard/v7

**Status:** `ak/devshard-sparse-chat-frame-signatures` is merged with `upstream/devshard/v7` at `520871645`. Protobuf field numbers, session config, and the transport wiring are resolved. The gateway port is not.

The chat-frame gateway code from this branch lived in `devshard/cmd/devshardctl`, which v7 deleted. It is still on the first parent of the merge (`5bee3b08f`). The transport package is that parent's package, plus `request_size.go` from v7.

## What the merge already resolved

`devshard/v7` had already taken the next protobuf numbers this branch was using. The chat-frame fields continue after those.

| Message | v7 already uses | chat-frame fields now |
| --- | --- | --- |
| `DevshardEscrowParams` | `apply_sampled_pass_count = 19`, `heightsync_timeout_clock = 20` | `chat_frame_join = 21`, `chat_frame_sign_every = 22` |
| `DevshardEscrow` | `heightsync_timeout_clock = 19` | `chat_frame_join = 20`, `chat_frame_sign_every = 21` |
| `SessionConfigProto` | `heightsync_timeout_clock = 11` | `chat_frame_join = 12`, `chat_frame_sign_every = 13` |

`DefaultSessionConfig` uses v7's named timeouts (`DefaultRefusalTimeoutSeconds` is 10, `DefaultExecutionTimeoutSeconds`, `RefusalProofWindowSeconds`) and this branch's `ChatFrameJoin` and `ChatFrameSignEvery`. `EscrowSessionFields` and `SessionConfig` carry `HeightsyncTimeoutClock` as well as the two chat-frame fields.

## Gateway

v7 removed `devshard/cmd/devshardctl` (`refactor(gateway): implement a new gateway`, `#2166`, and `refactor(devshard): remove devshardctl`). This merge accepts that deletion. Git offered to drop `chat_frames.go` into `devshard/cmd/gateway/shadow/` because the directory was renamed. That package is the shadow runner, not the chat-frame config. Those files were not added there.

The behavior to port is what `5bee3b08f:devshard/cmd/devshardctl/` did.

### Enable switch and per-request headers

`chat_frames.go` reads `GATEWAY_CHAT_FRAMES` (unset means enabled) and two request headers:

- `X-Devshard-Chat-Frames` overrides the process default for one inference
- `X-Devshard-Chat-Frame-Join` overrides `Join` for one inference. `SignEvery` stays the session value

Read the process switch in `devshard/cmd/gateway/env/env.go` with the other `GATEWAY_` values. Read the two headers where `devshard/cmd/gateway/api/routes.go` builds `user.InferenceParams`, next to `LogprobsOptimizationOverride`.

### Put the schedule on the inference

The old `proxy.go` set

```text
ChatFrames: chatFrameScheduleForInference(...)
```

on the inference params. Do the same on the `Params` literal in `routes.go`. A nil schedule means the executor sends unsigned per-event frames. A set schedule is `Join` and `SignEvery` from the bound session, with `Join` replaced when the header is set.

### Show it on status

`statusSessionConfig` in `devshard/cmd/gateway/api/views.go` already publishes `heightsync_timeout_clock`. Add `chat_frame_join` and `chat_frame_sign_every` from `types.SessionConfig`, and extend the status JSON assertion in `routes_test.go`.

### Inter-chunk stall

The old `redundancy.go` scaled its silence budget by `Join / DefaultChatFrameJoin`. One gzip chunk now holds `Join` content tokens, so a quiet stretch is one chunk rather than one token. The base threshold was the budget for the default join of 5.

v7 does not have that log threshold. `engine.EscalationPolicy.InterChunkStall` is configuration (`engine_inter_chunk_stall_ms`, default 30s) and `engine/liveness.go` `writeOffAt` adds it to the receipt and first-token deadlines. Copying the old multiplier onto `writeOffAt` would change a deadline every inference uses.

If a joined chunk should be allowed to take longer, scale the stall for that inference only: `InterChunkStall * Join / DefaultChatFrameJoin`, on the policy for the request, and lock it with a test next to `engine/liveness_consumers_test.go`. Leave the global 30s default alone when chat frames are off.

### Completion log

The old race log recorded `chat_frames`, `chat_frames_signed`, and `chat_frame_token_counts` from the host's frame check when the attempt completed. Add those fields where v7 logs a finished attempt (`engine/report.go`), from the same check on the host response.

### Tests that need a new package

These were `package main` under the deleted CLI. They do not belong in `gateway/shadow`.

| Old file | What it locks | New home |
| --- | --- | --- |
| `chat_frames_test.go` | env default, the two headers, schedule nil when disabled | `devshard/cmd/gateway/env` and `devshard/cmd/gateway/api` |
| `chunk_cadence_test.go` | chunk timing follows `Join` | `devshard/cmd/gateway/engine` |
| `redundancy_empty_stream_test.go` | an empty signed stream still completes | `devshard/cmd/gateway/engine` |

## Transport

The transport package is the combined tree. The five conflict markers are resolved as the plan below describes, and the unsigned gzip path has the coalesce cut again. Two pieces were already on the earlier merge so the callers would build:

- `request_size.go` and `request_size_test.go` from v7. The merged `user/session.go` calls `DiffsExceedWireBytes`, `InferenceRequestFits`, `MaxHostRequestBytes`, and `ErrHostRequestTooLarge`.
- `transport/rpcpb/session.pb.go` regenerated from the merged `session.proto`. v7 added `GetMempoolResponse.next_after = 2`. The chat-frame fields on `ChatFrame` were already on this branch. No field number collided.

### What v7 changed, and why

v7's transport edits that overlap this branch are bounds and packing, not a second signature design.

**Chunked mempool tail and chunked `devshard_meta`** (`refactor(devshard): unify transaction decoding and prompt hashing`, `#2348`). A finish can carry a mempool tail larger than one HTTP/2 frame. `writeMempoolTail` now takes a `chunks` flag and sends only the prefix `sseTailBudget` allows, then continues while `meta.More` is set. `handleSSELine` returns an error and tracks `pendingMeta` and `chunkedMeta`, so a meta event split across frames is one event. The inference id is an argument of `parseChatStream` and `parseSSEResponse` because the retained tail is keyed by that inference.

**Gzip coalesce** (`perf(devshard): keep the chat gzip window across flushes`, `#2095`). The first content token is flushed at once. Later tokens stay in the gzip window until `ChatGzipCoalesceBytes`. That cut is in the merge base. v7 did not edit `chat_gzip.go` after the base. This branch rewrote the sink for signatures, and a clean merge of `chat_gzip.go` keeps that rewrite, so the cut is gone. v7's later edit of the test (`#2309`) only passes the inference id into `parseSSEResponse`. The conflict is the test this branch removed, `TestChatFrameSink_GatewayUnpacksCoalescedStream`.

**Decode bounds** (`fix(devshard): bound SSE response decoding and folding`, `#2309`, and the host-tx bound in `#2289` and `#2356`). Page and body sizes are checked before they are folded. `request_size.go` is the piece of that already on this merge, because session catch-up calls it.

**Header time** (`devshard async header time`, `#2098`) is outside these five files. It is already in the merged host, user, and session config. Transport on this branch does not yet speak `ObservedTimeMs` on the client path that v7 added beside it.

### Merge plan for each transport conflict

Five files have conflict markers. The working tree still has this branch's side of each. Resolve them in this order: `client.go`, then `rpc_chat.go`, then `rpc_chat_test.go`, then `inference.go`, then `chat_gzip_test.go`. `chat_gzip.go` itself has no marker; the clean merge is this branch's signed sink, and the last plan puts the coalesce cut back into that file so the test can compile.

#### `transport/client.go`

One marker, inside `parseSSEResponse`, on the `handleSSELine` call. The rest of the function already combines.

Already combined above the marker, and it stays:

- The signature is v7's: `parseSSEResponse(ctx, inferenceID, r, stream, receiptHandler)`. The call in `Send` already passes `req.Nonce`.
- Locals `pendingMeta`, `chunkedMeta`, and `mempool` (`sseMempoolRetention` keyed by `inferenceID`) stay. On EOF the stream is truncated when `!sawTerminator || pendingMeta`, so a meta event that said `More` and never finished is an error.
- This branch's `event` buffer and the `NoteEvent` lookup on the reader stay. `event = append(event, raw...)` stays above the call.
- `handleSSELine` below the loop is already v7's: it returns `error` and takes `pendingMeta`, `chunkedMeta`, and `mempool`. `countingReader` still has `frames *ChatFrameVerifier`, `Write` into the verifier, and `NoteEvent`.

Replace the marker with v7's call, then this branch's recount:

```go
if err := c.handleSSELine(line, stream, received, receiptHandler, &result, &writeErrLogged, &unexpectedLineLogged, &sawTerminator, &sawDone, &forwardedInference, &sawMeta, &pendingMeta, &chunkedMeta, &mempool); err != nil {
    return &result, err
}
if notifier != nil && line == "" && len(event) > len(raw) {
    notifier.NoteEvent(event)
    event = nil
}
```

The `}` that sits just after the marker closes v7's `if`. `NoteEvent` goes after that `if` and before the stream-size check. A blank line is one SSE event, including a chunk of a split `devshard_meta`. The recount uses that event. Reassembly of the mempool stays inside `handleSSELine`.

After this file compiles, every `parseSSEResponse` call needs the inference id. The auto-merged tests that v7 edited already pass `0`. `chat_frame_sign_test.go` is only on this branch, so its call is still the old arity: add `0` there too. A real inference passes `req.Nonce`, which is the id v7 stores on the retained tail.

#### `transport/rpc_chat.go`

Three markers, all the chat-frame verifier against the inference id. `chatFrameVerifier` is already outside the markers and stays. It still returns nil unless the request has a payload, `FrameSignerAllowed`, and a prompt hash.

1. The call. Pass the nonce and the verifier:

```go
result, err := c.parseChatStream(ctx, req.Nonce, cs, stream, receiptHandler, c.chatFrameVerifier(req))
```

2. The signature and the reader. Take both parameters, and keep the verifier on the reader:

```go
func (c *RPCClient) parseChatStream(ctx context.Context, inferenceID uint64, stream *connect.ServerStreamForClient[rpcpb.ChatFrame], streamWriter io.Writer, receiptHandler func(*host.HostResponse), frames *ChatFrameVerifier) (*host.HostResponse, error) {
    r := &chatFrameReader{stream: stream, frames: frames}
```

3. The gzip wrapper and the SSE parse. Keep `frames` on `countingReader`, and pass `inferenceID` through:

```go
cr := &countingReader{r: gz, frames: frames}
result, err := c.parseSSEResponse(ctx, inferenceID, cr, streamWriter, receiptHandler)
```

The block under that call already closes the verifier and stores `frames.Check()` on the result when `frames != nil`. Leave it. `chatFrameReader.frames` stays; the reader still feeds the verifier the gzip bytes it pulls from the Connect stream.

#### `transport/rpc_chat_test.go`

One marker, in `TestParseChatStream_ZeroFramesTruncated`. The call follows the signature from `rpc_chat.go`. The stream is nil, so there is no verifier:

```go
_, err := c.parseChatStream(context.Background(), 0, nil, io.Discard, nil, nil)
```

`0` is the inference id. The last `nil` is `*ChatFrameVerifier`. The assertion stays `require.ErrorIs(t, err, ErrSSEStreamTruncated)`.

#### `transport/inference.go`

One marker, at the end of the file. The two sides added different functions in the same place. The body above the marker already calls both: `s.startFrameSigning(w, req, resp)` before the receipt, and `writeMempoolTail(w, mempool, call.MempoolChunks)` for the tail. `InferenceCall.MempoolChunks` is already on the combined struct.

Keep both definitions, each closed once. Delete the extra `}` that the marker left after v7's function, or `writeMempoolTail` will have one brace too many.

- `frameSigningSink` and `Server.startFrameSigning` from this branch. Nil `ChatFrames` leaves the stream unsigned. A sink that can sign gets `SignFrames` with `NewChatFrameSigner` before the receipt, so the first signature covers the stream from the first byte.
- `writeMempoolTail(w, mempoolTxs, chunks)` from v7. When `chunks` is set it keeps `sseTailBudget.transmissible`, then writes a `devshard_meta` for each `sseTailBudget.prefix` and sets `More` until the tail is sent.

`startFrameSigning` does not replace `writeMempoolTail`. Signing covers the SSE bytes. The tail function only decides how that mempool is split across meta events.

#### `transport/chat_gzip_test.go`

One marker. This branch's side is empty: the rewrite of the sink deleted `TestChatFrameSink_GatewayUnpacksCoalescedStream`. v7's side is that test, with `parseSSEResponse` given an inference id of `0`. The helpers it uses (`gzipConcat`, `vllmTokenEvent`, `gatewayStream`, `relaySSELines`, `withChatGzipCoalesce`) already sit outside the marker in the combined test file.

The test does not compile on the combined `chat_gzip.go`. That file has no marker and the clean merge is this branch's signed sink. `ChatGzipCoalesceBytes`, `SetChatGzipCoalesce`, `chatGzipCut`, `oweFirstToken`, and `firstTokenReady` are absent. v7 did not change `chat_gzip.go` after the merge base; this branch replaced the ancestor's unsigned flush.

Put the cut back on the unsigned path, and keep the test.

- Restore `ChatGzipCoalesceBytes = 1024`, `SetChatGzipCoalesce`, and `chatGzipCut`. The live cut defaults to 0, which flushes every finished SSE event. v7's production code never calls `SetChatGzipCoalesce`; only this test does, via `withChatGzipCoalesce`.
- On the unsigned `FlushErr`, keep the ancestor's rule: after `FlushNow` (the receipt), the next finished event leaves immediately; later finished events stay in the gzip window until `chatGzipCut()` uncompressed bytes, or until `chatGzipCoalesceMax`.
- The signed path stays on `chunkTarget` and `SignEvery`. `SignFrames` still sees one finished event at a time. A larger gzip frame is several events in one chunk. It changes where the bytes are cut, and the event `NoteEvent` reports is still that one event.

Then take v7's test as the body of the marker. Its `parseSSEResponse` call already passes `0`. `TestChatFrameSink_GatewayUnpacksPerTokenStream` in the same file already passes `0` as well; leave that call.

### Fixture after the wiring

The merged state root is `v7`, and `StartRequiresFloor` rejects an unstamped start. `TestRPCClient_Send*` in `rpc_chat_client_test.go` still sends `StartTx` with no floor. v7's transport `TestMain` (`ssrf_guard_test.go`) pins the fixture protocol to `v6` for the whole package, which is how those tests start. A test that builds the state machine at `v7` has to seed a floor first.
