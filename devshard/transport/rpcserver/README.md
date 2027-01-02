# `transport/rpcserver` — the Connect server side of peer RPC

This package serves the peer RPC services (`PeerAuth`, `Session`, `Gossip`, `Payload`) that a host child mounts under `/sessions/{id}/rpc/`. It owns admission: who may call, how much, and how long a call may hold a resource. The work behind each call belongs to `transport.Server` and the host.

The wire-level picture (routes, handshake, rate limit table, HTTP/2) is in [`docs/grpc-transport-connection.md`](../../docs/grpc-transport-connection.md); token layout and key derivation for several children are in [Peer RPC sessions under HA](../../docs/high-availability-architecture.md#peer-rpc-sessions-under-ha).

## Documents

[rpc-admission.md](../../docs/rpc-admission.md) specifies the order of the admission gates, `Attach` and session tokens, attach budgets, stream and chat limits, session binding, session errors, size limits and shutdown. Read it before changing anything that decides whether a call is admitted or how long it may hold a resource. The client half of the connection is in [peer-connections.md](../../docs/peer-connections.md).

## Files

| Files | Role |
|---|---|
| `mux.go`, `interceptor.go`, `context.go`, `envelope.go` | Mounting the services and running the admission gates |
| `auth.go`, `sessiontoken.go`, `attach_origin.go` | `Attach`, session tokens and the caller's origin |
| `channellimit.go`, `chatadmit.go`, `payload_limits.go` | Per-channel, chat and size limits |
| `session.go`, `gossip.go`, `payload.go` | Service handlers |
| `traffic.go` | Traffic accounting |
