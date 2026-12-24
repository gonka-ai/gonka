# `api` — the HTTP boundary

The `api` package owns the HTTP surface: routes, authentication, admission, the response cache, the client writer, error mapping and the admin routes. Read this before you add a route or change what a client sees.

The only package that speaks HTTP to a client, and the one that decides what a failure looks like from outside.

## What it owns

| File | What it holds |
| --- | --- |
| `routes.go`, `server.go` | the route table and the server; every route names its own label and whether the operator kill switch exempts it |
| `middleware.go` | authentication, body limits, request ids |
| `admission.go` | the chain check a request passes before it is queued |
| `limiter_slot.go` | the limiter slot and token budget a request holds until both its handler and its race are done |
| `stream.go` | `clientStream`: the writer the race streams through, and the fold for a non-streaming client |
| `buffer_budget.go` | the ceiling on the bytes every non-streaming reply holds at once |
| `cache.go` | the response cache, keyed on everything that varies the answer |
| `cache_index.go` | the index from the nonce that won a reply to its entry, the set of verdicts that arrived before their reply, the removals built on them and the entry points the composition root calls |
| `cache_policy.go` | the `Cache-Control` request directives |
| `errors.go` | which error becomes which status |
| `admin*.go` | the operator surface: escrows, overrides, quarantine, accounting resets |
| `capture.go`, `inspect.go` | sampled request capture for diagnosis |
| `dispatch.go`, `timeouts.go` | the adapters that join a registry session to the race and to the vote path |
| `usage_bounds.go` | the upstream request terms and the comparison of signed Finish counts with the measured reply and request |

## Boundaries

- **The gateway's own limiter answers 429, and so does a caller past its share of the request-body budget; a full shard answers 503.** A quota the caller exceeded is theirs to slow down; no room on the shard is not, and neither is a model whose weight-derived limit is zero.
- **A reply is folded as it arrives**, so a non-streaming request holds the answer being assembled rather than the stream it came from. Past the process-wide ceiling it is refused with 503 rather than held until the kernel intervenes.
- **The status is chosen from the assembled body, not before it.** A body the assembler could not fold is answered as a failure, not as a 200 carrying an error object.
- **`clientStream` is written by attempt goroutines after the handler has returned**, so every path through it takes the lock and stops once closed, and every way a reply ends closes it: `Close`, `Fail`, `closeUnstarted` on a race that failed before the first byte, and `discard`. A late write is dropped and charges the buffer budget nothing.
- **The admin surface is disabled entirely when no admin key is set** — including escrow creation.

## What the server is given

`Deps` is everything the boundary reads or calls. `New` requires every field except `Version`, `RequestIDs`, `StopTokenVocabulary` and `PromptTokens`. The first two default to empty and to a random id generator; a nil `StopTokenVocabulary` refuses every request that carries `stop_token_ids`, since no id can be proven inside the model's vocabulary without it (see [`filters/README.md`](../filters/README.md), "Stop token ids"); a nil `PromptTokens` checks no prompt against its model's context length, which is what the composition root wires without a chain to read a tokenizer pin from.

`Operations` holds the lifecycle actions the operator routes trigger. They span the chain client, the escrow manager and the registry, so the composition root implements them and this package only calls them.

`admission` is the pre-queue chain check. Relaxed proof-of-compute mode is read at three further sites: the capacity fold in `main` (`modelCapacity.ModelWeights`), and the race's own bypass and generating checks in `engine`.

`Journal` receives the request lines. The boundary builds a `journal.RequestLine` on the handler goroutine, reading the client stream's byte count under the stream's mutex (`api/stream.go`), because attempt goroutines can still write the stream, and the [`journal`](../journal/) renders it.

## Authentication and the kill switch

`credentials` is one request's resolved identity, computed only where an answer is used: `resolveCredentials` returns an empty value when no `Authorization` header was sent, so an unauthenticated request never reaches a key comparison at all, and a route that needs neither answer never compares a key.

`keyGate` hashes both the presented bearer and every configured key before comparing them, and compares against all of them, so the time taken does not depend on which one matched. The scheme is read in any case (`bearer`, `BEARER`), as RFC 9110 defines schemes; the key itself stays case-sensitive, and a header that is not exactly a scheme and one key is refused (`bearerKey`).

**A request is attributed to its key, never by the key.** `keyGate.match` also returns the presented key's SHA-256, which on a match is the configured key's, and `credentials.caller` names the request by the first eight hex characters of it, `admin` for the admin key alone and `none` when no configured client key matched, an unknown key included. The `request finished` line and the limiter's refusal line carry it as `api_key_id` ([`docs/observability.md`](../docs/observability.md), "The request record"); an operator maps an id back to a key with `printf %s "$KEY" | sha256sum | cut -c1-8`. The id is a prefix of a digest the gate already computes, so it is stable across a reordered or shortened key list and costs no second hash.

`requireAdmin` is where the admin key comparison lives, on the operator routes themselves rather than in a blanket middleware. With no admin key configured the whole surface answers 404.

`enabled: false` is the operator kill switch. Routes marked `alwaysOn` — `/metrics`, `/healthz`, `/v1/status` and the operator surface — stay reachable through it: a healthcheck may read `/v1/status`, and a gateway switched off on purpose is not unhealthy.

## Reading a body

- `chatIngestLimit` stops a body at the socket that the filters would reject after buffering it.
- `adminIngestLimit` bounds every operator body; the largest of them is a settings patch.
- `bodyReadTimeout` is armed per request rather than as `http.Server.ReadTimeout`, which stays armed for the whole exchange: there it would expire mid-response and cancel the request a long stream is still writing for.
- `bodyReadStart` is where every body begins, wide enough that an ordinary chat request is read into one buffer. It is a constant and never the declared `Content-Length`: the body read happens before the model is authorised, admission and the limiter, so a reservation taken from a header would let an unauthenticated request that sends no bytes at all hold memory for the whole `bodyReadTimeout`. A body larger than the start grows the way `io.ReadAll` grows one, which keeps the memory held within a constant factor of the bytes actually received; `chatIngestLimit` is what bounds the body.
- `readBody` bounds ingest with `http.MaxBytesReader` rather than `io.LimitReader`: it returns a typed error the status mapper recognises, and it marks the connection so the server stops reading a hostile body instead of draining it. The read deadline is cleared again before the response begins, so only the read is bounded. A writer that neither carries a deadline nor unwraps to one reports `ErrNotSupported`, and the size bound stands alone.
- A body that does not arrive whole — the read deadline fires, the client leaves or its stream breaks — is the client's failure: `bodyReadFailure` turns it into a `BodyReadError`, which answers 400 with a message that names no socket address, and `refusalWriter.write` logs it once as the Warn line `request body not received: connection closed` through the journal. `net/http` cancels the context of the whole connection when a read on it fails, and every later request on that connection inherits the cancellation, so the reply carries `Connection: close` and the connection is not reused. `bodyReadFailure` also expires the read deadline again, for this failure, for a body over its limit (still 413, which `MaxBytesReader` already closes on) and for a body the request-body budget refused (still 503, `ErrRequestBodiesFull`) or one past the caller's share (429, `ErrCallerBodyShareFull`), neither a `BodyReadError` because the client did nothing wrong: the server drains an unread body after the handler returns, and without a deadline that drain waits on a client that has stopped sending.
- `reachesAnyModel` refuses, before a byte of the body is read, a caller whose credentials reach no model: no key while no model is `open`, or a client key while no model is `open` or `api_key`. The model is only known from the body, but whether any model is open to the caller is not, so in the default configuration, where every model is admin-only, a request without a key buys no memory at all.
- `requestBodies`, a `BufferBudget` sized by `max_buffered_request_bytes`, bounds every chat body being read and normalised at once, so a slow or stalled upload cannot fill the heap. `readAll` charges each read's bytes before keeping them and answers `ErrRequestBodiesFull` (503) when they do not fit, giving back what it had charged; `chat` gives the body's bytes back as soon as `NormalizeRequest` returns, whether it accepted or refused the body, for every caller. A request waiting at the limiter, in a cached reply or in a race holds none of the budget: the limiter caps how many requests wait (`admission_queue_per_slot` per concurrency slot, unbounded at 0) and, separately, the bytes of the normalised bodies they hold (`max_queued_request_bytes`, charged inside `AcquireForModel` from `len(normalized.Body)`; a request past it gets `limits.ErrQueuedBytesFull`, answered 503 with the `noHostRetryAfter` `Retry-After` through `shardHasNoRoom` and counted as `queue_bytes` by `limiterRefusal`), and the budget does not count the normalised body a waiting request holds. The budget is also split by caller: `callerShare` charges each read to `credentials.caller()` as well, and answers `ErrCallerBodyShareFull` (429, with the same `Retry-After` as a full budget, and before the budget itself is checked) once that caller holds the smaller of `max_buffered_request_bytes_per_caller` and `max_buffered_request_bytes`, so one key that uploads bodies and then stalls holds at most its share until `bodyReadTimeout` ends the read, and another caller is still admitted. Every keyless request is one caller, and a request with an unknown key counts as keyless, so neither is exempt. The authenticated admin key (`credentials.admin`) is the operator's own and takes no share (`bodyShareLimit` gives it the whole of `max_buffered_request_bytes`): its bodies count only against that budget, which is what keeps the default `admin_only` gateway, where every body that is read is the admin's, from being limited to one share. That budget never refuses the admin key's bodies either (`callerShare.asAdmin`), so no set of callers can lock the operator out, but their bytes are still charged, so other callers are refused while the admin's bodies fill it. A body that is not its caller's only one in flight also stops `reserved_buffered_request_bytes` short of the budget (`withheldLocked`), which never holds back more than the budget less one share, so callers already holding a body keep one share: one caller's further bodies cannot reach into that tail, while distinct callers sending one body each can still fill it, and then only the admin key passes the full budget.
- `Server.normalize` runs `NormalizeRequest` only while fewer than `max_concurrent_normalizations` run; past the cap it answers `ErrNormalizationsFull` (503 with `Retry-After`) at once rather than queueing, before the filters see the body, so `chat` writes no filter-rejection capture for it. The admin key is never turned away, though its normalisations count. It times `NormalizeRequest` on `Server.now`, the clock the race is timed on, and that duration is the request line's `normalize_us`.
- `baseWriter` walks the `Unwrap` chain down to the writer the server owns, because `MaxBytesReader` marks a connection by type-asserting its writer: handed a wrapper it cannot see through, it leaves the server draining a hostile body it has already refused.
- `HTTPServer` sets neither `ReadTimeout` nor `WriteTimeout`. Both are absolute deadlines over an exchange that outlives the request, and either would cut an SSE stream mid-answer; the body read carries its own deadline instead, armed and cleared per request in `readBody`, and every write to the client carries a rolling one ("Streaming the reply").

## The route table

Each `route` is one registered pattern. An empty label means the route is not instrumented, which is how `/metrics` stays out of its own counters and a container healthcheck on `/healthz` stays out of the request series; `alwaysOn` exempts a route from the operator kill switch; `otherRouteLabel` is the single label every unmatched path folds into.

`/v1/admin/devshards/import` carries the templated `/v1/admin/devshards/{id}` label: the established series covers this path under the same name, and a label of its own would split the panel that reads it.

`handleDevshardChat` pins the race to one escrow, and refuses a pin the gateway no longer routes to as an unknown devshard (`ErrUnknownDevshard`, 404).

`routableModel` refuses an unroutable model before it can take a limiter slot or an input-token budget, and fails closed on an empty registry. A model the operator offers — named in `models`, via `config.Config.Offers` — answers the same `ModelUnavailableError` as an empty registry when nothing currently routes to it; a model nobody offers answers `UnsupportedModelError` instead.

## What the boundary hands the engine

`Sessions` adapts the live escrows to the engine's two outbound boundaries: the target a race dispatches through, and the poster that settles the nonces the race left unfinished. The `escrows` interface it reads has two lookups that differ on a retired escrow — see `rules.md`, "4. Routing and settlement read the escrow set asymmetrically".

- `Target` resolves one escrow per race, because an escrow can rotate out between the pick and the send. Its release keeps the escrow draining rather than closed until the race's vote is posted.
- The target carries the session's allowance into served-stream binding. The adapter captures `engine.ServedText` in `JudgeUsage` so the session can compare the signed counts with the [byte bounds](../../../docs/inference-lifecycle.md#gateway-byte-bounds) without a chain lookup. The comparison uses the signed input count even when the Finish is already in the session record.
- `Send` hands the stream on unwrapped: the transport flushes each SSE line through an `http.Flusher` assertion on it, and a wrapper would leave a crowned winner's bytes in the server's buffer. `ProcessResponse` is applied for a reply that arrived beside an error too.
- `divergedState` reads a post state root the escrow cannot accept from either side of the wire: the host reports it as a diff it could not apply, the session as a hash that differs from the local root.
- `Poster` resolves the vote poster for one escrow and the params its race committed. A retired escrow still resolves: its committed nonces have no other settlement path.
- `escrowVotes.payload` rebuilds what the host was asked for with `Payload` in [`devshard/gatewayprotocol/timeoutclaim`](../../../gatewayprotocol/timeoutclaim/README.md). The record is read on its own with `Inference`, never through `SnapshotState`: a vote comes when an escrow is already struggling, and a full state copy per vote is what it can least afford. The status views read the balance and the version the same way.

The gateway can [tokenize the prompt](#the-request-row-carries-two-kinds-of-token-count) but lacks the executor's authoritative token sequence. A completed text character costs at most one token per byte even when the sampler spells it byte by byte. The bounds double the byte counts and allowances to leave room for different token splits. Output includes tokens the client never sees, such as a generated stop string, so the comparison uses the longest stop string in the upstream request. A positive `MaxTokens` caps the result and stands alone when the model has no allowance.

The output comparison requires upstream streaming regardless of the client's mode. The input comparison allows for the chat template and applies only to text because an image can cost more tokens than its request bytes. A request body that fails to parse qualifies for neither comparison.

## Streaming the reply

`maxBufferedResponseBytes` tracks the stream carry cap on purpose, and caps the SSE a race winner may send. Without a cap at all, a host that wins the race on its first token can then send unlimited valid SSE and take the process out; and because this buffer holds the same `prompt_token_ids` frames the carry cap was derived from, lowering one without the other would refuse the large-context replies that arithmetic was meant to admit.

**A client that stops reading gives back what its request holds.** `boundClientWrites` wraps the mux, and so every route's writer and every reply the mux writes itself (a path-cleaning redirect), in a `deadlineWriter`, which arms a fresh write deadline of `clientWriteTimeout` before each `clientWriteChunkBytes` of a write and before each flush. The deadline rolls rather than spanning the exchange, so a stream of any length and a reply of any size stand as long as the client takes each chunk within the timeout: 64 KiB in 30 seconds asks about 2 KiB/s of a client, which one still reading on any link it could stream over manages, and is the same 30 seconds of silence `bodyReadTimeout` allows a sender; one that has stopped fails that write instead of blocking it forever while holding the stream's mutex, its limiter slot, its input tokens and its buffered reply.

A failed write stays failed, so every later write on that reply returns at once. The server clears the deadline after each request, so it never reaches the next one on a kept-alive connection.

**A client that reads too slowly gives it back too.** The rolling deadline alone bounds each chunk, not the reply: a client taking each 64 KiB in just under 30 seconds would hold a 32 MiB reply, its slot and its buffer charge for hours. So `deadlineWriter` also keeps an allowance for the whole reply: `clientWriteTimeout`, plus what the bytes the client has taken earn at `min_client_read_bytes_per_second` (`GATEWAY_MIN_CLIENT_READ_BYTES_PER_SECOND`, 64 KiB/s), less the time it has already spent blocked in writes and flushes. Each deadline is the sooner of `clientWriteTimeout` and what is left of the allowance, so a reply is held at most `clientWriteTimeout` plus its size over the rate (about 9 minutes for 32 MiB). Only time blocked on the client is charged: the time between writes, when a stream waits for the host's next token, costs a client nothing. A single pause of up to `clientWriteTimeout` still passes, unless the client has already used up its allowance.

**The gateway's own refusals are not a client leaving.** A reply the buffer budget cannot hold (`ErrResponseBufferFull`), one past `maxBufferedResponseBytes`, or an event past the carry bound is refused by `clientStream.Write` wrapped in `engine.ErrReplyRefused`, and so is the buffer-full error `Close` returns. A failed write to the socket is passed on as it is. The engine departs the client on either, but records only the socket failure as the client gone (engine `README.md`, "Errors the engine returns").

`writeChatHeaders` is the one place every chat reply header is set, so a cache replay and a live race cannot answer the same request differently.

`assembleReply` answers 502 for the bodies the assembler substitutes for an answer it could not fold: the host is upstream, and neither body carries a status of its own. It also answers a failure the assembler *folded in*: a host can end a reply with an error object beside the content it had already produced, and a body carrying one is not an answer whatever the race concluded. The status comes from the same rule the pre-content path uses (`engine.HostApplicationError.HTTPStatus`): a host may name 400, 413 or 422, its 429 and 503 are answered 503, and everything else 502. This is the one path where the whole body is known before the status is committed, which is why the check belongs here as well as in the classifier.

**The gateway writes the stream's terminator, and never forwards the host's.** `TrimSSEDone` drops every `[DONE]` event out of each forwarded chunk and `terminateLocked` writes the gateway's own at the end. Before that trim, when `StreamRewriter.LastOutputMayCarryUpstreamError` says the rewritten chunk may hold one, `emitHostEventsLocked` drops a host's error event, so the gateway writes that too (see "A host's error is answered in the gateway's words" below); a chunk carrying the host's `[DONE]` and then an error event loses both, and the gateway's error event goes out ahead of its own terminator.

Relaying the host's would put it on the wire before the gateway knows the nonce finished, and an error event written afterwards is invisible: every OpenAI-compatible client stops reading at the terminator. Owning it means a failure after the host finished still reaches the client, ahead of the sentinel.

A truncated answer (`engine.ErrAnswerTruncated`) is the one failure written without it: the stream ends on the error event, so a client that skips error events still never reads the partial answer as whole. A cache replay writes its stored body directly and keeps the terminator it stored.

In `race`, the second `X-Devshard-ID` write is the authoritative one for a reply still holding its headers. The error from `client.Close()` is returned rather than only logged: a tail the rewriter could not finish is a failure the status can no longer carry — the reply is already 200 — and returning it is what makes the cache refuse a body that stops mid-answer. `race` reports that failure alongside the outcome for the same reason: a stream commits 200 on its first byte, so the caller needs the error itself to tell a response worth replaying from one that is not.

`HTTPServer` gives every request a context derived from one it returns the cancel of (`BaseContext`), and `Shutdown` alone never calls it, so a request that ends within the shutdown's graceful share is never cut. Nothing else ends an SSE stream: the shutdown calls the cancel only once that share has passed with requests still open, so a stream that would never end cannot hold the shutdown for the whole grace period ([`docs/operations.md`](../docs/operations.md), "Shutdown"); a race whose client is cancelled this way detaches and drains like any other client departure.

## The request row carries two kinds of token count

`estimated_input_tokens` is the gateway's own count of the prompt — the request's one count, which the congestion windows and the nonce ledger read too — and `estimated_input_tokens_source` says where it came from: `tokenizer_exact`, `tokenizer_sampled`, or `bytes_estimate` for a model without a loaded tokenizer, a request the stats tokenizer left uncounted or that found the prompt count gate full, and every row stored without the column ([`docs/request.md`](../docs/request.md), "The prompt token count"). The tokenizer counts the messages without the chat template, so even an exact count stays below the host's `prompt_tokens`.

`prompt_tokens` and `winner_output_tokens` are what the host reported in its `usage` object. They are different kinds of number about the same request, so the row names them apart rather than serving an estimate beside a measurement under names that read as a pair. A host that reports no usage leaves the measured halves at zero; the estimate is never copied into them, or the estimate's own error would disappear from exactly the rows that would have shown it.

Both halves of `usage` latch together over an attempt, so a row can never pair one usage object's prompt with another's completion. Across the two ledgers one word means one thing: `estimated_input_tokens` is always the gateway's estimate, `input_tokens` is always the chain's count, and `prompt_tokens` is always what the host measured.

## Errors and statuses

- The gateway's own limiter, and a caller's own share of the request-body budget (`ErrCallerBodyShareFull`, checked before the whole budget), are quotas the caller exceeded, which is 429; the whole request-body budget being full (`ErrRequestBodiesFull`), the normalisation cap being reached (`ErrNormalizationsFull`), capacity, a busy escrow and a zero weight-derived limit are the shard having no room, which is 503.
- `writeError` renders the JSON envelope; `http.Error` would send `text/plain` instead.
- `writeControlFailure` is not `writeErrorFor`: that one answers 502 for an unrecognised error, which is wrong for a store this process owns.
- `rateLimited` singles out the gateway limiter's own rejection, because the status, the `Retry-After` header and the counter that names which cap was hit all ask for it.
- `Retry-After` is rounded up: a zero would tell a client to retry immediately, the opposite of what a queue timeout means.
- `journal.MaxLoggedErrorBytes` bounds the body `failureRecorder` captures for an admin failure, because a `HostApplicationError` with no message renders its whole upstream payload. A body truncated at that cap no longer parses, so `failureRecorder.reason` falls back to the raw text rather than an empty field. The same truncation for a log line's own `error` field lives in the [`journal`](../journal/)'s `loggedError` (`render_request.go`), under the same cap.
- `adminFailure` exists because `auditAdmin` records only the successful path. Its `failureRecorder` forwards `Flush` so a wrapped handler keeps streaming.

- **A snapshot too old to trust is its own refusal class.** `ChainStaleError` answers 503 with `Retry-After` of one poll interval, not the one-second default: the chain has by then been unreadable for at least `chain_snapshot_max_age_seconds`. `/v1/status` reports it as `chain_snapshot_stale`, so blocked is never returned without a reason. An unset timestamp is stale — the listener opens after the observer starts, so there is no phase to serve under before the first poll lands.
- **A finalize waiting on the completion journal is not a server error.** The admin finalize route answers a `user.ErrInferenceCompletionPending` with 503 and `Retry-After` of `escrow.TickInterval`, one escrow tick, the cadence at which the execution timeout that resolves the nonce is swept; every other finalize failure stays 500 through `writeControlFailure`. The admin settle route answers the same 503, because its error carries `user.ErrInferenceCompletionPending` beside `ErrDevshardBusy` and `statusForError` checks the pending refusal first; a forced admin settle finalizes past the journal and never answers it.
- **An admin busy refusal is 409.** See the [runbook](../docs/runbook.md#settling-an-escrow-that-is-still-busy) for settlement and the effect of vote holds.
- **A fleet with no balance left retries on the escrow tick, not in a second.** A refusal carrying `types.ErrInsufficientBalance` answers 503 with `Retry-After` of `escrow.TickInterval`, the same cadence `ModelUnavailableError` takes: only a replacement escrow or a settling inference restores a balance, so the one-second default every other full shard takes would be a retry that cannot succeed. A shard that is merely busy keeps the short retry, because it passes on its own.
- **A model the operator offers with nothing routable is the gateway not being ready, not a bad request.** `ModelUnavailableError` answers 503 with `Retry-After` of `escrow.TickInterval`, the cadence at which a drained model is parked, replaced and republished — the same precedent as `ChainStaleError` taking the chain observer's poll interval. A model nobody offers answers 400 with `UnsupportedModelError` instead, listing the supported models, and carries no `Retry-After`.
- **A prompt past its model's context is the client's to shorten.** `ContextLengthError` answers 400 with OpenAI's `type: invalid_request_error` and `code: context_length_exceeded` (`detailForError`), the shape OpenAI-compatible clients branch on to trim a conversation; the message names the context length, `max_tokens`, the prompt's tokens and their total, and how much to cut from the messages or `max_tokens`. See [`docs/request.md`](../docs/request.md), "Step 6 in detail: the context check".
- **A host's error is answered in the gateway's words.** `statusForError` gives an `engine.HostApplicationError` the status `HTTPStatus` chooses and `detailForError` a message the gateway writes (`hostErrorMessage`), and the stream's error event is built from the same detail. A fault in the request (400, 413, 422) reads "an upstream host rejected the request" followed by an excerpt of the host's message: at most `maxHostExcerptBytes` (512) bytes, invalid UTF-8 dropped and control and format characters (a bidirectional override included) turned to spaces, because only the host can say which field was wrong and OpenAI-compatible clients recognise a context overflow by its text. A 503 reads "upstream hosts are overloaded; retry the request" and a 502 "an upstream host failed to answer the request", with none of the host's text: a host's account of its own failure gives the client nothing to act on, and it is where a host would put words of its own for the client to read. The full message stays in the record's `error` field, truncated as below.

  A host's 503 carries no `Retry-After`: unlike `engine.ErrHostsUnavailable`, one host's refusal says nothing about when another can serve. This covers the error the race returns, a host's error event streamed after content and an error object the assembler folded into a non-streamed reply after content alike.

  A stream never forwards the host's event: `emitHostEventsLocked` drops every event whose payload, its data lines joined as a client joins them, `filters.DropUpstreamErrorEvents` reads as an upstream error. When the race fails on that error, as it does for a crowned attempt whose error the classifier read, `Fail` writes the gateway's event; when the race returned none, as for an error split across data lines the classifier reads one at a time, `Close` writes the gateway's event for the first one dropped. Either way it follows the content the client already read.

  `assembleReply` answers a folded one with the same status and message in place of the assembled body, so the content before the error does not reach the client either. An error answered on either path is handed to the request record as its race error, so its full message reaches the record's `error` field. Whether a folded reply may be replayed is still judged on the host's own body, which the cache would otherwise never see: `race` returns a `hostBodyRefusedError` carrying that body's `filters.CacheRefusal` reason, and the cache counts the refusal under that reason rather than `race_failed`.
- **A first inference whose floor did not open is told to retry in five seconds.** A `user.HeightSeedError` from the pick answers 503 with `Retry-After` of `floorClosedRetryAfter` and its code, `height_seed_incomplete` or `catalog_pending`, in the devshard error header. See [`registry/README.md`](../registry/README.md), "The first-inference floor gate".
- **A race where every attempt was refused as overloaded is the shard having nowhere to send the request, not an upstream answering badly.** `engine.ErrHostsUnavailable` answers 503 with `Retry-After` of the live `HostCutoff.BaseMS`, rounded up to whole seconds, read from `s.config` the same way every other handler reads runtime configuration — the same base a refusing host is cut off for.
- **A request that reached its cap is told to wait longer than a busy shard is.** `scheduler.ErrRequestCapped`, which a race returns when the burn cap or the cap on started attempts refused a hedge or retry and no attempt of the request was alive, answers 503 with the overloaded message and `Retry-After` of `requestCapRetryAfter` (30 seconds). `ErrHostsBusy` keeps its one second. See [routing.md](../docs/routing.md), "The burn cap of a request".
- **A model whose weight-derived limit is zero is the shard having no capacity, not a quota.** `limits.ErrNoLiveWeight`, which the limiter returns at once when a weight-derived token limit is zero, answers 503 with the same `Retry-After` as `engine.ErrHostsUnavailable` instead of a 429 with the admission queue wait, the cadence at which a cut-off host comes back. It is not a `*limits.RateLimitError`; `limiterRefusal` still counts it under the `no_live_weight` rejection reason and journals it as a throttled request.
- **A request whose client left before the limiter took it answers 499.** `limits/gateway.go` returns `context.Canceled` for a cancelled context; `limiterRefusal` counts it under the `client_gone` rejection reason and journals it as a throttled request, so the departure is in the log and the counter instead of a silent 502. A wait cancelled by the gateway's own shutdown (the base context is cancelled with `errGatewayStopping`) is neither counted nor answered 499.

## What a finished request records

`finishRequest` hands the [`journal`](../journal/) the one question a finished request can no longer be asked: how much reached the client, and whether the terminator went with it. A delivery error is the difference between a reply the client read and one it is still waiting out its own timeout for. Input tokens ride along because every escalation deadline is computed from them. So does the request's `filters.Shape`, which `NormalizeRequest` returns even when it rejects, so the refused and limiter lines carry the counts reached before the refusal ([`docs/observability.md`](../docs/observability.md), "The request record").

The journal's `winnerOutputTokens` is what the client actually received, which with `duration_ms` — measured on the handler goroutine, not the line's own timestamp, which trails the request's end by however long the journal's queue held it — is what a measured output rate is computed from.

A request's prompt is counted at most once. `checkContext` reads the prompt for the model's pinned [`tokenizer`](../tokenizer/) (`PromptTokens.Prompt`) and tokenizes it only when its byte bound (`PromptText.MaximumTokens`) does not fit the context, judging by the count's `MinimumTokens`. After admission and the cache lookup, `countPrompt` reuses that count, else, with `DEVSHARD_STATS_TOKENIZER` on, tokenizes the prompt once with the piece cap (`PromptText.CountWithPieceCap`) when the prompt count gate has a free slot, else takes `filters.EstimatedPromptTokens` of the body; the limiter, the race and the ledgers read its `Tokens` ([`docs/request.md`](../docs/request.md), "The prompt token count").

`RaceLedger` is how the engine's single recording point reaches the ledger; nothing else writes a row.

`OwedVotes` is how the engine's owed refusal votes reach the store's book: it keeps the prompt out of the race's `user.InferenceParams`, the one field a vote needs that the session cannot rebuild, and hands it back as the params `Poster` resolves a poster from when the votes are replayed at boot.

## The views a response is built from

`filterOptions` is where the operator's configuration becomes the request-shaping rules. Forcing is expressed as its opposite there so that an `Options` built without it keeps forcing.

`modelTokenLimits` closes over the per-model override map only when an operator configured one, so a deployment without overrides allocates nothing on the request path.

`devshardView` and `rotationView` keep the storage rows out of the response: without them a column rename in the store silently changes the API, and the record's own field names reach the client as written.

These keys are fixed: an escrow is `id` in `/v1/status`, `/v1/admin/state` and the `/v1/admin/devshards` answers and requests, and `active_requests`, `latest` / `model_id`, `suspicious_hosts`, `loaded_runtimes`, `escrows_removed`, `nonces`, `input_tokens_per_10000_weight` and `output_tokens_per_10000_weight` in `capacity`, `active` on import and `model_id` on escrow creation. Import takes `source_path`, the path the gateway copies the escrow from. The `/v1/admin/devshards` listing goes through `devshardView` like `/v1/admin/state`, so an empty `settle_tx_hash` or `route_prefix` is left out. `/v1/status` reports `chain_phase`, the chain's epoch phase as the last snapshot read it, and a listing row carries `runtime` only while its session is resident; `admission_test.go` and `admin_test.go` read those two by name, and `fixed_keys_test.go` holds the rest in place. The admin settings keep their own keys: `config.Overrides` is also the stored form, so its keys stay as they are.

`/v1/status` answers `mode: "gateway"` as a constant, and the PoC request mode (`off` or `relaxed`) under `poc_mode`; `mode` is the process kind and `poc_mode` the request mode. Each `devshards[]` row whose session is routable carries `config`, the parameters the session froze at creation under snake_case keys (`refusal_timeout`, `execution_timeout`, `token_price`, `create_devshard_fee`, `fee_per_nonce`, `vote_threshold`, `validation_rate`, `inference_seal_grace_nonces`, `inference_seal_grace_seconds`, `auto_seal_every_n_nonces`, `heightsync_timeout_clock`); `/devshard/{id}/v1/debug/state` carries the same values under the Go field names. `config` is read through `sessionConfigReader`, the session read that copies only the config, so a session that cannot report it leaves the key out.

`devshardStatus.SessionVersion` is the protocol tag the session was created under and the one every settlement payload carries. An operator reading this endpoint has no other way to see which version an escrow is bound to, and a mismatch with the host it dispatches to is what makes a settlement unacceptable.

`capacityStatus` carries each weight under two names with one value (`current_weight` and `total_weight`, `baseline_weight` and `full_weight`, `scale_factor` and `limit_share`) — see `operations.md`, "Reading the gateway's state".

## Model filters

`/v1/admin/filters/{model...}` is the operator's per-model filter setting (`admin_filters.go`). The wildcard takes the slashes a model id carries, and the literal `/v1/admin/filters/presets` beats it, so no model can be named `presets`; the metric label is the template, so model ids never reach a label.

- **A PUT decodes strictly** (`decodeAdminBodyStrictly`, `strictjson.DecodeKnownFields`): an unknown key, at the top or inside `filters`, and anything after the first JSON value are a 400, and a body that names neither a preset nor a filter is a 400 rather than a stored no-op. Key names match case-insensitively and a repeated key keeps its last value, as the standard library decoder does; the stored rows are read back through the same decoder.
- **An entry is built from one `ModelFilters.Snapshot`**, so its stored `filters` and its `effective` profile always come from the same write. A row the gateway could not read at boot is listed as `source: unreadable` with its `problem` and is not applied. `warnings` names the settings limits that override the filters (`limitWarnings`).
- **The response cache key carries the empty-answer exemption** (`cacheKeyFor` takes the whole `filters.Result`): it is the one filter that changes classification without changing the body.
- **`effective` is `Profile.Knobs`**: the model's filters written as the same object a PUT carries, so a field rename inside `filters.Profile` never changes the answer.
- **The chain check reads the cached snapshot**: no chain call on the admin path. It runs on PUT only, unless `allow_off_chain` is set — and always for a setting whose composed profile `RequiresRegisteredModel`; reads and DELETE never need the chain.
- **`limits` in an entry is read-only**: the model's token limits from `/v1/admin/settings`, shown so everything about a model is in one answer.
- **`ModelFilters.Put` composes before it stores**, so a setting the filters refuse never reaches the database (`app/model_filters.go`).
- **The chat path reads `ModelFilters.Profiles()` once per request** and passes it to the filters in `filters.Options`; the resolved thinking-budget flag goes on to the engine with the request.

## The operator and recovery surface

`auditAdmin` records an operator action that changed state the gateway serves or settles from. It carries the action and its subject, never a request body and never a key value.

`admin_api_keys.go` serves the client-key routes ([`docs/operations.md`](../docs/operations.md), "Client API keys"). A create and a revoke take `settingsWrites` as a settings write does, so the row and the config swap agree; a read does not. `idOfAPIKey` and `idOfDigest` are the one formula for a key's id, in the answers and in `credentials.caller`.

`badRequestUnlessOversized` keeps an ingest-cap rejection at 413 while every other decode failure is treated as the client's malformed body.

`DevshardStoragePath` is where one escrow's session keeps its SQLite files, and sessions and the delete route must derive it the same way.

`escrowInspection` is one escrow's state as an operator reads it while recovering a stuck devshard. Live and sealed inferences are counted apart because sealing drains records out of the live map, so the live tail alone reads as a whole history and is off by the escrow's entire lifetime. `unresolved` marks the inferences that have not produced a result yet — the ones holding a stuck escrow short of settlement.

`inspectable` resolves a handle for reading: a resident escrow answers from its own session, and an already-settled one is rehydrated from local storage, because "what did this escrow do" is a question asked after it stopped serving, not while.

## Request capture

`admit` passes a deterministic stride of what it sees rather than a random sample.

The sink's two failure counters mean different things. `refused` only ever grows: nothing deletes capture files, so once the directory reaches its cap the sink is off until an operator empties it, and this count is the only signal that has happened. `failed` is the other way capture goes dark — an unwritable or full directory — and is counted apart because it needs an operator, not a cleanup.

## The response cache

An entry is keyed on **everything that varies the answer**, and two of those are not obvious:

- **The logprob intent**, because the normalised body is not part of what varies: the force rules make one client's request byte-identical to another's, and the two are answered with differently stripped bodies.
- **The client's streaming and usage intents, separately from the body**, because the body asks every host to stream and to report usage. Two callers wanting different reply shapes would otherwise share one entry, and whichever arrived first would decide what the second one got.

The caller and the escrow scope are in the key as well, so a cached reply never crosses a caller or an escrow boundary.

**One entry is bounded by what a single reply may hold**, not by the cache's own ceiling: the recorder buffers into memory per in-flight request, so bounding it by the cache would let every concurrent request hold the whole cache on its own, outside every budget that reports held bytes. A reply past that bound is dropped as it streams rather than held to the end and refused by `put`. The recording also spends the shared response buffer budget (`BufferBudget`, `max_buffered_response_bytes`) for as long as the request runs, so recordings are counted with the folded replies in every report of held bytes; a recording the budget cannot hold stops the same way, the client still receives every byte, and what it held goes back when the request ends (`cacheRecorder.releaseBudget`).

**The recorder keeps the first status the handler chose**, so a write after the response has begun cannot turn a recorded failure into a 200. What the bytes cannot state themselves — a client that left, and a failure a committed 200 hid — is passed to `entry` as the unstorable reason.

**A reply that never finished its answer is served and never stored.** `put` asks `filters.CacheRefusal` of the bytes it is about to keep, outside the lock, and hands back what refused them — see [`filters/README.md`](../filters/README.md), "Finishing an answer" for what counts as finished. `chat` logs the one refusal that is news: a served reply whose choices never reached a terminal reason, which no other line names. The client still receives every byte that arrived; what stops is the replay, not the delivery.

`get` re-asks only the error verdict: the finish verdict cannot change under a stored entry, since `put` is the one way in and the stored bytes never move. That read runs the walk in its cheap form, which decodes no choices, so a hit never pays the store's price under the cache's lock.

Eviction drops entries in map order: with a per-caller key and an hour's TTL there is no access pattern a smarter policy would reward, and map order costs nothing.

**A hit is served while proof-of-compute blocks requests.** `chat` runs admission first and keeps its refusal; a refusal that is proof-of-compute alone lets the lookup run, a hit is served, and a miss gets the same refusal. Every other refusal is written before the lookup. See [`docs/rules.md`](../docs/rules.md), "Refused mechanisms".

Every reply offered to the cache is counted in `devshard_gateway_cache_results_total{model,result}`: `stored`, or the refusal by name — the cache's own (`too_large` for a reply past the entry limit, `write_failed`, `race_failed` for a race that failed, or for a client that left a reply folded into one body, `no_escrow`, `invalidated` for a reply whose nonce was voted invalid before it arrived, whose winner was a suspicious host, or whose race began before an epoch clear or a host mark) or the `filters` vocabulary (`empty_body`, `unfinished_answer`, `transient_failure`, `unreadable_event`, `unreplayable_status`). Hits and misses stay in `devshard_gateway_cache_hits_total` and `_misses_total`, which a takeover of a live stream log (see "Resuming a stream") never touches; this counter answers the other question, why a reply that ran a race is not there to hit.

### Removing an entry

An entry records the nonce that won its race, the escrow that nonce belongs to and the participant that served it. `byNonce` indexes entries by (escrow, nonce); `put` and `dropLocked` are the only code that writes or deletes it, so expiry, eviction and replacement keep it exact. A reply with no winning nonce is stored and cannot be removed by nonce.

The first negative validation vote seen in a composed diff removes the entry by (escrow, nonce), through `Server.InvalidateCachedReply`. The cache takes only its own lock in that call, because the diff observer runs under the session's lock. The signal comes through the nonce ledger's diff observer, so it exists only while `nonce_accounting` is enabled. A serving-session callback also removes the entry on committed CPU invalidation, including during settlement of a rehydrated escrow, with or without `nonce_accounting`.

A verdict can arrive before the reply reaches `put`. A verdict that finds no entry therefore records its (escrow, nonce) in `revoked`, and `put` refuses a reply whose nonce is there as `invalidated`. `revoked` holds at most `revokedLimit` rows and forgets the oldest when full; a reply that finishes after its verdict was forgotten is stored. A row has no expiry of its own: a nonce is never reused within an escrow.

A reply whose winner was a suspicious host is not stored, so a mark that lands before the race ends is not undone by it. Each entry is charged `cacheEntryOverhead` for its map rows, including this index row.

A rise of the chain's effective epoch (`ObservePhase`, subscribed to the phase observer) clears the whole cache; an unknown epoch or one no higher than the last seen changes nothing, so neither a failed poll nor a lagging chain read does. Marking a participant suspicious through the admin route removes the entries that participant served. Each clearing bumps a generation that `chat` reads before its race, and `put` refuses a reply from a race that began before it as `invalidated`. Neither clears `revoked`.

### What the client controls

The request header `Cache-Control` is read on `POST /v1/chat/completions` and nowhere else; the body is untouched, so the cache key is the same as without the header.

- **`no-cache`** skips the lookup and runs a race; the fresh reply replaces the entry under its key.
- **`no-store`** skips the lookup and stores nothing; the reply is not recorded, so it spends none of the response buffer budget. It wins over `no-cache` when both are present.
- Every other directive is ignored. Names are matched case-insensitively and an argument (`no-cache="Set-Cookie"`) does not change the directive.

A bypass during proof-of-compute is refused as a miss is, with the same 503. A different `seed` is a different body and therefore a different entry.

## Resuming a stream

A client whose streamed `POST /v1/chat/completions` broke gets the rest of the same reply by repeating the identical request: same body, same `Authorization`, same escrow pin. The repeat takes the original race over from event 0 and spends no second nonce, so an OpenAI-compatible client that retries on a broken stream needs no change. It requires the response cache to be configured.

A streamed reply is recorded in a `streamLog`, not in the `cacheRecorder`, which serves only the replies folded into one body. The log holds the bytes `clientStream` emits, after the stream rewriter. `sendLocked` appends to the log first and writes the socket second, so a chunk the socket refuses is still kept.

**The log outlives the connection.** The engine hands a departed client's bytes to `clientStream.WriteDeparted` (`engine.DepartedSink`), which appends to the log without touching the socket. When `Run` returns because the client left, the handler detaches the socket and returns; `outcomeRelay` passes the race's final outcome (`Request.OnOutcome`) to `settle` once, whichever of the return and the outcome comes second. `settle` closes or fails the stream into the log and offers it to the cache before `OnFinished` runs. The handler detaches the socket under the stream's lock, so no socket write is in flight once the log is on its own. A client that is still connected, a reply the gateway refused (`engine.ErrReplyRefused`) and an engine that stopped before the race (`engine.ErrStopped`) finish in the handler.

**Storing a stream does not depend on the socket.** The cache refuses a streamed reply for a failed race, a host error body, a tail the rewriter could not finish, or a log past a bound, and for nothing the client did: a client that left on chunk `k` leaves a complete log behind once the race ends, and an identical request is then served from the cache. A stored stream carries the winning nonce, its participant and the cache generation the race began in, so it is removed and refused like any other entry (see "Removing an entry").

**Adoption.** `chat` asks `streamIndex.adopt` first, which hands a repeat the oldest log under the same cache key that has neither a socket nor a reader, and the cache second. A `no-cache` or `no-store` request skips both lookups, as it skips the cache's alone (see "What the client controls"), and a `no-store` request records no log. A concluded log leaves the index only after the cache has taken its entry or refused it, so a repeat never falls between the log and the entry. The cache key carries the caller's key digest, the body digest, the escrow pin, the model and the client's intents, so another caller's key reaches nothing; callers sending no key to an open model share one digest, as they do for cache entries. An adopted reply takes no limiter slot and starts no race, is journaled as a cache hit, and is counted in `devshard_gateway_stream_log_replays_total`, not in `devshard_gateway_cache_hits_total`, so the share of cache lookups served without a new race is `(hits + replays) / (hits + replays + misses)`, where a miss that admission or the limiter then refuses counts as a miss. A takeover is counted when it starts, including one whose log is dropped later. A log whose adopter left is adoptable again. A log begun before the cache was last cleared is not adopted, since the cache would refuse its reply. Two identical requests that are both being read stay two races.

**Bounds.** A log is bounded by the cache's entry limit and spends the shared `max_buffered_response_bytes` budget while it is live; the budget goes back when the log concludes or is dropped, while a reader still attached to a concluded log keeps reading its bytes, at most one entry limit each, outside the budget. A dropped log never reaches the cache, the cache counts it as `too_large`, and a reader attached to it ends on an error event, without a terminator. `devshard_gateway_stream_logs` is the number of logs held, from `newStreamLog` until the race ends or the log is dropped, past the entry limit or the shared buffer budget, and reads 0 when no streamed reply is in flight; a log has no time-based expiry. A log lives until its race ends, which `drain_timeout_seconds` bounds. Logs are process memory: after a restart, or on another gateway, a repeat starts a new race.

## Read next

- [`docs/request.md`](../docs/request.md) — one request from the socket to the settled nonce.
- [`docs/operations.md`](../docs/operations.md) — every route and every knob.
