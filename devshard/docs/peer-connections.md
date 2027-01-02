# Peer connections

`PeerConn` (`devshard/transport/peerconn.go`) is the client half of peer RPC: it holds one authenticated session to a host child and shares it between every escrow client that child serves. This document lists the edge cases a change to it, to `RPCClient`, or to the HTTP/2 dialer must keep. The handshake itself and the server side are in [Peer RPC connection setup](./grpc-transport-connection.md) and [RPC admission](./rpc-admission.md); retry and failure grading are in [Transport](./transport.md).

## Identity and sharing

The registry key is host child plus signer (`PeerConnConfig.registryKey`). The base URL is not part of it: the server keeps one session per peer address, so two `InferenceUrl`s for the same child and signer share one `Watch`, and two signers never share one.

`PeerChildID` (`address@version`, `version` is `direct` when empty) is the identity in metrics and adoption. `BindEscrowHosts`, `SetPeerConnReady` and `PeerConnRegistered` must use the same string. The metric series of one object is keyed by the object address (`PeerConn.connID`), not by the registry key: `acquirePeerConn` builds a `PeerConn` outside the lock and closes it when another goroutine won the insert, and that `Close` must not drop the winner's series.

`NewPeerConn` publishes the child state explicitly because the zero state already is unauthenticated, so `setState` would be a no-op and the gauge would not exist until the first transition.

`Release` drops the last reference and removes the map entry under `peerConnMu`, so `acquirePeerConn` cannot take a reference on a connection that is closing. `RPCClient.ownsConn` is true only on the value that holds the registry reference; clones made for finalize or for another signer must not release it.

## Starting and doors

`Attach` on a real escrow is how a client proves it belongs to the roster. The escrows of live `RPCClient`s are the connection's doors. The first `Attach`, and any `Attach` after the session is lost, goes through a door; `Watch` and renewals go to `HostRPCEscrowID` (`_`), which is not a real escrow and only keeps the `/sessions/:id/rpc/` route shape that versiond matches.

A registry-backed connection starts from the first `NewRPCClient`, after `addDoor`, so that the first `Attach` has a door. A connection built with `NewPeerConn` directly (`refs` is 0) must be started by the caller.

A door the host answers as settled or unknown goes to `deadDoors`, and `killDoor` moves on to the next one. A settled door is not reopened by the attach loop; a door answered `escrow_not_found` can be, because that answer may only mean the host's chain node lags (see below). `ReviveDoor` puts the caller's escrow back, settled or not. `DoorRefused` reports the host's claim that this escrow is closed, and `DoorRefusals` counts those answers and is not reset by a revival, so a reader cannot be fooled by another caller reviving the door. When no door is left the loop clears the token, waits for one to appear and does not call `Attach`.

The attach loop takes the door a caller last asked for (`WaitReady` or `ReviveDoor`), else the newest escrow: older doors are likelier to be gone, and each refusal of a gone one spends the host's small per-address miss budget. Escrow ids are canonical decimals of the chain's counter, so the longer id, else the lexically greater one, is newer.

A refusal about one escrow that does not kill its door skips that door for the rest of the `Attach` pass: any other `FailedPrecondition` except "host shutting down" (a child on its way out, which says nothing about one escrow), `PermissionDenied`, `NotFound`, `chain_unavailable`, and an exhausted escrow lookup budget, because a door the host already loaded needs no lookup. A pass that fails after an exhausted lookup budget returns that refusal, so the loop still waits out the 429 (see "The attach loop and its waits").

With no usable door and no live session, the loop reopens the newest still-held door that was refused but not settled. It waits `doorReopenInterval` (1 minute, matching the host's unknown-escrow cache, `defaultUnknownEscrowLookupTTL` in `cmd/devshardd/session`, so an earlier retry would get the same answer) from that door's last refusal or the last reopening. Each reopening doubles the wait up to `doorReopenIntervalMax` (16 minutes), because the miss budget is per address and shared by every connection from it. Only a refusal of the reopening candidate restarts the wait, so another door cannot postpone it. A successful `Attach`, or a new escrow door, brings the wait back to 1 minute.

A test that runs the attach loop inside a `synctest` bubble must serve requests from an in-process handler, so the bubble holds no socket, and must swap in a peer release channel made inside the bubble: an attached session selects on it, and the package's own channel never blocks the bubble durably.

Doors have their own condition channel (`doorWaitMu`, `doorCh`), separate from `waitCh`, so that the attach loop and `WaitReady` callers do not consume each other's wake-up. `waitCh` is closed and replaced on token publication, on `ready`, when the last door dies and on `Close`.

## Calls before a token exists

A first attempt issued before `Attach` published a token fails with `ErrPeerNotReady`; it does not wait for `Attach`. `Chat`, `GetPayload` and a timeout vote call `WaitReady` up front, bounded by `chatReadyTimeout` (10 s), and a retry of a unary call waits until its retry deadline (`waitReadyForRetry`). The bound is there so that a dead origin cannot hold an attempt until the inference or caller deadline.

When that budget runs out while the caller is still waiting, the miss is a host transport failure. A caller cancel is not one. A payload fetch whose own wait expired, or whose token disappeared while the request was being built, returns `ErrPeerPayloadUnanswered`, which wraps `ErrPeerNotReady`. A connection that this process already closed stays a plain `ErrPeerNotReady`, because it says nothing about the executor.

`WaitReady` points the next first handshake at the waiter's own escrow and fails at once when no door is left.

## The attach loop and its waits

`loop` waits before each attempt for the longer of the jittered backoff and the time left on a host's rate-limit answer (`rateLimitedUntil`). Jitter is full jitter in `[d/2, d]`. A `Watch` that delivered at least one beat was healthy, so the next failure starts again at `BackoffMin`; failures with no beat keep doubling, even across successful `Attach` calls. Resetting on a successful `Attach` instead would let a host that accepts `Attach` and drops `Watch` be hammered.

## Token refresh

A token is refreshed at `tokenRefreshFraction` (75%) of its remaining life. The deadline is its own timer in `serveWatch`, so the refresh also happens while `Watch` is down.

- A failed refresh keeps `Watch` and the live token and retries on a doubling backoff. The first step is exactly `BackoffMin`; jittering it could halve it, and larger steps are still jittered so that peers that timed out together do not retry together.
- The one exception is `hostRenewalLost`: the host no longer holds this token, and `_` cannot open a session, so retrying can never succeed. The token is cleared and the next `Attach` uses a door. The host says this with `Unauthenticated` "session expired" or "handshake required"; an older child ran the roster check on `_` and answers "escrow is not open". So does any answer that the escrow is gone or settled (`isDeadDoorError`). Any other error (shutdown, rate limit, `Unavailable`, signature) keeps the token.
- `attachExpiry` accepts a remaining lifetime between `minTTL` and `maxAttachTTL`; zero means the server omitted it and `defaultAttachTTL` applies; anything else is a protocol error. `expires_at` is in unix seconds, and `minTTL` defaults to `minAttachTTL` (30 s), which keeps a host from driving `Attach` in a tight loop. With a smaller configured `MinTTL` the remainder can round down to 0, and `refreshDelay` floors it to `BackoffMin` without jitter.
- `liveSession` means a published token in state ready, ignoring local expiry, so a token that expired on the local clock is still renewed on the `_` path. A refresh sends the current token so the child does not count it against the anonymous `Attach` bucket.
- `DefaultAttachTimeout` bounds the whole refresh or first handshake, including a cold door lookup.

## Watch

`serveWatch` sorts the end of a stream two ways. A clean EOF, the host's "host shutting down", and the local stream-cap refusal (`errWatchStreamCap`) reopen `Watch` with the same token, on the same exponential backoff as `Attach`: the token is still good on the host. Everything else, including `session expired`, any other `Unauthenticated` and a dead HTTP/2 origin (`isRPCH2TransportMiss`), returns to the loop, which clears the token and attaches again. The next `Attach` probes HTTP/2 again and falls back if the origin still does not answer.

- The request context of `Watch` is not the connection context. `Close` cancels the connection context first, and if that cancelled the request too, `x/net` would return from `Body.Close` without waiting for the stream to be forgotten, and `CloseIdleConnections` would leave the HTTP/2 connection up until its idle timeout. With its own context, `Close` blocks until the stream is gone.
- The end of the stream has its own channel slot, apart from the beat channel. A queued beat must not push `session expired` out, or the reader would wait `WatchStale` on a token the host no longer serves. A beat received before the end still counts towards "this `Watch` was healthy".
- `WatchStale` (90 s, three 30 s heartbeats) bounds the wait between beats.
- The stream counts as in flight until its body is closed, not until `RoundTrip` returns.

## Close, release and retirement

`Close` is idempotent, stops the attach loop and waits for it. It closes idle HTTP/1.1 connections that this `PeerConn` owns and does not close the pooled HTTP/2 transport, which multiplexes every peer on one TCP connection.

When versiond retires a generation, the admin listener calls `ReleaseOutboundPeerConns`, after validation enqueue has stopped. It is process-wide and safe to call twice. It signals every `serveWatch` to return, cancels payload fetches that are still waiting on a peer, and closes every registered connection. Live tokens are not revoked; this process only stops using them.

- `outboundPeerReleased` stays set, so no new `PeerConn` can be started afterwards.
- `acquirePeerConn` checks the flag twice. The second check is under `peerConnMu`: the drain may have run while the connection was being built outside the lock, and inserting it would start an `Attach` on the retiring generation. The rejected object is closed without ever being started.
- `dropRetired` removes the connection from the registry before cancelling it, so the next `SelectTransport` cannot receive it.
- A payload fetch that needs the cancellation uses `WithPayloadFetchCancel`. The returned context is a child; the parent stays live, so a validation that already holds the payload can finish. A fetch that fails after `OutboundPeersReleased` failed on this process's closed connection and must not be counted against the executor.

## Which calls go over Connect

A method goes over Connect only when it is in the configured `EndpointSet` and in `attachRPCEndpoints`, the list of methods whose client code sends `X-Devshard-Session`. Add a name there only when the method really calls Connect. `SelectTransport` returns the HTTP client unchanged when no listed name needs a token, and when the host address is empty, because `@version` alone must never be shared between hosts.

`ResolveRPCEndpoints` replaces an empty set silently, and a partial set, `off` or a set with unknown names with a warning logged once per process, by every Connect method, so a retired Echo route is never the transport. `RPCEndpointsFromEnv` ignores `DEVSHARD_RPC_ENDPOINTS` for the same reason. `ParseRPCEndpoints` keeps unknown names so that a future name is not silently dropped.

`RPCClient.closeOnce` is a pointer so that `WithoutAdmission` can copy the struct without copying a `sync.Once`, which `go vet` refuses.

`VerifyTimeout` has to be implemented on `*RPCClient`: the promoted HTTP method would call `SendVerifyTimeout` on the HTTP receiver and skip Connect.

Connect applies `WithReadMaxBytes` per client, not per call. The client keeps separate stubs for the 16 KiB default, the 10 MiB dispute and query caps and one per payload bucket (32, 64, 256 and 512 MiB); `payloadClient` picks the smallest bucket that is at least `PayloadReadLimit(maxBytes)`. See [Transport streams](./transport-streams.md#size-caps) for the caps and what is checked after decoding.

## Clones with another signer

`RPCClient.cloneWithSigner` keeps the `PeerConn`, token and endpoint set and replaces the `HTTPClient` with a copy that has the new signer, no admission controller and the given timeout for queries and gossip. `signEnvelope` then signs with the new key, and the host rejects an address other than the one that attached (`PermissionDenied`, "envelope signer does not match handshake"). `RepairProbe` clones to the host's own signer, which works only because `SetPeerClients` stores host-signed clients. Do not `Attach` as the clone's signer: that would create a second `PeerConn`. A clone, like the copy `WithoutAdmission` returns, holds its escrow's door too and must be closed; a repair probe closes its clone when the probe ends.

## HTTP/2 upgrade

The probe and its fallback are described in [HTTP/2 on the same port](./grpc-transport-connection.md#http2-on-the-same-port-nginx-skipped-phase-6). The client rules below are the ones a change most easily breaks.

### Dial set

`PeerRPCDialSet` is `InferenceUrl` and, unless `DEVSHARD_RPC_H2_UPGRADE` is `0`, `false`, `no` or `off`, the same scheme and host with no path. It is never a child bind. SNI and certificate verification use the `InferenceUrl` hostname. On HTTPS the client offers only `PeerRPCALPN` (`gonka-rpc/1`), not `h2`, because browsers and JSON clients offer `h2` and must keep landing on nginx. A listener that negotiates anything else, or nothing (nginx, a certificate-only proxy, an older wrapping), must get no HTTP/2 preface (`rpch2RequireALPN`); that is the miss that sends the peer to HTTP/1.1.

`originSwitchTransport` must never use an `http.Transport` against the HTTP/2 origin, which would silently speak HTTP/1.1 on a multiplexed connection. `rpch2TLSConfig` clones the config and offers only `PeerRPCALPN`, because `x/net` would otherwise offer `h2` and `http/1.1`. Turning the switch off affects this `PeerConn` only: closing idle connections of the process-wide pool here would drop every other peer on the same origin. The probe timeout covers dial and TLS only.

Native gRPC (`connect.WithGRPC`) needs HTTP/2 framing end to end. Its clients are pinned to the HTTP/2 origin (`httpH2`) and never follow the switch to HTTP/1.1: a gRPC request selected just before the switch flips off fails on the dead connection instead of reaching nginx with gRPC framing. It is used only while `usingH2()` is true.

### What counts as a miss

A miss pins the origin, keyed by scheme, host and effective port (default ports, host case and IPv6 spellings share a key), to HTTP/1.1.

- Only specific wire evidence that the origin does not speak HTTP/2 gets the long pin, `DefaultRPCH2MissTTL` (30 min, ±10% jitter so unrelated hosts do not expire together).
- An ambiguous connection loss gets `DefaultRPCH2CloseBackoff` (30 s), doubling.
- Application refusals (including 429 and 503), cancellation, deadlines and failures common to both transports never change the protocol. A bare EOF on `Watch` is a clean end, not a miss (`isRPCH2TransportMiss`). On an HTTP/2 `Attach` probe, EOF is an ambiguous connection loss and gets the short backoff (`classifyRPCH2Miss`).
- An `Attach` deadline or cancel wins over a racing reset or `INTERNAL_ERROR`, so a slow refresh is not read as a miss.
- `hasRPCWireError` walks the whole error chain: a local Connect error can wrap another, and `IsWireError` only checks the first.
- "client conn is closed" is what an HTTP/1.1-only server produces when the shared connection dies while a body waits for flow control. It is classified as a miss with the short backoff; leaving it unclassified skipped the HTTP/1.1 retry.

A miss is logged at warn once per origin per miss TTL, later ones at debug; the check and the timestamp are one critical section.

### Probe lease and budgets

One goroutine per origin probes at a time. Others wait for the lease, for at most half of what is left of their deadline (`halfRemaining`), then use HTTP/1.1 without caching a miss; waiting the whole deadline would never reach HTTP/1.1. A result is dropped if a newer generation has decided since. The history survives expiry, is discarded when an HTTP/2 probe succeeds, and the map is bounded: eviction never takes an entry with an active lease.

A live session that fell back probes HTTP/2 again at refresh time, on a client pinned to the HTTP/2 origin. Other RPCs stay on HTTP/1.1 until that probe succeeds; only then is the shared switch flipped, and the same token then moves `Watch` to HTTP/2. The probe gets half of the refresh budget so that the HTTP/1.1 renewal still has time if the origin takes the whole deadline; a probe timeout is not a miss. Any response from HTTP/2, including 429 or 503, is authoritative and is not retried on HTTP/1.1, which would bypass admission or repeat work.

`H2ProbeTimeout` (3 s) bounds dial and TLS for the HTTP/2 origin; the `Attach` RPC itself keeps `DefaultAttachTimeout`.

### Connection health and limits

The HTTP/2 client is process-wide and keyed by origin and SNI, so closing or switching one peer never tears down another's connection. It pings a connection that has been quiet for `DefaultRPCH2ReadIdleTimeout` (15 s) and gives the ping `DefaultRPCH2PingTimeout` (5 s), well under `WatchStale`, so a half-open connection does not cost three missed heartbeats. Idle connections close after `DefaultRPCH2IdleConnTimeout` (120 s). versiond's child reverse proxy copies the three values as its `DefaultChildH2*` settings; change them together.

`DefaultRPCMaxConnsPerPeer` equals `DefaultRPCMaxStreams`, so concurrent chats do not queue behind the HTTP/1.1 pool and the advertised `max_streams`, which is `min(MaxStreams, MaxConns)`, is not clamped below the chat cap.
