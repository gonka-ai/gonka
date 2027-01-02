# server

The HTTP surface of a devshard host: the session routes, the Connect mount for peer RPC, payload serving and the cleartext HTTP/2 listener.

## Session resolution and binding

HTTP routes and peer RPC calls differ in whether they may create (bind) a session:

- Observability reads (diffs, mempool, signatures) resolve existing sessions only and never bind a protocol version.
- Owner chat and height-sync seeding authenticate the escrow owner and may bind a new session.
- Challenge-receipt authenticates the creator or a slot member and the two timeout-verification calls only the creator; all three may bind when the request carries a gateway-signed start proof.
- Gossip and repair never create a session.

## Retired peer routes

The HTTP session routes that peers used before the Connect transport stay mounted and answer 410 "HTTP session retired", so an old peer gets a clear answer and not a bare 404. The answer is given before drain, the shared-storage guard and the canonical identifier check, which would otherwise give an old peer a retryable 503 or a 400. No public HTTP route serves the applied tip: it is read with the peer RPC `GetState`, which requires a peer session.

## Peer RPC mount

Connect handlers are mounted under the session path. Echo middleware that consumes request bodies is skipped there, because Connect negotiates its own compression and enforces its read limit while inflating. Requests whose path arrived percent-encoded are refused by the same rule versiond uses, since routing on the decoded path would serve a handler for an encoded spelling of its name. The procedure path is taken from the last occurrence of the session RPC segment, so a decoy earlier in the URL is ignored. The host RPC escrow identifier used for watch and live renewals is not a real escrow, and the JSON session routes keep rejecting it.

Request authentication signs the body and not its transfer encoding, so decompression happens before authentication.

## Cleartext HTTP/2

The child listener serves HTTP/1.1 and prior-knowledge HTTP/2 through the standard server, so shutdown sends GOAWAY and waits for handlers; a hijacking h2c handler would return while streams were still running. The concurrent stream limit applies per TCP connection. versiond multiplexes the whole child over one transport, so it is a cap on that connection and not the per-peer limit, and it must stay in step with the versiond and HAProxy stream limits.
