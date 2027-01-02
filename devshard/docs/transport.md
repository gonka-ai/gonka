# Transport

The edge cases of `devshard/transport`: the HTTP and Connect client, the server side that authenticates a call and hands it to `host.Host`, and the courier side of height sync. Long topics have their own documents: [peer connections](./peer-connections.md), [streams and body limits](./transport-streams.md) and [RPC admission](./rpc-admission.md). Tests are in `devshard/transport` unless a path says otherwise.

## Routes and clients

Every session route is under `/devshard/{version}` followed by `/sessions/{id}`; session calls go over Connect at `/sessions/{id}/rpc/{service}/{method}`. The old Echo session routes answer `410 http_session_retired`, and `HTTPClient` returns `ErrHTTPSessionRetired` before posting to one unless `AllowRetiredHTTPSession` is set, which only test servers do. The diffs, mempool and signatures GETs remain. `HTTPClient` implements `user.HostClient`; which calls `RPCClient` sends over Connect is in [peer connections](./peer-connections.md#which-calls-go-over-connect). `SeedHeightSync` over HTTP and `CatalogHealthzURL` need no handshake; the latter is an unsigned health GET at the public host base, not an inference request.

Outbound calls carry W3C `traceparent` and `X-Request-Id` (`observability.InjectOutboundHeaders`), on Connect as HTTP/2 headers through the router. versiond joins them to the gateway span; without them the host starts a new root trace.

## Dialing

The base URL is a peer address that a participant controls. Every dial goes through `common/httpguard`, which refuses private and internal ranges; only an explicit dev or test opt-out turns that off. Redirects are not followed (`noFollowRedirects`), so `Authorization` and session headers never reach another host. Transports are shared per base URL (`sharedTransports`) for connection pooling.

Tests: `TestHTTPClient_RetiredSessionDoesNotPost`.

## Client clones

`WithoutAdmission`, `ClearAdmission` and `CloneWithSigner` share the transport, the height-sync collaborators and the one-shot hooks (`oneShot`), so a hook consumed through one clone is consumed for all of them. `cloneSharing` copies fields one by one because `HTTPClient` holds a mutex and an atomic that must not be copied by value. Disabling admission is an atomic flag, is one-way per client, and clones start from the parent's value; the config is read without a lock on every request, so it is never mutated to turn admission off.

`WithoutAdmission` is for finalize and signature collection and the other sends the session makes around them, so a quarantined host can still be reached to settle.

An HTTP `CloneWithSigner` is a new client and simply re-signs JSON POSTs. An RPC clone keeps the attached `PeerConn`: see [clones with another signer](./peer-connections.md#clones-with-another-signer). `HTTPClient.Close` is a no-op because only `RPCClient` owns a handshake.

## Admission controller

`RequestAdmissionController` decides before a request is sent, and observes its outcome. It is keyed by `ClientConfig.ParticipantKey`, which must be the participant's gonka validator address (`gonka1…`): the same key as the chain-side weights, PoC preservation and escrow membership. A URL, host and port, IP or hostname silently breaks throttling and recovery, because the bucket map no longer lines up with the keys those subsystems use. An empty key skips the controller.

- Admission is decided once per logical request, not per attempt; checking inside the retry loop would burn one slot per retry.
- The controller sees only the final result.
- A rejection by our own limiter is never reported as a transport fault, which would quarantine the host that was just throttled.
- A cancelled request context (client disconnect, race resolved, drain) is our own signal and is not a host fault.
- A call that got no HTTP response goes to `ObserveTransportFailure`.

`Watch` and `Attach` weigh 0 against the peer budget (`RPCProcedureWeight`) and an unknown authenticated RPC weighs 1.

Over Connect, `connectAdmissionPath` maps a procedure to the HTTP path the limiter already classifies, so both transports are limited alike.

Tests: `TestHTTPClient_Send_UsesAdmissionController`, `TestHTTPClient_Send_ObservesUpstream503`.

## Signatures and authentication

A signed request is `sha256(escrow_id || body || timestamp_be8)` in `X-Devshard-Signature` and `X-Devshard-Timestamp`; a timestamp more than `MaxTimestampDrift` (30 s) off is rejected. A Connect call carries the same bytes in a `SignedEnvelope`, so historical HTTP signatures stay valid. The `signature` field of a payload request is the HTTP `Authorization` header value (base64 text) as UTF-8 bytes, not the raw ECDSA bytes, because the server adapter base64-decodes that string.

`Attach` signs `sha256("devshard.attach.v1" || length-prefixed fields)`; the prefixes stop adjacent attacker-controlled fields from shifting into each other. The accepted `protocol_version` is the RPC schema (`devshard.transport.v1`), not the escrow version, which the URL already selected. After `Attach` every RPC carries the hex token in `X-Devshard-Session`.

A `Server` session allows a sender that is the escrow creator, a group member, or a verified warm key of a group member (from session state, else through the bridge, which covers gossip before state knows the key). Gossip is host-to-host, so the gossip handlers accept group members only, never the user. GET routes skip authentication on purpose: they are public observability. `VerifyPOSTAuth` only recovers the sender; callers enforce membership or ownership.

`RequestDecompressionMiddleware` is mounted before authentication, because the signature covers the body and not its transfer encoding.

## Retries over HTTP

Non-inference calls retry 429, 503 and transient dial failures with exponential delay within 5 s (`retry.go`, `doPostRaw`). Chat completions are not retried: a 503 there is a live capacity signal. A context cancellation or deadline is never retried.

- `postOnce` is `post` without that retry. `SeedHeightSync` uses it because the session seed loop owns 429 and 503 retry; a nested retry would eat the 5 s budget inside each attempt.
- `SeedHeightSync` is one attempt bounded by `HeightSeedTimeout` (default `DefaultHeightSeedTimeout`, 5 s). `QueryTimeout` (30 s) would let one silent seed peer consume most of the seed round's 2-minute retry budget.
- Finalize and catch-up sends exchange only protocol state, so they use `QueryTimeout`, not the inference timeout: a dead host must not hold the caller for a model deadline.
- A `ResourceExhausted` from a configured message size cap is not retryable (`isConnectMessageTooLarge`). connect-go has no code for oversize and uses the same code as a real rate limit, so the message text decides; do not remap it to `InvalidArgument`, which would tell callers and metrics the request was malformed.
- `escrow_lookup_limited` is not retried inside the 5 s budget, because the host's unknown-escrow lookup budget refills over a minute.

Tests: `TestHTTPClient_SeedHeightSync_DoesNotRetry503`, `TestHTTPClient_Post_StaysUncompressedUntilItIsTurnedOn`.

## Retries over Connect

The Connect policy matches HTTP: `Unavailable` and quota-style `ResourceExhausted` share the 5 s budget. `Unauthenticated` gets one extra attempt for a token rotation: the client waits `unauthenticatedRetryDelay` (200 ms) for the apply lag, and if `Watch` cleared the token during that pause it waits for the next `Attach` inside the same budget instead of failing with `ErrPeerNotReady`. A stable unauthenticated session fails fast. The caller's deadline still applies.

A chat attempt is retried only when it delivered nothing to the client and spent nothing (`chatAttemptEffects`). The retry must not spend a second limiter token, and the token-race retry runs before the attempt takes peer budget. A mid-stream `Unauthenticated` already wrote to the client, so it is not retried and its budget stays spent. A server quota rejection arrives on the first stream `Receive` and is refunded.

Tests: `TestRPCClient_GetSignaturesUnauthenticatedWaitsForReattach`.

## Grading a failure

The host sets `X-Devshard-Error`, so nothing that reduces a penalty may trust it.

- A non-OK status on the height-sync seed path is not reported to the participant limiter (`IsHeightSyncSeedPath`): the seed is the gateway's own liveness probe.
- A router `undeclared_version` 503 for a catalog miss is exempt (`SkipCatalogQuarantine`) only on non-inference paths and only through `X-Devshard-Router-Error`. The host-settable header and the body phrase do not count, and `/chat/completions` always records the 503, so a host cannot buy inference-path immunity.
- `IsUpstreamRequestFault` is a 5xx that blames what the gateway sent; it must not be penalised. See [The outcome](../cmd/gateway/docs/race.md#the-outcome).
- `IsUpstreamEscrowNotFound` is a host that cannot find the escrow on chain (HTTP 500 with that phrase; Connect `FailedPrecondition` with `escrow_not_found`). `IsSessionNotFound` is a host that does not hold the escrow at all (404 and "session not found"), as opposed to holding it and disagreeing about a nonce. `IsTransientWriteError` is a request the peer never answered, whether or not it saw it.
- `storage_busy` means the host could not persist the diffs in time and applied none, so the same request may be resent. `header_pending` is a legacy code that servers no longer send.
- `invalid_session_token` marks a presented token the child rejected; versiond counts it like an unknown-escrow `Attach`. A missing header is not this code.

Over Connect, `ConnectApplicationStatus` and `connectResultStatus` map a `*connect.Error` back to the HTTP status and `X-Devshard-Error` the server started from. A dial, reset, EOF or HTTP/2 framing error with no status is a transport failure (`isChatTransportFault`); a cancellation or deadline is not a host fault; a size-cap `ResourceExhausted` maps to 413.

Tests: `retry_test.go`.

## Serving peer requests

`Server` wraps a `host.Host`. The `Serve...` methods are the transport-neutral cores behind both the HTTP and Connect routes. `ServeInference` and `ServeHeightSyncRepair` authorise the sender themselves; for the verify, challenge and gossip cores the caller does.

- `SetPeerClients` stores the slot-to-client map, including this host's own slot so a timeout verification can reach the executor when it is this host, and installs the repair probe. Store host-signed `SelectTransport` results so that the `Attach` identity matches gossip and `RepairProbe`'s signer clone is identity-preserving.
- Slots without a client are resolved lazily. A lookup that outlives `peerLookupWait` keeps running and fills the slot for the next caller; a failed lookup is answered from cache for `peerLookupRetry`. `Lazy` is the same mechanism for any client: concurrent callers share one build, a build that finishes after `Close` is released, and `wait` and `retry` default to 5 s and 10 s.
- `CloseOutbound` stops gossip and releases peer connections. `Host.Close` is separate: call this before or together with it.
- `ServeGossipNonce` requires a 32-byte state hash (the gossip seen map stores it; the same bytes fail again, so a bad one is not a conflict) and a state signature that recovers to an actor of the claimed slot. Slot ids are the compact range `0..len(group)-1`, checked before indexing.
- A `post_state_root` mismatch answers 500 with `divergenceHTTPBody`: the message keeps the phrase gateways match, and `host_state` carries the host's root inputs so the gateway can name the field that differs.
- The chat frame stream is signed by the inference's executor from its first byte, before the receipt is written.
- The receipt is flushed past the chat gzip cut (`flushSSENow`) so its frame is on the wire before execution starts; token flushes stay on `flushSSE`. `ChatFrameSink` also exposes a flush that returns an error, because `http.Flusher.Flush` cannot.
- Replayed stored responses strip logprobs unless the optimisation is disabled or the caller asked for them. A single-object body is compacted so embedded newlines cannot split SSE framing. `parseSerializedStreamedEvents` accepts only a single-key `{"events":[…]}` object of strings, so a non-streaming completion that has an `events` field is not mistaken for one.
- Catch-up diffs are counted before they are decoded; see [decoding within budget](./transport-streams.md#decoding-within-budget). `DevshardMetaEvent.UnmarshalJSON` enforces the transaction count before decoding any mempool entry, also for a caller that unmarshals an SSE event directly.
- `ServeSeedHeightSync`, `ServeHeightSyncRepair` and `HandleHeightSyncRepair` are described under [height sync at the transport](#height-sync-at-the-transport). `RequestDecompressionMiddleware` removes `Content-Encoding` and the length header once the encoding is consumed.
- `RateLimitMiddleware` limits requests per sender (default 100 per second, burst 200). It belongs inside `AuthMiddleware`, which sets the sender; a throttled chat request is recorded as a terminal `no_receipt_interrupted` outcome, so it does not fail silently.

Tests: `TestSetPeerClients_ReleasesReplacedLookup`, `TestCloseOutbound_ClosesResolvedClients`.

## Timeout and error-miss verification

`ServeVerifyTimeout` and `ServeVerifyErrorMiss` are for the escrow owner only; `ServeChallengeReceipt` is for the owner or a group member. A host that does not hold the session creates it only from a creator-signed start in the diffs (`PeekStartProof`, which bounds the page before decoding).

- While a check is in flight, or after an accept vote, a second verify-timeout for the same inference and reason starts no new check and replays any stored vote. After a reject or an error it checks again.
- Timeout votes sign refused or execution only.
- A slot that publishes no `InferenceUrl` is unreachable. Any other lookup failure is this verifier's own blind spot, and it abstains (`ErrPeerUnresolved`): accepting would vote against an executor it never challenged.
- The catch-up diffs of a verify-error-miss request, the Finish transaction included, share one decode budget.
- A challenge-receipt with a nil payload and diffs is a catch-up whose mempool the verifier discards, and building it takes the host lock, so it is built only when the request has a payload or no diffs. An execution vote sends no diffs and reads that mempool.
- For a refused timeout the verifier reads the executor's tip, then challenges with the diffs after it one page at a time, within `RefusalVerifyBudget` even when the client allows a longer vote. A gap in the stored journal is an error, and the page already built is not delivered.
- The executor counts as unreachable on a missing peer session, a 429, a timeout, a cancellation or network failure, and Connect `Canceled`, `DeadlineExceeded`, `Unavailable`, `Unknown` or a `ResourceExhausted` that is not a size refusal. `storage_busy`, header-pending, message-size refusals and other HTTP statuses, 404 and 500 included, mean it answered.
- - `PeekStartProof` runs for any group peer before a session exists, on every challenge and verify route. It counts the body under `PageLimits`, the widest of their budgets, and each route applies its own after binding.
- The refusal journal reads pages lazily: a cursor jump leaves rows behind the nonce, while a hole leaves the next stored nonce ahead of it and is reported.
- A verify-timeout message carries the prompt only for a refused vote, which hashes it against the start diff and challenges the executor with it; an execution vote checks status and mempool.

Tests: `TestClassifyPayloadFetchError_ReleasedPeersWithRateLimitDoesNotVote` (`cmd/devshardd`), `refusal_rpc_test.go`.

## Height sync at the transport

The wire rules are in [the height sync proposal](./proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md) and the session side in [height sync in the session](./height-sync-session.md). The transport owns the courier cache and the audit edge.

### Courier cache

`HeightSyncPeerTips` keeps the verbatim originator anchor sections observed from hosts, shared by all of a session's clients, and tracks propagation per recipient.

- `RequireVerifiedBlob` is true by default: `MaxFresh` and `Carry` use only entries stored with a verified signed origin blob (`RecordOriginWithBlob`). Only tests opt out.
- Freshness is judged by the time the section carries. A claim that carries none is never fresh, and the local receipt time (`storedAt`) is used only so an operator can see its age; a consumer must not read that age as freshness (`ObservedAtKnown`). `Eligible` mirrors the carry rule, so an ineligible tip is never reported as a live height.
- `Carry` merges the freshest tip into a section without overwriting the carrier's timestamp. Propagation to a recipient only moves forward.

### Client hooks and server edge

The request mutate hook (`HeightSyncRequestMutateHook`) is for tests and debugging; it runs after `Decide` and carry-forward, once across clones. A 404 or an oracle miss means no anchor.

An inbound anchor is checked against `Latest()` when that is already the claimed height and otherwise against `Oracle.At`; an unknown height (future tip, or no historical header on an older `dapi`) stays pending so a later request can still warn. A lie often arrives after the local tip has passed the height, so it is compared at once rather than waiting for an exact-height tick.

A request whose nonce is inside an active forced sync turn and carries no anchor section is logged, recorded in the audit ring as dispute evidence and processed normally, never rejected. The diff that opened the turn is the only trigger: a user who strips the section violates its own signed diff.

The seed route (`POST …/height-sync`, owner only) is on whenever height sync is, unless `WithHeightSyncSeedRPC(false)` follows; off leaves the host correct but unseedable. A repair probe is answered with its height by any reachable group member (`ServeHeightSyncRepair` authorises group members only); only the requester decides that a peer is unreachable. `RepairProbe` gives the probe `DefaultRepairTimeout` (3 s) when the caller has no deadline, and a timeout, missing or bad signature is an error that the host records as unreachable. It re-signs with the host key, so the peer client must have attached as that signer. Answering a probe reads the oracle but must not advance the responder's height tracker with that tip: hosts that applied the same diffs would then disagree about whether a turn is still open (`TestRepairProbe_OracleAheadDoesNotDegradeOpenTurn`).

Tests: `TestHTTPClient_ParseSSE_InboundHeightSyncAudit`.

## Rate limits and traffic statistics

The Connect limits and environment variables are in [rate limits](./grpc-transport-connection.md#rate-limits) and [RPC admission](./rpc-admission.md).

- `DEVSHARD_RPC_LIMITS=off` disables every interceptor bucket and the `Attach` floor; `-1` disables one cap; unset uses the default; `0`, garbage and the `UnlimitedRPCLimit` sentinel warn and use the default. An `Attach` floor above `MaxRPCAttachFloorPerMin` is clamped. Per-IP `Attach` limits belong to versiond or the proxy, not here.
- The client mirrors the advertised budget: a `PeerConn` paces opted-in calls to the peer's messages per minute and burst times `RPCProcedureWeight`. A value below 10 or above one million, including a rewritten 1, is treated as not advertised, and so is a wait that cannot fit the retry budget or the deadline. Re-attach updates the rate without refilling.
- A bucket admits a call when it holds `min(cost, burst)` tokens, so a call heavier than the burst runs once from a full bucket. Successful calls refund IP `Attach`, which is not paced.
- On the client `max_streams` is taken by `Watch` and `Chat`, and `Chat` uses at most one less, so `Watch` can still start.
- `DefaultH2MaxConcurrentStreams` (16384) matches `tune.h2.max-concurrent-streams` in versiond-router's HAProxy and versiond's public listener, because one connection carries every peer's `Watch`; `versioned` copies the value since it cannot import this module. Keep it above `DefaultRPCMaxStreamsTotal`.

`GET /stats/rpc` reports the last closed minute per host, escrow shard, endpoint, zone, peer and client IP. `RPCTraffic` shards by peer or IP so requests do not share one mutex, and `Attach`, which has no key, is spread round-robin. Only live local sessions create a shard row, and `EnsureShard` adds an empty row for a served escrow. Named peers and IPs are capped per minute and the rest fold into `other`; a key already named this minute is allowed on every shard. The host warns once per closed minute without holding shard locks, with at most `RPCStatsBannedIdentityLogCap` (32) banned identities, tagged `rpc_stats` with an `rpc_stats_join` key of host and minute. The host connection tracker counts TCP connections, so over HTTP/2 it does not count streams.

`PeerRPCAdoption` (gateway only) records which path an escrow uses per host: an escrow counts once per host, the path is `h2` while any connection of that child is ready, and releasing an escrow removes idle host series without decrementing the counter.

Tests: `TestPeerRPCAdoption_ReleaseLastJSONPeerDeletesHostRPC`, `TestPeerRPCAdoption_ReleaseKeepsReadyPeerConn`.

## Test and testenv hooks

`fortest.go` holds seams for tests only: resetting the HTTP/2 pool, miss cache and reconnect buckets, installing a clock and TTL, a custom TLS root pool and the release flag. A test that pins a transport identity calls `ResetRPCH2ClientPoolForTest` first, or it inherits a pooled client. A server can delay its receipt (`WithReceiptDelay`) or hold a response before any byte (`ArmHoldInferenceResponse`, `dev`, `debug` and `development` builds). Testenv builds can drop a payload or forge a challenge answer through trip files; production builds never read them.
