# RPC admission

How `devshard/transport/rpcserver` decides who may call a host child's peer RPC, how much, and how long a call may hold a resource. The package serves `PeerAuth`, `Session`, `Gossip` and `Payload` under `/sessions/{id}/rpc/`; the work behind each call belongs to `transport.Server` and the host. The wire picture is in [Peer RPC connection setup](./grpc-transport-connection.md), key derivation across children in [Peer RPC sessions under HA](./high-availability-architecture.md#peer-rpc-sessions-under-ha). Tests are in `devshard/transport/rpcserver`.

## Admission order

`NewMux` wraps every service in `handshakeGate`, which runs before Connect reads the request body; a unary interceptor alone runs after protobuf decode.

1. `Attach` is the only call that needs no session. Its body is capped at 4 KiB (`maxAttachRecvBytes`) because the path is unauthenticated and must not buy a large read before ECDSA. A longer declared length is refused without taking a bucket token.
2. Every other call needs a live `x-devshard-session` token. An empty header is `handshake required`. A token that was presented and is forged or expired also carries `invalid_session_token`, which versiond counts per IP; a client that has not attached yet must not spend that budget. The log for a forged token is debug, not warn, since this path needs no credentials.
3. A procedure that is not mounted is answered as unimplemented before any weight is charged and before Connect reads the body.
4. `Chat` is counted as pending and gets a read deadline. Its stream slot and weight are taken later, by `admitChat`, once the peer has proved to be the escrow owner.
5. `Watch` has weight 0. Other unary calls are charged in the gate.

The interceptor repeats the session check only when no peer is bound yet, so it is a complete gate for a mux built without the wrapper; nothing off the wire can set that context value. The identity of a data RPC is the handshake peer plus the escrow in the URL. Handlers must not read a sender from the request body.

## Attach and session tokens

The `_` route (`transport.HostRPCEscrowID`) serves only token renewal and `Watch`: `_` is not a roster, so `Attach` there cannot open a session. A renewal there without a live token is refused before ECDSA and before the anonymous bucket (`hostRenewalRefused`), without `X-Devshard-Error`, so versiond does not charge the origin for a token that ran out.

An `Attach` on a real escrow URL always runs the roster check (`AllowPeer`), even when the peer already holds a session, so a dropped `Watch` cannot re-attach on a settled escrow. A live renewal on `_` skips it. A host that cannot decide returns an error mapped like a JSON session error, never a rejected peer.

The token is host-wide: it authorises every escrow this child serves, and `LookupToken` does not check a roster. The roster is checked at the `Attach` door and again by each data RPC for its own escrow. The token is an HMAC over key id, host, version, peer address, attach time, expiry and the hash of the attach nonce, so any child of the same host and version with the same key verifies it. Production derives `SessionKey` from the host private key; an empty key means a random one, so only this process admits its tokens. Bumping `SessionKeyID` logs every peer out. `maxSessionTokenBytes` (512) bounds the bearer and `maxAttachNonceBytes` (32) the nonce.

A verifying child accepts a token up to `sessionTokenSkew` (5 s) past expiry, which covers clock difference between replicas of one host only; client drift is already bounded at `Attach` by `transport.MaxTimestampDrift` and does not extend expiry. The attach time is the earlier of the signed timestamp and the host clock, so the same past-dated request yields the same token and a future-dated one buys no extra lifetime.

The default lifetime is 2 minutes. A token alone is enough for reads; `Chat`, gossip and height sync also require the peer's envelope signature.

Tests: `TestPeerAuth_ForeignTokenRenewalOnHostURLIsRefused`, `TestPeerAuth_TokenWorksOnOtherEscrow`, `TestPeerAuth_ReplayReturnsTheSameToken`, `TestPeerAuth_ReplicaAdmitsTheOtherChildsToken`, `TestPeerAuth_CloseEndsWatchAndStopsAdmitting`, `TestHandshakeGate_InvalidTokenSetsDevshardError`.

## Attach budgets

`VerifyAttach` is ECDSA on an unauthenticated path, so it is bounded before it runs. `peer_address` is unsigned at that point and is never a budget key.

Without a live token the order is the origin bucket (`X-Real-IP` set by nginx or proxy-router: one IPv4 address or one IPv6 /64), then the process floor. `RemoteAddr` is not used, since it is versiond. A header that is missing or not an address gives no origin key, and no shared key is invented for it. A refusal by the origin bucket spends no process token.

- Process floor: 50 tokens refilled at 50 per second (`defaultAttachBurst`, `defaultAttachRefillPerSec`), at most 50 verifications in flight, `Retry-After: 1`. A configured floor below 50 is both burst and refill; `math.MaxInt` turns both buckets off.
- Origin bucket: 10 tokens refilled at 10 per second, 4 in flight (`defaultOriginAttach*`). When the process cap is not larger, the origin share becomes a fraction of it (`originShare`), at least 1, so one address cannot empty the shared bucket; a process cap of 1 cannot be split.
- The origin table holds at most `maxOriginAttachEntries` (4096). Idle entries are evicted front first; one with a verification in flight stays. When the table is full of in-flight entries, a new address runs on the process floor alone, so a full table cannot lock out a newcomer.
- The origin bucket is an admission gate and not a budget clients pace to, so `AttachResponse.limits` advertises the IP weight as unlimited.

An `Attach` that presents a live token spends that peer's renewal bucket instead (`renewalBurst` 4, `renewalPerMin` 4; a healthy client refreshes at 75% of a two-minute TTL). The bucket bounds the ECDSA one peer can buy without the anonymous floor. Skipping the anonymous buckets is conditional: a signature that does not verify, or that recovers a peer other than the token's, spends one process token after the fact (`takeAttachToken`), and if the bucket is empty the request is not admitted. A bad signature still returns its auth error; a peer mismatch with an empty bucket returns the process-floor refusal.

The origin refusal message contains the process refusal message (`attachProcessLimitMessage`) as a prefix, because retrying clients match that substring. Code that classifies refusals must test the origin message first.

Tests: `TestPeerAuth_AttachFloorBeforeVerify`, `TestPeerAuth_MissingOriginUsesProcessFloorOnly`, `TestOriginShareStaysUnderProcessCap`, `TestOriginAttachTableKeepsInFlight`, `TestPeerAuth_LiveTokenWrongPeerChargesBucket`, `TestHandshakeGate_OversizedAttachDoesNotConsumeFloor`.

## Streams and Chats

Three counters are independent, so a full roster of one kind cannot refuse another:

| Counter | Cap | Held |
| --- | --- | --- |
| `Watch` | `maxWatchesPerPeer` (8) per peer, `MaxSessions` per child | while the stream is open |
| pending `Chat` | `maxPendingChatsPerPeer` (512) per peer, `maxPendingChatsTotal` per child | from the gate until the stream slot is taken or the request ends |
| `Chat` stream slot | `max_streams` minus one per peer, `MaxChatsTotal` per child | from `admitChat` until the send side stops accepting frames or the handler returns |

`SETTINGS_MAX_CONCURRENT_STREAMS` is separate and stays `transport.DefaultH2MaxConcurrentStreams`.

- Eight watches per peer cover two HA replicas, two generations during a rolling deploy, and two streams per process while a reopen unwinds. A reconnect holds the old and new `Watch` at once. Replicas of one participant share a signer and count as one peer, as do several tokens of one signer, so one peer cannot fill `MaxSessions` by minting tokens.
- Chat uses at most `max_streams - 1` when `max_streams` is above 1, so a `Watch` can be held beside it.
- Only the escrow owner takes a Chat slot, and only after the envelope has been read, so a slot member or an unread envelope never holds one. A stream-cap refusal spends no weight.
- The slot is released once (`releaseOnce`): the send path and the handler's deferred release both call it, and a second call must not drop a sibling's slot.
- Pending Chats hold an HTTP/2 stream and a goroutine but no slot, and `ChatReadTimeout` ends each one.

`ChatReadTimeout` (15 s) bounds reading an envelope of at most 10 MiB; the child has no server `ReadTimeout` and the proxy streams the body, so without it an unread `Chat` waits for the proxy's client timeout. A `Chat` that never reached the handler after its deadline is counted as a read timeout. The read deadline can stay armed after the envelope is read, since it only fails reads of a body already at EOF. `ChatSendTimeout` (30 s) bounds one `ChatFrame` send; it is cleared after each send so waiting on the model is not counted. A failed send releases the slot. The `Watch` write deadline is absolute and is cleared after each heartbeat: the next one is later than `WatchWriteTimeout`, so leaving it armed resets the HTTP/2 stream in the idle gap.

Tests: `TestChannelLimit_WatchCapIsSeparateFromStreams`, `TestChannelLimit_WatchCapPerPeerAcrossTokens`, `TestChannelLimit_ChatReservesWatchSlot`, `TestChat_NonOwnerStalledEnvelopeTakesNoSlot`, `TestChat_ReadDeadlineEndsUnreadEnvelope`, `TestChat_ReadDeadlineDoesNotEndLiveStream`, `TestChat_SendDeadlineFreesSlotWhenGatewayStopsReading`.

## Weight and unknown peers

Authenticated calls spend a per-peer weight bucket (`transport.RPCProcedureWeight`) with a burst of 10% of the minute. A request is admitted when the bucket holds `min(cost, burst)` tokens and then subtracts the cost, so a call heavier than the burst overdrafts a full bucket; refill is still capped at the burst.

A bucket is looked up under the map lock and charged under its own lock, so peers do not serialise on the token arithmetic. At `MaxEntries` idle keys are evicted a batch at a time, and then a new peer is refused, so known peers keep the advertised rate; stream maps refuse new peers rather than clearing. Refusals are logged once per zone per minute, so an origin refusal cannot hide a process-floor one.

## Binding a session

A data RPC resolves its escrow through `SessionLookup`, and the method decides whether a session may be created:

| Method | Creates a session |
| --- | --- |
| `SessionServerExisting` | never (observability reads) |
| `SessionForParticipant` | never (gossip, repair); a stranger gets nothing |
| `SessionForOwner` | only for the escrow creator (`Chat`, seed); a slot member gets nothing |
| `SessionForStartProof` | when the diffs carry a creator-signed `MsgStartInference` whose `protocol_version` matches this child (`ChallengeReceipt`, `VerifyTimeout`, `VerifyErrorMiss`) |

A change that creates a session for anyone else lets a stranger make the host build and bind state.

- A start proof is used only after the caller has checked the signed envelope. `VerifyTimeout` and `VerifyErrorMiss` use `bindOwnerStartProof`, so a group member cannot spend the host's single answer. `ChallengeReceipt` is owner or group (verifier to executor) and decodes its diffs during binding only when the escrow is not already bound.
- For `Chat` and the seed the owner check runs before the envelope signature, and the charge is taken before ECDSA (`openSignedOwnerAdmit`).
- `AdaptLookup`, for tests and observability, answers every method from existing sessions only, so a slot member's `Chat` is refused without creating one.
- `GetPayload` on a host with no session row loads the chain roster (`SetUnboundGetPayload`) and never creates a session.
- `checkDiffsPayload` and `checkTxsPayload` run before `unmarshalPayload`, so an over-count request is refused before its objects are allocated.

Tests: `TestSessionHandler_OwnerVsGroup`, `TestChat_NoReceiptBeforeServeInference`, `TestRPCTraffic_ShardRowsOnlyForLiveSession`.

## Session errors

`MapSessionError` is the Connect form of the JSON `sessionHTTPError`. A storage index rebuild (`storage.ErrStorageIndexRebuilding`) is unavailable with the `initializing` code, and an unreachable chain is `chain_unavailable`. A pending block header is plain unavailable with no wire code of its own: challenge apply no longer depends on it. A `Chat` refused by the owner or envelope checks is counted as a no-receipt chat; seed and verify calls are not.

## Services and size limits

`NewMux` panics on a nil `auth`, so `Attach` cannot run on a nil receiver. Services that are not configured still occupy their Connect paths, so the public URL shape is stable, and `handshakeGate` answers them as unimplemented.

`PeekStartProof` decodes under the widest page limits before a session exists; see [timeout and error-miss verification](./transport.md#timeout-and-error-miss-verification).

Connect applies read caps per handler and not per method, so `Session` is served by three handlers routed by procedure path (small queries, dispute calls, `Chat`) and `Gossip` by two (nonce, txs). Dispute calls carry a prompt and catch-up diffs and get the larger cap; `GetDiffs` and `GetMempool` requests stay at 16 KiB. `Chat` accepts 10 MiB with gzipped requests and never compresses responses per frame, because each chunk is already one application gzip stream. `GetPayload` responses may be up to `DefaultRPCPayloadSendMaxBytes` (512 MiB), and clients still apply their per-inference limit. See [size caps](./transport-streams.md#size-caps).

## Shutdown and statistics

`Close` refuses new `Attach` and gated calls and ends `Watch` streams, so `http.Server.Shutdown` can drain. Unary calls that already bound a peer finish.

The recorder behind `GET /stats/rpc` adds a shard row only for a live local session (`LiveSession`), an in-memory lookup that must not create, recover or query. The shard key is never the raw URL id.
