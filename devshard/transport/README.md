# `transport` — how hosts and the gateway talk

This package is the peer protocol: the client the gateway and other hosts use to reach a devshard host, and the server side that authenticates a call and hands it to `host.Host`. The Connect admission layer is in [`rpcserver`](./rpcserver/README.md). The connection handshake, rate limit table and HTTP/2 upgrade are in [`docs/grpc-transport-connection.md`](../docs/grpc-transport-connection.md).

## Documents

Read the one that covers what you are about to change. Each rule is written once, and the code points at it with `See devshard/docs/<file>.md, "<Heading>"`.

| Document | What it specifies |
|---|---|
| [transport.md](../docs/transport.md) | Routes and clients, dialing, the admission controller, signatures, retries over HTTP and Connect, failure grading, serving peer requests, timeout and error-miss verification, height sync at the transport, rate limits, test and testenv hooks |
| [transport-streams.md](../docs/transport-streams.md) | The SSE reader, the chat wire body, chat over Connect, size caps, decoding within budget, diff pages, stored wires |
| [peer-connections.md](../docs/peer-connections.md) | `PeerConn`: identity and sharing, the doors, the attach loop, token refresh, `Watch`, release, the HTTP/2 upgrade |
| [rpc-admission.md](../docs/rpc-admission.md) | The Connect server in [`rpcserver`](./rpcserver/README.md) |
| [height-sync-session.md](../docs/height-sync-session.md) | The height-sync side of a gateway session |

## Files

| Files | Role |
|---|---|
| `client.go`, `client_heightsync.go`, `rpcclient.go`, `rpc_chat.go`, `hostpeer.go`, `lazy.go` | Client to a host over HTTP and Connect |
| `peerconn*.go`, `peer_rpc_adoption.go`, `rpc_h2_*.go` | The shared peer connection and its HTTP/2 upgrade |
| `server.go`, `server_peers.go`, `server_repair.go`, `server_heightsync.go` | Server side in front of `host.Host` |
| `auth.go`, `rpcauth.go` | Signing and verifying requests |
| `chat_frame_*.go`, `chat_gzip.go`, `compression.go` | Signed chat frames and compression |
| `payload_limits.go`, `request_size.go`, `json_items.go`, `tx_list.go`, `rpc_limits.go`, `rpc_codec.go` | Size caps and bounded decoding |
| `ratelimit.go`, `rpc_budget.go`, `rpc_bucket.go`, `rpc_weights.go`, `rpc_traffic.go`, `connection_tracker.go` | Rate limits, budgets and traffic statistics |
| `retry.go`, `httperror.go`, `refusal.go` | Retries, error grading and refused-timeout verification |
