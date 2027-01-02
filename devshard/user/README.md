# `user` — the escrow session on the gateway side

A `Session` is the single sequencer of one escrow: it composes diffs, applies them to its own state machine, sends them to hosts, collects signatures, votes timeouts and settles. The gateway is the only writer of an escrow's nonces (this is the high-availability assumption: one instance sequences an escrow at a time), so a session never races another writer.


## Documents

Read the one that covers what you are about to change. Each rule is written once, and the code points at it with `See devshard/docs/<file>.md, "<Heading>"`.

| Document | What it specifies |
|---|---|
| [user-session.md](../docs/user-session.md) | Opening a session, locks and published state, composing and persisting diffs, responses, pending transactions, signatures and finalize, quiet settle, admission-free paths, diagnostics |
| [user-catch-up-and-recovery.md](../docs/user-catch-up-and-recovery.md) | Catch-up, retention of diffs, snapshots, recovery, unrecoverable state |
| [user-timeouts.md](../docs/user-timeouts.md) | Waiting and voting, deadlines, collecting votes, the verifier queue, failure classes, the timeout sink |
| [height-sync-session.md](../docs/height-sync-session.md) | Heartbeats, the floor chat gate, the height seed |

## Files

| Files | Role |
|---|---|
| `session.go`, `httpsession.go`, `lazy_host_client.go`, `served_binding.go`, `completion.go` | The sequencer, how it is opened and how it talks to hosts |
| `host_tx_bounds.go`, `signature_writer.go` | What a host may queue, and writing signatures |
| `catch_up_send.go`, `catch_up_refusal.go`, `lagging_host_sync.go` | Catch-up for hosts that are behind |
| `recover.go` | Snapshots and recovery |
| `timeout_clock.go`, `timeout_effect.go`, `timeout_sink.go`, `verifier_queue.go`, `vote_error_class.go` | Timeout deadlines and votes |
| `heartbeat.go`, `heightsync_seed.go`, `heightsync_obs.go` | Height sync |
