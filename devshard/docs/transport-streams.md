# Transport streams and body limits

How `devshard/transport` reads an inference stream, frames a chat over Connect, and bounds every body it accepts before it allocates. Routes, admission and retries are in [Transport](./transport.md); frame signatures are in [chat frame signatures](./chat-frame-signature-design.md). Tests are in `devshard/transport`.

## The SSE reader

`HTTPClient.parseSSEResponse` (`client.go`) reads `devshard_receipt` and `devshard_meta` events and forwards the other data lines to the client's stream.

### The tail after [DONE]

The host writes the OpenAI events first, including a terminal error envelope and `[DONE]`, and then appends `devshard_meta`, which carries the mempool with `MsgFinishInference`. The reader therefore never stops at `[DONE]` or at a failed write to the client (race loser, client gone): it drains to EOF so that Finish is on the response when `Send` returns, and it forwards no data line after an exact `[DONE]`. `[DONE]` is matched with `completionapi.IsExactDonePayload`, which `sseclass` and `ReceivedResponseHasher` share; do not introduce a looser match in one of them.

Only a line that could spell a `devshard_` key, literally or escaped, is decoded as an envelope. The `metaRaw` value goes straight to `UnmarshalJSON` so the body is not copied before its entry count is checked.

Tests: `TestParseSSE_ReadsMetaAfterErrorAndDone`, `TestParseSSE_WideEnvelopeCandidateIsForwardedAsData`.

### How a stream ends

| End | Result |
| --- | --- |
| EOF after `[DONE]` or a receipt | success, unless the receipt announced a chunked mempool (`mempool_chunks`) and the final `devshard_meta` chunk has not arrived: that is `ErrSSEStreamTruncated` |
| EOF before either | `ErrSSEStreamTruncated` |
| `io.ErrUnexpectedEOF` | broken transfer, an error even after a terminator |
| EOF with the context cancelled | the context error, unless `devshard_meta` already arrived |
| content but no `[DONE]` | logged, not counted as a second miss |

A clean EOF before a terminator is a truncation because a proxy or peer that closes early (HTTP/1.1 `Connection: close`, a wrong `Content-Length`, an early HTTP/2 `END_STREAM`, an idle timeout) looks like a normal end. The reader is a `bufio.Reader` for this reason: `bufio.Scanner` turns `io.EOF` into a nil error and the two cases become indistinguishable.

A cancellation (client disconnect, race resolved, drain) can surface as a clean EOF once the peer closes the body after the request is aborted. The receipt sets the terminator flag early, so without the context check a cancelled stream with no content would be scored as a successful empty response. The exception keeps `devshard_meta`: that mempool is the signed Finish and must not be dropped.

Tests: `TestParseSSE_UnexpectedEOFIsATruncatedStream`, `TestParseSSE_CancelledContextReportsCancellation`, `TestParseSSE_CancelledContextKeepsMetaTail`, `TestParseSSE_ContentWithoutDoneLogsButDoesNotMiss`.

### Line and stream caps

A line is capped at `MaxSSEEventBytes` including its newline (default `DefaultMaxSSEEventBytes`, 16 MiB) and a decoded stream at `MaxSSEStreamBytes` (default `DefaultMaxSSEStreamBytes`, 256 MiB). The line default leaves ample room above the widest chunk a client asks for (forced `logprobs`, `top_logprobs: 5`, `return_token_ids`) so that real traffic never hits it; lowering the cap or widening what is requested must keep that margin (`TestParseSSE_RealisticLogprobChunkStaysWellUnderTheCap`). A longer line is `ErrSSEEventTooLarge` and is never truncated, which would mis-parse protocol events. Returning the error aborts `Send`, and its deferred `Close` cancels the body so the host cannot keep writing into a discarded buffer. A line that arrived whole is handled before the stream total is checked.

`readBoundedSSELine` reads with `ReadSlice`. Its return value for a line that fits the reader's buffer is a view into that buffer, valid only until the next read; a longer line is copied fragment by fragment before the next `ReadSlice`. Memory held for an oversize line is at most the cap plus `sseReaderBufferSize` (64 KiB), whatever the host sends. A change that keeps the returned slice across reads has to copy it first.

Per stream, each kind of host fault is logged once (`sseStreamLogs`), so a flood of bad lines logs one warning.

Tests: `TestParseSSE_OversizeEventAbortsNearTheLimit`, `TestParseSSE_EventAtTheLimitStillParses`, `TestParseSSE_OversizeAfterReceiptStillFailsTheSend`, `TestParseSSE_StreamPastTheTotalBoundAborts`, `TestParseSSE_StreamDeliversTheLineThatCrossesTheBound`.

### A JSON answer to a streaming request

Older hosts answer with JSON. The body is read under `MaxJSONResponseBytes`, otherwise a host could bypass the SSE caps by choosing another content type and never stop writing. The whole response is the acknowledgement, so the receipt handler fires on it; without that the attempt would be voted as refused against a record the chain already advanced, and every verifier would reject the vote.

A chunked SSE mempool arrives in any order and keeps up to `maxSSEMempoolEntries` (4096) entries while the current Finish is still looked for. A JSON answer carries one list, which `decodeHostMempool` drops whole when it is longer than `types.MaxTxListSize` (128).

Tests: `TestHTTPClient_Send_JSONResponseStillDeliversTheReceipt`.

## The chat wire body

HTTP POST and Connect `Chat` send the same bytes (`marshalChatBody`). With a prompt or a height-sync section the body is an `InferenceRequestEnvelope`: the prompt is raw protobuf bytes in field 4 and the nested JSON has `"prompt":null`, so the prompt is not base64-encoded. A catch-up with neither stays whole-body JSON. Decoders accept both. A body whose first non-blank byte is `{` is JSON, and then height sync is absent; a top-level `message` key (the old JSON envelope) is rejected.

Tests: `TestUnwrapInferenceRequestBody_LegacyJSONStillDecodesBase64Prompt`, `TestUnwrapInferenceRequestBody_DeprecatedJSONEnvelopeRejected`.

## Chat over Connect

`rpc_chat.go` concatenates the `ChatFrame` chunks into one gzip stream and feeds the same SSE parser. The request envelope is gzipped like the unary clients, from `MinGzipBodyBytes` up; response frames are never compressed by the handler, so the chunks are not compressed twice.

- `maxZeroProgressChatFrames` (64) caps consecutive frames that decompress to nothing, such as five-byte empty DEFLATE blocks.
- The stream fails at the `maxEmptyChatFrames`th (64th) frame with an empty chunk, counted over the whole stream; later data does not reset the count.
- The compressed-byte budget counts the signature and per-event counts carried beside each chunk (`chatFrameWireMeta`), and allows `chatCompressedSlackBytes` for gzip overhead above the decoded limit.
- The reader aliases `msg.GetChunk()` without copying. This is safe only because `Receive` is called again only when the buffer is drained.
- A gzip reader is reset onto `emptyGzipHeader` before it goes back to `chatGzipReaderPool`, so the pool does not keep a response body and its read buffer alive. A reader whose reset fails is not pooled.
- An error before the first frame stays a bare error; after it, it keeps the frame diagnostics.

A chat attempt is retried only when it delivered nothing to the client and spent nothing (`chatAttemptEffects`); see [Transport](./transport.md#retries-over-connect).

## Size caps

The server authenticates at most `DefaultMaxBodySize` (10 MiB) of decompressed bytes, which also covers chunked bodies and deployments without the public proxy. `MaxHostRequestBytes` is the cap the public proxy and versiond-router enforce, so the sender checks prompt plus catch-up against it. `DiffsWithinWireBytes` always returns at least one diff: a single oversize diff still moves instead of stalling the walk.

| Read cap | Value | Used for |
| --- | --- | --- |
| `DefaultRPCReadMaxBytes` | 16 KiB | handshake and ordinary unaries (`PeerConnConfig.ReadMaxBytes` overrides) |
| `DefaultRPCQueryReadMaxBytes` | 10 MiB | `GetDiffs` responses |
| `DefaultRPCLargeReadMaxBytes` | 10 MiB | `GetMempool` responses, dispute unaries, gossip txs |
| `DefaultRPCPayloadMaxBytes` | 64 MiB | `GetPayload` without a per-inference limit |
| `DefaultRPCPayloadSendMaxBytes` | 512 MiB | `GetPayload` server send |

`GetPayload` picks the smallest client bucket that fits `PayloadReadLimit(maxBytes)` as a backstop, then checks prompt plus response after decoding, as `cappedReader` does on the HTTP path. An oversize result is dropped with `ResourceExhausted`, not truncated. Both transports must keep the same limit.

Gzip is replaced by a capped reader (`WithGzipReadCap`): the stock connect-go reader drains an over-limit message to the end, so a small compressed body could expand without bound. `cappedGzipReader` stops after the read cap plus one byte, which is what connect consumes before it declares the message over the cap, and then returns `errGzipInflateCap`; `WithReadMaxBytes(0)` means unlimited and must not become a one-byte cap.

`MaxHostRequestBytes` counts the wire form: diffs travel base64 inside JSON (`base64Bytes`, `diffWireBytes`), the prompt travels as raw bytes in envelope field 4 (`PromptWireBytes`), and `envelopeBytes` covers framing generously. `DiffsExceedWireBytes` stops as soon as the limit is passed, so the walk is bounded by the limit and not by the history. `ErrHostRequestTooLarge` is a request no host can be sent.

`MaxJSONResponseBytes` (16 MiB) bounds a non-stream POST response and a mempool page, matching the gateway's per-request body ceiling. `readBoundedResponseBody` reads one extra byte and fails with `ErrResponseBodyTooLarge` instead of truncating. The body kept from a failed response is cut at `maxErrorBodyBytes` (64 KiB) because it reaches an error string, a metric label and a log line.

Tests: `TestHTTPClient_POSTResponseSizeLimit`, `TestReadBoundedResponseBody_RejectsOversizeInsteadOfTruncating`.

## Decoding within budget

Every peer request or response that carries diffs or txs is counted before it is decoded, because an empty record costs three bytes on the wire and one element of memory after decoding.

- A challenge page holds at most `MaxDecodedDiffs` diffs; owner chat and the verify RPCs hold at most `CatchUpMaxDiffs`, one catch-up chunk plus the target. `CheckDiffsPayload` and `CheckTxsPayload` count diffs, txs and tx entries in the protobuf before `proto.Unmarshal`.
- `CatchUpLimits` scales the entry budget down to `CatchUpMaxDiffs` and keeps the page value for txs, because the owner packs every pending tx into one diff. Vote-heavy chunks stay bounded by the scaled entry budget.
- JSON bodies are probed with both decoders in use before `json.Unmarshal` (`CheckDiffsJSONBody`, `CheckTxsJSONBody`). The two fold case differently (`encoding/json` also maps U+017F to `s` and U+212A to `K`), so a key either maps onto the probed field is counted. A repeated key is counted at each occurrence, because the decoder fills the earlier array even when a later one replaces it.
- The budgets have a floor set by honest traffic: a full page or catch-up chunk of heartbeats carries one heartbeat per diff with one `sync_vector` entry per slot, at the current `MaxGroupSize`. Tightening a limit or raising the group size must keep that page admissible (`TestDecodeBudgetsFitHonestHeartbeats`).
- The probes report only limit errors. A body that does not parse is left to the real decoder, which a bound host does not run on challenge diffs.

Tests: `TestRejectDeprecatedJSONEnvelopeKeysKeepsItsVerdicts`, and `http_decode_bounds_test.go`.

## Diff pages

`GetDiffs` returns one page; a wider range is `ErrDiffPageLimit`, and `GetDiffPages` walks it, handing each page to the callback before asking for the next so the range is never held in one slice. Each request asks for at most one nonce page, a byte-budget rejection halves the window, a single diff is always one page, windows the peer stores nothing for are skipped, and a callback error stops the walk and is returned unwrapped.

- `ErrDiffPageOversized` means the response broke the server's page rule: more than `DiffPageMaxNonces` records, or several records over `DiffPageMaxBytes`. Only a faulty or hostile peer sends one.
- `maxDiffPageBodyBytes` is the larger of `DiffPageMaxBytes` and `DefaultMaxBodySize`, plus per-record JSON overhead, since a single larger diff reached the host in a request body of at most `DefaultMaxBodySize`.
- `checkDiffPageTxs` counts txs and entries over the whole page before any record is decoded. Hosts pack pages by bytes only, so an honest page of many small txs can trip it; the error is then `ErrDiffPageLimit` and the window halves. A single record always passes, and a record that does not parse is left to its own decode.

Tests: `TestHTTPClient_GetDiffPages_HalvesAShortWindowOverBudget`, `TestHTTPClient_GetDiffPages_RejectsMoreRecordsThanOnePage`, `TestHTTPClient_GetDiffPages_AcceptsASingleDiffOverTheByteBudget`.

## Stored wires and challenge pages

`DiffJSON.Txs` is the protobuf of `DiffContent`: the nonce field followed by the txs. The stored `txs_proto` is only the repeated txs field, so a challenge page is built by prepending the nonce field (`DiffWireTxs`), without decoding, and nonce 0 is still written although `proto.Marshal` omits a zero. JSON and Connect must emit the same bytes (`marshalDiffWireTxs`).

- Over Connect, `ChallengeReceiptWires` encodes a page straight into Connect's send buffer and drops it. A retry reads it again through `reload`, so no second copy is held while the executor applies the page; with a nil `reload` the page is kept. The encoding equals `proto.Marshal` of the request; `challengeBody.parts` emits framing through one scratch buffer, so the consumer must use each part before it returns, and `signatureMessage` hashes the same bytes without building the body.
- Over HTTP, `PrepareChallengeCatchUp` marshals the body once and keeps it for retries; it ignores `reload` and holds no reference to the diffs.
