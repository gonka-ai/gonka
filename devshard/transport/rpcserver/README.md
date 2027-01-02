# `transport/rpcserver` — the Connect server side of peer RPC

This package serves the peer RPC services (`PeerAuth`, `Session`, `Gossip`, `Payload`) that a host child mounts under `/sessions/{id}/rpc/`. It owns admission: who may call, how much, and how long a call may hold a resource. The work behind each call belongs to `transport.Server` and the host.

The wire-level picture (routes, handshake, rate limit table, HTTP/2) is in [`docs/grpc-transport-connection.md`](../../docs/grpc-transport-connection.md); token layout and key derivation for several children are in [Peer RPC sessions under HA](../../docs/high-availability-architecture.md#peer-rpc-sessions-under-ha).

## Admission order

`NewMux` wraps every Connect service in `handshakeGate`, which runs before Connect reads the request body. A unary interceptor alone would run only after protobuf decode.

1. `Attach` is the only call that needs no session. Its body is capped at 4 KiB, because the path is unauthenticated and must not buy a large read before ECDSA. A larger declared length is refused without taking a bucket token.
2. Every other call needs a live `x-devshard-session` token. An empty header is `handshake required`; a token that was presented and is forged or expired also carries the header versiond counts, so a client that has not attached yet does not spend the per-IP budget.
3. A procedure that is not mounted is answered as unimplemented before any weight is charged and before Connect reads the body.
4. `Chat` is counted as pending and gets a read deadline. Its stream slot and weight are taken later, by `admitChat`, once the peer has proved to be the escrow owner.
5. `Watch` costs no weight. Other unary calls are charged in the gate; the interceptor charges only a call the gate has not charged, which is the case in a mux built without the wrapper.

The interceptor repeats the session check only when no peer is bound yet, so it is a complete gate for a mux built without the wrapper. The peer identity of a data RPC is the handshake peer plus the escrow in the URL; handlers must not read a sender from the request body.

## Attach and session tokens

`Attach` on `_` (`transport.HostRPCEscrowID`) is only for renewing a live token and for `Watch`: `_` is not a roster, so it cannot open a session. A renewal without a live token is refused before ECDSA and before the anonymous bucket, without the versiond header, and the client then attaches on a real escrow.

An `Attach` on a real escrow URL always runs the roster check (`AllowPeer`), even when the peer already holds a session, so a dropped `Watch` cannot re-attach on a settled escrow. A live renewal on `_` skips it. A host that cannot decide returns an error that is mapped like a JSON session error, never as a rejected peer.

The token is host-wide: it authorises every escrow this child serves. The roster is checked at the `Attach` door and again by each data RPC for its own escrow, not by the token lookup. The token is an HMAC over the key id, host address, version, peer address, attach time, expiry and the hash of the attach nonce, so any child of the same host and version with the same key verifies it. Production derives `SessionKey` from the host private key; an empty key means a random one, so only that process admits its tokens. Bumping `SessionKeyID` logs every peer out. A verifying child accepts a token up to 5 s past its expiry, which covers clock difference between replicas of one host; client clock drift is already bounded at `Attach` by `transport.MaxTimestampDrift`. The attach time is the earlier of the signed timestamp and the host clock, so the same past-dated request yields the same token and a future-dated one buys nothing.

The default lifetime is 2 minutes. A token alone is enough for reads; `Chat`, gossip and height sync also require the peer's envelope signature.

## Attach budgets

`VerifyAttach` is ECDSA on an unauthenticated path, so it is bounded before it runs. `peer_address` is an unverified claim at that point, so it is never a budget key. Without a live token the order is: the origin bucket (`X-Real-IP` set by nginx or proxy-router: one IPv4 address or one IPv6 /64), then the process floor. A header that is missing or not an address gives no origin key, and no shared key is invented for that case. A refusal by the origin bucket spends no process token. The origin table holds at most 4096 entries; idle ones are evicted in batches, and when every old entry is in flight a new address runs on the process floor alone, so a full table cannot lock out a newcomer.

When the process cap is not larger than the origin cap, the origin share drops to one fifth of the process cap (at least 1), so one address stays below a process budget larger than 1. The origin bucket is an admission gate, not a budget clients pace to, so `AttachResponse.limits` advertises the IP fields as unlimited.

An `Attach` that presents a live token spends the token peer's renewal bucket instead (burst 4, 4 per minute; a client renews at 75% of the TTL, and this bucket is what bounds the ECDSA one peer can buy without the floor). Skipping the anonymous buckets is conditional: a signature that does not verify, or that belongs to a different peer than the token's, spends one process token after the fact.

The origin refusal message contains the process refusal message as a prefix, because retrying clients match that substring. Code that classifies refusals must test the origin message first.

`MaxSessions` caps concurrent `Watch` streams.

## Streams and Chats

Three counters are independent, so a full roster of one kind cannot refuse another:

| Counter | Cap | Held |
| --- | --- | --- |
| `Watch` | 8 per peer, `MaxSessions` per child | while the stream is open |
| pending `Chat` | 512 per peer, 2048 per child | from the gate until the stream slot is taken or the request ends |
| `Chat` stream slot | `max_streams` minus one per peer, `MaxChatsTotal` per child | from `admitChat` until the send side stops accepting frames or the handler returns |

Eight watches per peer cover two HA replicas, two generations during a rolling deploy and two streams per process while a reopen unwinds. Replicas of one participant share a signer and count as one peer, as do several tokens of one signer.

Only the escrow owner takes a Chat slot, and only after the envelope has been read, so a slot member or an unread envelope never holds one. A stream-cap refusal spends no weight. The slot is released once: both the send path and the handler's deferred release are safe.

Two deadlines bound a `Chat`. `ChatReadTimeout` (15 s) bounds reading the envelope of at most 10 MiB, because the proxy streams the body. `ChatSendTimeout` (30 s) bounds one `ChatFrame` send, not the inference; it is cleared after each send so time waiting on the model is not counted. A failed send releases the slot, while the generation may keep running. A `Watch` send deadline is likewise cleared after each heartbeat: leaving it armed would reset the HTTP/2 stream in the idle gap.

The HTTP/2 `SETTINGS` stream limit is separate and stays `transport.DefaultH2MaxConcurrentStreams`.

## Weight and unknown peers

Authenticated calls spend a per-peer weight bucket (`transport.RPCProcedureWeight`). A request is admitted when the bucket holds `min(cost, burst)` tokens, so one call heavier than the burst runs from a full bucket and overdrafts. A bucket is looked up under the map lock and charged under its own lock. When the table is full, idle keys are evicted in batches and a new peer is refused, so known peers keep the advertised rate. Refusals are logged once per zone per minute, so an origin refusal cannot hide a process-floor one.

## Binding a session

A data RPC resolves its escrow through `SessionLookup`, and the method decides whether a session may be created:

| Method | Creates a session |
| --- | --- |
| `SessionServerExisting` | never (observability reads) |
| `SessionForParticipant` | never (gossip, repair); a stranger gets nothing |
| `SessionForOwner` | only for the escrow creator (`Chat`, seed); a slot member gets nothing |
| `SessionForStartProof` | when the diffs carry a creator-signed `MsgStartInference` whose `protocol_version` matches this child (`ChallengeReceipt`, `VerifyTimeout`, `VerifyErrorMiss`) |

`VerifyTimeout` and `VerifyErrorMiss` further restrict the start proof to the owner, so a group member cannot spend the host's single answer. A start proof is used only after the caller has checked the signed envelope. `ChallengeReceipt` decodes its diffs during binding only when the escrow is not already bound; the verify calls always decode them first. `AdaptLookup`, for tests and observability, answers every method from the existing sessions only.

For `Chat` and the height-sync seed the owner check runs before the envelope signature, and the charge comes before the envelope ECDSA check. `VerifyTimeout` and `VerifyErrorMiss` verify the envelope first. `GetPayload` on a host with no session row loads the chain roster and never creates a session. `transport/rpcserver` checks diff and transaction counts before unmarshalling the payload, so an over-count request is refused before its objects are allocated.

`MapSessionError` is the Connect form of the JSON `sessionHTTPError`. A storage index rebuild is reported as unavailable with the `initializing` code and an unreachable chain with `chain_unavailable`; a pending block header is also unavailable but has no wire code of its own. A `Chat` refused by the owner or envelope checks is counted as a no-receipt chat; seed and verify calls are not.

## Services and size limits

`NewMux` requires an `auth` handler and panics on nil. Services that are not configured still occupy their Connect paths so the public URL shape is stable. Connect read caps are set per handler, so `Session` is served by three handlers routed by procedure path (small queries, dispute calls and `Chat`) and `Gossip` by two (nonce and txs): dispute calls that carry a prompt and catch-up diffs get the larger cap, while the small queries (`GetDiffs`, `GetMempool` requests included) stay at 16 KiB. `Chat` accepts 10 MiB with gzipped requests and never compresses responses per frame, because each chunk is already one application gzip stream. `GetPayload` responses may be up to `DefaultRPCPayloadSendMaxBytes`, and clients still apply a per-inference read limit.

## Shutdown and statistics

`Close` refuses new `Attach` and gated calls and ends `Watch` streams, so `http.Server.Shutdown` can drain. Unary calls that already bound a peer finish.

The inbound traffic recorder behind `GET /stats/rpc` records a shard row only for a live local session (`LiveSession`, an in-memory lookup that must not create, recover or query), never for the raw URL.
