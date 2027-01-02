# `transport` — how hosts and the gateway talk

This package is the peer protocol: the client the gateway and other hosts use to reach a devshard host, and the server side that authenticates a call and hands it to `host.Host`. The Connect admission layer is in [`rpcserver`](./rpcserver/README.md). The connection handshake, rate limit table and HTTP/2 upgrade are in [`docs/grpc-transport-connection.md`](../docs/grpc-transport-connection.md).

Topics: [routes and clients](#routes-and-clients), [signatures and authentication](#signatures-and-authentication), [peer connections](#peer-connections), [retries and refusals](#retries-and-refusals), [HTTP client failures](#client-failure-classes), [inference streams](#inference-streams), [sizes and decode budgets](#sizes-and-decode-budgets), [serving peer requests](#serving-peer-requests), [timeout and error-miss verification](#timeout-and-error-miss-verification), [height sync at the transport](#height-sync-at-the-transport), [rate limits and traffic statistics](#rate-limits-and-traffic-statistics), [test and testenv hooks](#test-and-testenv-hooks).

## Routes and clients

Every session route lives under `/devshard/{version}` followed by `/sessions/{id}`. Session calls go over Connect at `/sessions/{id}/rpc/{service}/{method}`. The old Echo session routes answer `410 http_session_retired`; `HTTPClient` returns `ErrHTTPSessionRetired` before posting to one unless `AllowRetiredHTTPSession` is set, which only test servers do. The diffs, mempool and signatures GETs remain.

`HTTPClient` implements `user.HostClient` over HTTP. `RPCClient` sends the opted-in endpoint names over Connect through a shared `PeerConn` and delegates the rest to `HTTPClient`. A name goes over Connect only when it is both opted in and in `attachRPCEndpoints`, the list of methods whose client path sends the session token. `SelectTransport` returns the HTTP client unchanged when nothing opted in needs a token or when the host address is empty, because `@version` alone must never be shared. A session resolves its configured set with `ResolveRPCEndpoints`, which replaces an empty or partial set with every Connect method, so a retired route is never the transport; `DEVSHARD_RPC_ENDPOINTS` is ignored for the same reason. `SeedHeightSync` over HTTP and `CatalogHealthzURL` (an unsigned health GET at the public host base) need no handshake.

Every dial is vetted by `common/httpguard` against private and internal ranges, because the base URL is a participant-controlled peer address; only an explicit dev or test opt-out disables it. Redirects are not followed, so session headers never reach another host. Transports are shared per base URL for connection pooling.

A client clone (`WithoutAdmission`, `CloneWithSigner`) shares the transport, the height-sync collaborators and the one-shot hooks, so a hook consumed by one clone is consumed for all. Fields are copied explicitly because the client holds an atomic. `WithoutAdmission` exists for catch-up, signature collection and the other sends the session makes around finalize, so a quarantined host can still be reached. Disabling admission is one-way per client.

`HostPeerClient` is the client for one slot, used by repair probes and timeout verification. An HTTP `CloneWithSigner` is a new client. An RPC clone keeps the `PeerConn`, token and endpoint set and only changes the envelope signer, so the signer must be the one that attached, or the host rejects the envelope. Cloning to the host's own signer is how `RepairProbe` works, which is why `SetPeerClients` must store host-signed clients.

## Signatures and authentication

A signed request is `sha256(escrow_id || body || timestamp_be8)`, sent in `X-Devshard-Signature` and `X-Devshard-Timestamp`; a timestamp more than `MaxTimestampDrift` (30 s) away is rejected. Connect calls carry the same bytes in a `SignedEnvelope`, so historical HTTP signatures stay valid.

`Attach` signs `sha256("devshard.attach.v1" || length-prefixed fields)`; the length prefixes stop adjacent attacker-controlled fields from shifting into each other. The accepted `protocol_version` is the RPC schema (`devshard.transport.v1`), not the escrow version, which the URL already selected. After `Attach`, every RPC carries the hex token in `X-Devshard-Session`.

A server session (`Server`) allows a sender that is the escrow creator, a group member, or a verified warm key of a group member (from the session state, else through the bridge). Gossip is host-to-host, so the gossip handlers accept group members only. GET routes skip authentication on purpose: they are public observability. `VerifyPOSTAuth` only recovers the sender; callers enforce membership or ownership.

## Peer connections

One `PeerConn` runs `Attach` then `Watch` per host child (host address and version) and signer, shared by every escrow client that child serves. The URL is not part of the key: the server keeps one session per peer address. `PeerChildID` (`address@version`) is the identity used in metrics and adoption, and the two must use the same string.

The first `Attach`, and any `Attach` after a lost session, must use a real escrow ("door") of a live client, because the roster check needs one. Settled or unknown escrows are remembered as dead doors and not retried, except when `ReviveDoor` asks. `WaitReady` prefers the waiter's own escrow and fails at once with `ErrPeerNotReady` when no door is left; `DoorRefused` reports the host's own claim that a door is closed, and `DoorRefusals` survives revival. A call issued before a token exists fails fast instead of waiting for `Attach`. Only `Chat` and `GetPayload` wait, for at most `chatReadyTimeout` (10 s); when that budget expires while the caller is still waiting, it is a host transport failure, and a caller cancel is not.

A token is refreshed at about 75% of its lifetime, on its own deadline so it still happens while `Watch` is down. A failed refresh keeps `Watch` and the live token and retries with jittered backoff; if the host no longer holds the token (`session expired`, `handshake required`, or an older child's `escrow is not open` on `_`), the token is cleared and the next attach uses a door. The accepted expiry is bounded (`MinTTL` to `maxAttachTTL`), so a host cannot drive `Attach` in a tight loop, and the first refresh delay is floored at `BackoffMin` without jitter.

A `Watch` that delivered a beat was healthy and resets the backoff. Shutdown, clean EOF and a local stream-cap refusal reopen `Watch` with the same token; `session expired`, any other `Unauthenticated` and a dead HTTP/2 origin end the loop, so the token is cleared and `Attach` runs again. `Watch` does not use the connection context for its request, so `Close` blocks until the stream is gone; it waits `WatchStale` (90 s, three heartbeats) between beats. The end of a stream has its own channel slot so a queued beat cannot delay it. `Close` closes idle HTTP/1.1 connections but leaves the process-wide HTTP/2 pool, which other peers share.

When versiond retires a generation, the admin listener calls `ReleaseOutboundPeerConns`: it stops every `Attach`/`Watch`, refuses new connections (including one built while the registry was being drained), and cancels payload fetches still waiting on those peers (`WithPayloadFetchCancel`). Live tokens are not revoked. A payload fetch that fails afterwards is this process's closed connection, not an executor fault.

### HTTP/2 upgrade

The probe and its fallback rules are in [HTTP/2 on the same port](../docs/grpc-transport-connection.md#http2-on-the-same-port-nginx-skipped-phase-6). Client-side rules worth knowing:

- The dial set is `InferenceUrl` and, unless `DEVSHARD_RPC_H2_UPGRADE` is off, its own origin; never a child bind. TLS offers only `gonka-rpc/1`, and a listener that negotiates anything else must get no HTTP/2 preface.
- The switch is per `PeerConn`, but the HTTP/2 client is process-wide and keyed by origin and SNI, so closing or switching one peer never tears down another's connection.
- A miss is cached per scheme, host and effective port. Only specific wire evidence pins the origin for 30 minutes ± 10%; an ambiguous close gets a short, doubling backoff. Application refusals, cancellation, deadlines and failures common to both transports never change the protocol, and a local error wrapping a Connect error keeps the wire provenance. A probe timeout is reported as a probe error so it is not confused with the caller's deadline, and it is not a miss.
- One probe per origin holds a lease; others wait for at most half their `Attach` budget and then use HTTP/1.1 without caching a miss. History survives expiry and is dropped on a successful `Attach`; the map is bounded and never evicts an active lease.
- A live session that fell back probes HTTP/2 again at refresh time, on a client pinned to the HTTP/2 origin, and only a successful probe flips the switch. A response from HTTP/2, including 429 or 503, is authoritative and is not retried on HTTP/1.1.
- Native gRPC (`connect.WithGRPC`) is used only while the origin is HTTP/2; its clients never follow the switch to HTTP/1.1.

`GetPayload` reports `ErrPeerPayloadUnanswered`, which wraps `ErrPeerNotReady`, when its own wait for the session expires or no session token is available.

## Retries and refusals

Non-inference calls retry 429, 503 and transient dial failures with exponential delay inside a 5 s budget. Chat completions get none of this backoff: a 503 there is a live capacity signal. Admission is decided once per logical request, not per attempt, the limiter sees only the final result, and a local rejection is never reported as a host fault. A cancelled request context is not a host fault either.

The Connect policy matches: `Unavailable` and quota-style `ResourceExhausted` use the same budget, and `Unauthenticated` gets one extra attempt for a token rotation, waiting for the new token if `Watch` cleared it. A message-size `ResourceExhausted` is not retried; connect-go uses that code for size caps as well as quotas, so the message text decides. `ConnectApplicationStatus` maps a Connect error back to the HTTP status and `X-Devshard-Error` the server would have sent, and dial, reset, EOF and deadline errors are not application results.

A chat attempt is retried only when it has delivered nothing to the client and spent nothing; a mid-stream `Unauthenticated` is not retried and its budget stays spent.

### Host error headers

`X-Devshard-Error` classifies a non-OK host response. It is set by the host, so nothing that reduces penalties may trust it:

- A non-OK status on a height-sync path is not reported to the participant limiter. Neither is versiond-router's `undeclared_version` 503 for a catalog miss on a non-inference HTTP call (`SkipCatalogQuarantine`). Chat always counts a 503.
- `escrow_lookup_limited` is not retried inside the 5 s budget, because the host's budget refills over a minute.
- `storage_busy` means the host's store was busy; the gateway resends such a catch-up. `header_pending` is a legacy code that servers no longer send.
- `invalid_session_token` marks a presented token the child rejected; versiond counts it like an unknown-escrow `Attach`. A missing header is not this code.

### Client failure classes

`IsUpstreamEscrowNotFound`, `IsSessionNotFound` and `IsTransientWriteError` recognise a host that cannot find the escrow on chain, does not hold the session, or never answered. `IsUpstreamRequestFault` is a 5xx that blames what the gateway sent, which must not be penalised; see [The outcome](../cmd/gateway/docs/race.md#the-outcome). Over Connect, a dial, EOF or HTTP/2 framing error with no application status is reported as a transport failure, a cancellation or deadline is not reported, and a `ResourceExhausted` from a message size cap maps to status 413. Path strings are mapped so the participant limiter classifies Connect calls like HTTP ones.

The admission controller receives `ClientConfig.ParticipantKey`, which must be the participant's gonka validator address: the same key the chain-side weights, PoC preservation and escrow membership use. An empty key skips the admission controller.

Per-call timeouts come from `ClientConfig`. The height-sync seed has its own 5 s bound, because a hung seed peer would otherwise dominate a round. Finalize and catch-up sends use the query timeout, not the inference timeout.

## Inference streams

`parseSSEResponse` reads `devshard_receipt` and `devshard_meta` events and forwards other data lines. The host writes the OpenAI events first, then tails the body with `devshard_meta`, which carries the mempool including `MsgFinishInference`. So the reader never stops at `[DONE]` or at a stream-write error (race loser, client gone): it drains to EOF, and stops forwarding data lines after `[DONE]`. Only a line that could spell a `devshard_` key, literally or escaped, is decoded as an envelope.

A clean EOF before any terminator (`[DONE]` or a receipt) is `ErrSSEStreamTruncated`, since a middlebox closing early looks the same as a normal end; `bufio.Scanner` cannot tell the two apart, which is why the reader is a `bufio.Reader`. A body that had content but no `[DONE]` is logged, not counted as another miss. A broken transfer is never redeemed by a terminator. A cancelled context that surfaces as a clean EOF is reported as the cancellation, unless the host already tailed `devshard_meta`, which must not be dropped.

A line is capped at `MaxSSEEventBytes` and a stream at `MaxSSEStreamBytes` (256 MiB), and an oversize line aborts with `ErrSSEEventTooLarge` instead of growing or being truncated. A host that answers a streaming request with JSON is read under `MaxJSONResponseBytes`, and the whole response is the acknowledgement: the receipt handler fires on it, otherwise the attempt would be voted as refused against a record the chain already advanced. A retained failed response body is cut at 64 KiB. Older hosts send the full mempool in any order, so the reader keeps up to 4096 entries while still looking for the current Finish.

Over Connect, `Chat` frames concatenate into one gzip stream. Consecutive frames that decompress to nothing are capped (64), as are empty chunks across the stream (64), and the compressed budget counts the signature and count metadata beside each chunk. Signing and checking of frames are described in [chat frame signatures](../docs/chat-frame-signature-design.md). An error before the first frame stays a bare error.

The chat wire body is shared by HTTP and Connect: with a prompt or a height-sync section it is an `InferenceRequestEnvelope` that carries the prompt as raw bytes, and the nested JSON has a null prompt so it is not base64-encoded; a catch-up with neither stays whole-body JSON. Decoders accept both; a body starting with `{` is JSON, and a top-level `message` key (the old JSON envelope) is rejected.

## Sizes and decode budgets

The body a server authenticates is capped at `DefaultMaxBodySize` (10 MiB) of decompressed bytes, which also covers chunked bodies and deployments without the public proxy. `MaxHostRequestBytes` is the cap the public proxy and versiond-router enforce, so the sender checks prompt plus catch-up against it: `DiffsWithinWireBytes` returns at least one diff so a single oversize diff still moves instead of stalling the walk.

| Read cap | Value | Used for |
| --- | --- | --- |
| `DefaultRPCReadMaxBytes` | 16 KiB | handshake and ordinary unaries |
| `DefaultRPCQueryReadMaxBytes` | 10 MiB | `GetDiffs`, `GetMempool` responses |
| `DefaultRPCLargeReadMaxBytes` | 10 MiB | dispute unaries, gossip txs |
| `DefaultRPCPayloadMaxBytes` | 64 MiB | `GetPayload` without a per-inference limit |
| `DefaultRPCPayloadSendMaxBytes` | 512 MiB | `GetPayload` server send |

connect-go applies read limits per client, not per call, so the client keeps several stubs: the dispute and chat stubs have their own options, and `GetPayload` picks the smallest of 32, 64, 256 and 512 MiB that fits `PayloadReadLimit`, then still checks the decoded prompt plus response against the limit, dropping an oversize result instead of truncating it. Gzip is replaced by a capped reader (`WithGzipReadCap`) because the stock one drains an over-limit message to the end, so a small compressed body could expand without bound. Response compression is optional from `MinGzipBodyBytes` (1 KiB) up.

Decoding is bounded before allocation. A challenge page holds at most `MaxDecodedDiffs` diffs and catch-up and verify requests at most `CatchUpMaxDiffs` (one chunk plus the target), and the txs and tx entries inside them are counted before unmarshalling, on protobuf and JSON. The JSON probe runs with both decoders in use, because they fold case differently, and a repeated key is counted at each occurrence. The catch-up transaction budget equals the page value ([issue 2348](https://github.com/gonka-ai/gonka/issues/2348)). `maxDiffPageBodyBytes` bounds a diffs response, and a page that breaks the server's page rule is `ErrDiffPageOversized`, which only a faulty or hostile peer sends. A page of many small txs can trip the count, so `GetDiffPages` halves the window; a single diff always passes. The gossip txs handler decodes no more entries than the limit.

`DiffJSON.Txs` is the protobuf bytes of `DiffContent` (nonce, then txs). The stored `txs_proto` is the repeated txs field, so a challenge page is built by prepending the nonce field, without decoding, and nonce 0 is still written. A challenge page is encoded straight into Connect's send buffer, so no second copy is held while the executor applies it; a retry reads the page again through `reload`.

## Serving peer requests

`Server` wraps a `host.Host`. `ServeInference` and the other `Serve...` methods are the transport-neutral cores behind both the HTTP and Connect routes. `ServeInference` (which takes a sink) and `ServeHeightSyncRepair` authorise the sender themselves; for the verify, challenge and gossip cores the caller does. `SetPeerClients` supplies the slot-to-client map and installs the host's repair probe. Slots without a client are resolved lazily: a lookup that outlives `peerLookupWait` keeps running and fills the slot for the next caller, and a failed lookup answers for `peerLookupRetry`. `Lazy` is the same mechanism for any client: concurrent callers share one build, a build finishing after `Close` is released, and `wait` and `retry` default to 5 s and 10 s.

A slot that publishes no `InferenceUrl` is unreachable for timeout verification. Any other lookup failure is the verifier's own blind spot and it abstains (`ErrPeerUnresolved`): accepting would vote against an executor it never challenged.

Gossip nonces need a 32-byte state hash and a state signature that recovers to an actor of the claimed slot; slot ids are the compact range of the group. A `post_state_root` mismatch answers 500 with a body that keeps the phrase gateways match and names the host's root inputs. The receipt's `ConfirmStart` is already in the mempool, so a receipt the client did not get still binds the host, which executes anyway. Replayed stored responses strip logprobs unless the gateway disabled that optimisation or the caller asked for them, and single-object bodies are compacted so newlines cannot split SSE framing. The chat frame stream is signed only by the inference's executor, before the receipt is written, so the first signature covers the stream from its first byte.

`RequestDecompressionMiddleware` is mounted before authentication, because the signature covers the body, not its transfer encoding.

## Timeout and error-miss verification

A verify-timeout is served for the escrow owner only, a verify-error-miss likewise, and a challenge-receipt for the owner or a group member. A host that does not hold the session creates it only from a creator-signed start in the diffs (`PeekStartProof`, which bounds the page before decoding). While a check is in flight, or after an accept vote, a second verify-timeout for the same inference and reason starts no new check and replays any stored vote; after a reject or an error it checks again. Timeout votes sign refused or execution only.

The catch-up diffs of a verify-error-miss request, including the Finish transaction, share one decode budget. For a challenge-receipt, a nil payload with diffs is a catch-up whose mempool the verifier discards, so the server builds the mempool only when the request has a payload or no diffs.

For a refused timeout, the verifier reads the executor's tip and challenges with the diffs after it, one page at a time, and stays within `RefusalVerifyBudget` even if the client allows a longer vote. A gap in the stored journal is an error and the page already built is not delivered. The executor counts as unreachable on a missing peer session, a 429, a timeout, cancellation or network failure, or Connect `Canceled`, `DeadlineExceeded`, `Unavailable`, `Unknown` or a `ResourceExhausted` that is not a size refusal. `storage_busy`, header-pending, message-size refusals and other HTTP statuses, 404 and 500 included, mean it answered. A timeout vote sends the prompt only for a refused vote, which hashes it against the start diff; an execution vote checks status and mempool.

## Height sync at the transport

The wire rules are in [the height sync proposal](../docs/proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md); the session side is in [height sync in the session](../docs/height-sync-session.md). The transport owns the courier cache and the audit edge.

`HeightSyncPeerTips` keeps verbatim originator anchor sections per originator, shared across the session's clients. `RequireVerifiedBlob` is true by default, so only tips stored with a verified signed origin blob are used. Freshness is judged by the originator's observation time, falling back to the section timestamp, and a claim with neither is never fresh; the local receipt time only lets an operator see its age. `Carry` merges the freshest tip into a section without overwriting the carrier's timestamp, and the request leg omits the sender signature. Propagation is tracked per recipient and only moves forward.

A client offers a one-shot mutate hook for negative tests and debugging, run once across clones. `SeedHeightSync` is one attempt bounded by `HeightSeedTimeout`; the session seed loop owns 429 and 503 retry. A 404 or an oracle miss means no anchor.

On the server, an inbound anchor is checked against `Latest()` when it is already the claimed height and otherwise `Oracle.At`; an unknown height (future tip or no historical header) stays pending. A lie often arrives after the local tip already passed the height, so it is compared at once. A request inside an active forced sync turn with no anchor section is recorded as dispute evidence and processed normally, never rejected: the diff that opened the turn is the only trigger, so a user who strips the section violates its own signed diff. The seed route is on whenever height sync is, unless turned off. A repair probe is answered by any reachable group member with its height; unreachable is decided by the requester.

## Rate limits and traffic statistics

The Connect limits (weights, stream caps, Attach buckets, environment variables) are in [Rate limits](../docs/grpc-transport-connection.md#rate-limits) and [`rpcserver`](./rpcserver/README.md). `DEVSHARD_RPC_LIMITS=off` disables them; `-1` disables one cap; `0`, garbage and the unlimited sentinel warn and use the default. An Attach floor above `MaxRPCAttachFloorPerMin` is clamped.

The client mirrors the advertised budget: a `PeerConn` paces opted-in calls to the peer's messages per minute and burst, times `RPCProcedureWeight`. A value below 10 or above one million, including a rewritten 1, is treated as not advertised, and so is a wait that could not fit the retry budget or the deadline; re-attach updates the rate without refilling. A bucket admits a call when it holds `min(cost, burst)` tokens, so a call heavier than the burst runs once from a full bucket. On the client, `max_streams` is taken by both `Watch` and `Chat`, and `Chat` uses at most one less so `Watch` can still start.

`GET /stats/rpc` reports the last closed minute, per host, escrow shard, endpoint, zone, peer and client IP. Shards are keyed by live local sessions only. Named peers and IPs are capped per minute and the rest fold into `other`. The host warns once per closed minute with at most 32 banned identities, tagged `rpc_stats` with an `rpc_stats_join` key of host and minute. The host connection tracker counts TCP connections, so over HTTP/2 it does not count streams.

`PeerRPCAdoption` (gateway only) records which path an escrow uses per host: an escrow counts once per host, the path is `h2` while any connection of that child is ready, and releasing an escrow removes idle host series without decrementing the counter.

`DefaultH2MaxConcurrentStreams` (16384) matches `tune.h2.max-concurrent-streams` in versiond-router's HAProxy and must stay above `DefaultRPCMaxStreamsTotal`. With limits on and a finite stream cap, a peer is advertised the smaller of its stream and connection caps, so `DefaultRPCMaxConnsPerPeer` equals `DefaultRPCMaxStreams`.

## Test and testenv hooks

`fortest.go` exposes seams for tests only: resetting the HTTP/2 pool, miss cache and reconnect buckets, installing a clock and TTL, a custom TLS root pool and the release flag. A server can delay its receipt (`WithReceiptDelay`) or hold a response before any byte (`ArmHoldInferenceResponse`, `dev`, `debug` or `development` builds). Testenv builds can drop a payload or forge a challenge answer through trip files; production builds never read them.

A test that pins a transport identity calls `ResetRPCH2ClientPoolForTest` first, or it inherits a pooled client.
