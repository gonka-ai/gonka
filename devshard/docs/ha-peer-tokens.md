# Peer RPC tokens across v7 replicas

A peer can attach to one replica and send the next RPC to another. For v7 and
later, replicas sharing Postgres derive the token key from a random 32-byte
database secret, the host account address, the protocol version and the key
ID. Each replica keeps its own warm signing key. Sharing the token key gives
no replica the right to sign for another replica.

The local `dev` and E2E `testapp` builds use the same token rules as v7.
Each tag has its own token key. Without a configured account address the
host uses the signer address, so replicas with different warm keys must
provide their shared cold address.

Use the same cold host identity, protocol version and Postgres database on
each replica. Protect access to the database and backups as you would a token
signing key. Migration 22 adds the singleton table devshard_peer_rpc_secret.
The first startup creates the secret. Subsequent startups reuse it. Keep the
table during restores. A fresh database creates a different secret.

Existing signer-derived tokens will fail verification on upgraded Postgres
replicas. Coordinate the rollout and have peers attach again. A configured
but unavailable Postgres key prevents v7 peer RPC startup. SQLite-only hosts
and pre-v7 sessions still derive tokens from the signer. Session tokens do
not bind warm keys to slots or authorize work in a signed diff.
