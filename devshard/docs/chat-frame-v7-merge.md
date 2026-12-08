# Chat-frame merge onto devshard/v7

**Status:** `ak/devshard-sparse-chat-frame-signatures` is merged with `upstream/devshard/v7` at `520871645`. Protobuf field numbers and session config are resolved. The gateway port and the transport wiring are not.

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

The transport package is this branch's. It was not combined with v7. Two exceptions, both so the merged callers still build:

- `request_size.go` and `request_size_test.go` from v7. The merged `user/session.go` calls `DiffsExceedWireBytes`, `InferenceRequestFits`, `MaxHostRequestBytes`, and `ErrHostRequestTooLarge`.
- `transport/rpcpb/session.pb.go` regenerated from the merged `session.proto`. v7 added `GetMempoolResponse.next_after = 2`. The chat-frame fields on `ChatFrame` were already on this branch. No field number collided.

### What v7 changed, and why

v7's transport edits that overlap this branch are bounds and packing, not a second signature design.

**Chunked mempool tail and chunked `devshard_meta`** (`refactor(devshard): unify transaction decoding and prompt hashing`, `#2348`). A finish can carry a mempool tail larger than one HTTP/2 frame. `writeMempoolTail` now takes a `chunks` flag and sends only the prefix `sseTailBudget` allows, then continues while `meta.More` is set. `handleSSELine` returns an error and tracks `pendingMeta` and `chunkedMeta`, so a meta event split across frames is one event. The inference id is an argument of `parseChatStream` and `parseSSEResponse` because the retained tail is keyed by that inference.

**Gzip coalesce** (`perf(devshard): keep the chat gzip window across flushes`, `#2095`). The first content token is flushed at once. Later tokens stay in the gzip window until `ChatGzipCoalesceBytes`. `TestChatFrameSink_GatewayUnpacksCoalescedStream` locks that the gateway unpacks the packed frames back to the same SSE bytes. This branch's `chat_gzip.go` does not have that cut, and the test is not in the tree.

**Decode bounds** (`fix(devshard): bound SSE response decoding and folding`, `#2309`, and the host-tx bound in `#2289` and `#2356`). Page and body sizes are checked before they are folded. `request_size.go` is the piece of that already on this merge, because session catch-up calls it.

**Header time** (`devshard async header time`, `#2098`) is outside these five files. It is already in the merged host, user, and session config. Transport on this branch does not yet speak `ObservedTimeMs` on the client path that v7 added beside it.

### Where that still conflicts

These are the differences between this branch's files and `520871645`. The working tree has this branch's side.

**`transport/client.go`, the SSE read loop.** This branch calls `handleSSELine` for its old argument list and, on a blank line, `notifier.NoteEvent(event)` so the frame verifier counts tokens with the same event the executor signed. v7's `handleSSELine` returns an error and takes `pendingMeta` and `chunkedMeta`. Keep v7's call, including the error return, and keep `NoteEvent` after a line that finishes an event.

**`transport/inference.go`, end of the file.** This branch adds `frameSigningSink` and `Server.startFrameSigning`, and calls it before the receipt so the first signature covers the stream from the first byte. v7 replaced `writeMempoolTail` with the budgeted chunked tail. Both functions stay. `startFrameSigning` is not a replacement for `writeMempoolTail`.

**`transport/rpc_chat.go`.** This branch's `parseChatStream` takes a `*ChatFrameVerifier` and wraps the gzip reader in `countingReader{frames: frames}`. v7's `parseChatStream` takes `inferenceID` and passes it to `parseSSEResponse`. The merged signature takes both, and the verifier is still attached only when the request names an allowed signer.

**`transport/rpc_chat_test.go`.** `TestParseChatStream_ZeroFramesTruncated` calls the old `parseChatStream`. It follows whatever signature the merge of `rpc_chat.go` lands on.

**`transport/chat_gzip.go` and `chat_gzip_test.go`.** Bring v7's coalesce cut and `TestChatFrameSink_GatewayUnpacksCoalescedStream` in beside this branch's signer. The signer still has to see one event at a time. Coalesce changes frame boundaries, not the event `NoteEvent` reports.

The merged state root is `v7`, and `StartRequiresFloor` rejects an unstamped start. `TestRPCClient_Send*` in `rpc_chat_client_test.go` still sends `StartTx` with no floor, so those tests fail with `stamp is not the height-sync floor` until the helper seeds a floor the way v7's own chat tests do. That fixture update is part of wiring this transport onto v7, not a separate signature change.
