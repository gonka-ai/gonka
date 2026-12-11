# Chat-frame merge onto devshard/v7

**Status:** `ak/devshard-sparse-chat-frame-signatures` is merged with `upstream/devshard/v7` at `520871645`. Protobuf field numbers, session config, the transport wiring, and the gateway port are resolved.

The chat-frame gateway code from this branch lived in `devshard/cmd/devshardctl`, which v7 deleted. It is still on the first parent of the merge (`5bee3b08f`). The transport package is combined, and the gateway now applies the schedule, publishes the session fields, logs the frame check, and stalls on content-token throughput.

## What the merge already resolved

`devshard/v7` had already taken the next protobuf numbers this branch was using. The chat-frame fields continue after those.

| Message | v7 already uses | chat-frame fields now |
| --- | --- | --- |
| `DevshardEscrowParams` | `apply_sampled_pass_count = 19`, `heightsync_timeout_clock = 20` | `chat_frame_join = 21`, `chat_frame_sign_every = 22` |
| `DevshardEscrow` | `heightsync_timeout_clock = 19` | `chat_frame_join = 20`, `chat_frame_sign_every = 21` |
| `SessionConfigProto` | `heightsync_timeout_clock = 11` | `chat_frame_join = 12`, `chat_frame_sign_every = 13` |

`DefaultSessionConfig` uses v7's named timeouts (`DefaultRefusalTimeoutSeconds` is 10, `DefaultExecutionTimeoutSeconds`, `RefusalProofWindowSeconds`) and this branch's `ChatFrameJoin` and `ChatFrameSignEvery`. `EscrowSessionFields` and `SessionConfig` carry `HeightsyncTimeoutClock` as well as the two chat-frame fields.

## Gateway

v7 removed `devshard/cmd/devshardctl` (`refactor(gateway): implement a new gateway`, `#2166`, and `refactor(devshard): remove devshardctl`). This merge keeps that deletion. `devshard/cmd/gateway/shadow` is the shadow runner. Chat-frame code does not go there.

The behavior to port is `5bee3b08f:devshard/cmd/devshardctl/chat_frames.go`, the `ChatFrames` field set in `proxy.go`, the status fields next to it, `logChatFrameCheck`, and the `chat_frames` / `chat_frames_signed` / `chat_frame_token_counts` fields on the completed-attempt log in `redundancy.go`.

These pieces are already on the merged tree. The gateway only has to set the schedule and read the check:

- `user.InferenceParams.ChatFrames`. Nil means the executor sends unsigned per-event frames.
- `user/session.go` copies `ChatFrames`, `PromptHash`, and `FrameSignerAllowed` onto `host.HostRequest` when it sends.
- The transport signs on the executor and fills `host.HostResponse.ChatFrames` (`host.ChatFrameCheck`) on the way back.
- `types.SessionConfig.ChatFrameJoin` and `ChatFrameSignEvery` are the values frozen at escrow create.

`Join` and `SignEvery` differ per escrow. `api/routes.go` builds `InferenceParams` before the race has chosen one, so the final schedule is applied where the nonce is committed, in `registry/session.go` `nonceStream.Advance`, which has both the request params and `s.session`.

### 1. Process switch and the two request headers

`GATEWAY_CHAT_FRAMES` is the process default. Unset means enabled. `1` / `true` / `on` / `yes` enable. `0` / `false` / `off` / `no` disable. Any other value disables and does not fail process start. `readStrictBool` is the wrong reader: `strconv.ParseBool` rejects `on` / `off` / `yes` / `no`, and a bad value aborts startup. Parse this variable with the same vocabulary as `parseChatFramesEnabled` in the old `chat_frames.go`, in `devshard/cmd/gateway/env/env.go`, stored on `env.Values` as a bool that defaults to true.

Two headers, read in `api/routes.go` when `race` builds `InferenceParams`, next to `LogprobsOptimizationOverride`:

- `X-Devshard-Chat-Frames` overrides the process default for this request. An unrecognized value disables signing for this request only.
- `X-Devshard-Chat-Frame-Join` overrides `Join` for this request when it is a positive integer. Absent, zero, or not an integer keeps the session `Join`. `SignEvery` is never taken from a header. A value above `transport.MaxChatFrameJoin` is stored as given; the schedule clamps it.

Carry those two decisions on `user.InferenceParams` until the session is known: a bool for enabled, and `uint32` for the join override (zero means none). `ChatFrames` itself stays nil at this step.

### 2. Schedule on the bound session

In `nonceStream.Advance`, after the intent's params are accepted as `user.InferenceParams` and before they are returned to `PrepareInferenceFn`:

```text
params.ChatFrames = chatFrameSchedule(enabled, session.SessionConfig(), joinOverride)
```

`chatFrameSchedule` is the old `chatFrameScheduleForInference`:

- disabled returns nil
- `Join` is the session value, replaced when the override is positive, then filled from `types.DefaultChatFrameJoin` when still zero, then clamped to `transport.MaxChatFrameJoin`
- `SignEvery` is the session value, filled from `types.DefaultChatFrameSignEvery` when zero, then clamped to `transport.MaxChatFrameSignEvery`

A retry or a second attempt on the same request uses the same params, so the same schedule. A request that moves to another escrow is committed again through `Advance`, so it picks up that escrow's `Join` and `SignEvery`.

`user/session.go` already copies the pointer onto the host request. No change there.

### 3. Status

`statusSessionConfig` in `api/views.go` already publishes `heightsync_timeout_clock` from `types.SessionConfig`. Add `chat_frame_join` and `chat_frame_sign_every` from the same frozen config. Extend the status JSON assertion in `api/routes_test.go` and the `presentKeys` list in `api/fixed_keys_test.go`, which already requires `heightsync_timeout_clock`.

The status shows the session values. It does not show one request's header override or the process switch.

### 4. The frame check on a finished attempt

`api/dispatch.go` `escrowTarget.Send` already holds `*host.HostResponse` and wraps it in `hostReply`. `engine.Response` today exposes `Confirmed`, `ConfirmedAt`, `ReleaseFinish`, and `FinishTx`. Add the check to that interface, implemented by `hostReply` as `reply.ChatFrames`, and by the test fakes (`fakeResponse` in `engine/attempt_test.go`) as a zero check.

`engine/attempt.go` records `response.Confirmed()` after `Send`. Record the check beside it on `attemptState`, and copy it onto `AttemptOutcome` in `outcome`.

`journal/render_race.go` `appendAttemptDeliveryFields` is the finished-attempt line (`attempt finished`), the successor of `redundancy.go`'s `send_completed`. Add, through `internal/logkey`:

- `chat_frames` from `Frames`
- `chat_frames_signed` from `Signed`
- `chat_frame_token_counts` from `TokenCounts`, only when the slice is non-empty

`logChatFrameCheck` warned, and still should, as its own lines rather than fields on every finish:

- `Invalid` set: `chat_frame_signature_invalid`, with frames, signed, token counts, and the error
- `TokenCountMismatch`: `chat_frame_token_count`, with the claimed count and `ContentTokens`
- `DoneWithoutFinish`: `done_without_finish`

A check with no signed frame (executor that predates frames, or signing disabled) logs none of the signature lines. `DoneWithoutFinish` is about the SSE body, so it is logged either way. Emit these from `renderAttemptFinished` when the outcome carries the check. Probes do not reach this line.

### 5. Inter-chunk stall

The stall after output has started is content-token throughput. A 30-second gap between chunks, counted as one token each, is 2 tokens a minute. That rate is already too slow to treat as a live stream. The floor is 10 content tokens a minute. A finalized sample under that floor is the same signal as today's 30-second inter-chunk stall, and it takes the same path.

`Join` does not scale `engine_inter_chunk_stall_ms`. One forwarded frame can hold `Join` content tokens, so a silence between frames is not one token interval. The tokens inside the frame are what the rate counts.

**Before the first content token** there is no rate. `writeOffAt` in `engine/liveness.go` still adds `InterChunkStall` (30s, `engine_inter_chunk_stall_ms`) to the receipt deadline and the first-token deadline. That still frees the seat. It still does not cancel the attempt.

**After content has started,** `silentAtEnd` in `engine/report.go` today asks whether `completed - lastContent` reached 30 seconds, and `racedTerminal` rewrites a client cancel to `TerminalStalled` (`limits.DecodeStalled`). A sample under 10 tokens a minute uses that rewrite. A crowned winner is still left running, and a second host is still not dispatched for the stall. The 30-second gap stays inside that path as the immediate case: 30 seconds with no content token cannot fill a 10-token minute, so a dead stream is still named at 30 seconds, at the gap, ahead of the next minute boundary.

**What is counted.** Content tokens, by the same test `choiceSource` already uses (`content`, `reasoning`, `reasoning_content`, a non-empty `tool_calls`). `scanChunk` records only whether a chunk had any content, and `contentChunks` increments once per such chunk. Walk every SSE event in the forwarded bytes (`filters.EachSSEDataPayload`) and count each content event as one token, stamped when the gateway forwards the frame. A joined frame of `Join` events is `Join` tokens at that one time. `usage.completion_tokens` is the model's own total and is not this rate.

**Window.** A 60-second sliding window of those timestamps. The estimate is how many content tokens fall in the last 60 seconds. It is finalized once a minute: on the minute boundary the race reads the window and keeps that sample until the next boundary. The first partial minute is not a sample. From the first full minute on, a sample below 10 is the stall signal. That includes a stream that never goes quiet for 30 seconds: one token every 7 to 29 seconds is 2 to 8 tokens in the minute. The window is the last minute, so a fast prefix does not carry a slow tail.

**Tests**, beside `liveness_consumers_test.go` and the `racedTerminal` cases in `race_test.go`:

| Sample | Result |
| --- | --- |
| 9 content tokens across a finalized minute | `TerminalStalled`, the same rewrite as a 30-second tail gap |
| 10 content tokens in that minute | the throughput signal stays clear |
| one joined frame of 5 content tokens every 30 seconds | 10 a minute, signal stays clear, `InterChunkStall` stays 30 seconds |
| one token every 20 seconds across a finalized minute | stalled, with no single gap of 30 seconds |
| 30 seconds with no content token | stalled at 30 seconds |
| the client holds a write for 30 seconds | still the client's hold, not the host's rate (`TestAClientHoldingAWriteIsNotBookedAsTheWinningHostsSlowChunk`) |

### 6. Tests

`chat_frames_test.go` moves with the code it locks, split by package:

| Old test | New home |
| --- | --- |
| `TestConfigureChatFramesFromEnv` | `devshard/cmd/gateway/env` |
| header enable, header join, nil schedule when disabled, clamp at `MaxChatFrameJoin` | `devshard/cmd/gateway/api` for the headers, `devshard/cmd/gateway/registry` for `Advance` applying the session config |
| `logChatFrameCheck` cases: invalid signature, token-count mismatch, `[DONE]` without `finish_reason`, probe skipped | `devshard/cmd/gateway/journal` |

`chunk_cadence_test.go` does not move as a file. v7 already has the gap measurements in `engine/attempt_cadence_test.go` (`maxChunkGap`, the silence before `[DONE]`, a role-only chunk). `TestInterChunkStallDeadline_ScalesWithJoin` is the multiplier this plan drops. `TestOutputTokenThroughput_SlidingWindowWarnsOnce` only logged `output_token_throughput` and left the attempt running; the new signal is the `TerminalStalled` rewrite in the table under step 5. Rewrite that case there.

`redundancy_empty_stream_test.go` has no chat-frame assertion. It is the old SSE classifier (`TestSseChunkHasContent`, empty streams, capability errors). v7's `engine/classify_test.go` already covers that. Leave the file deleted.

### 7. Left as they are

- `devshard/cmd/devshardctl` stays deleted.
- `engine.EscalationPolicy.InterChunkStall` stays 30 seconds and is not multiplied by `Join`.
- A crowned winner that goes quiet is still not rescued, and a second host is still not dispatched for this signal.
- The transport signer, the verifier, and `FrameSignerAllowed` stay where the merged tree already has them. The gateway does not reimplement them.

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
