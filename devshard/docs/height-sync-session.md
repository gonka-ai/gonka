# Height sync in the user session

How the gateway session drives height sync: heartbeats, the floor, the first-chat gate and the height seed. The protocol rules are in [the proposal](./proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md), the scheduling knobs in [height-sync parameters](./height-sync-params.md), and the courier cache in [`transport`](../transport/README.md#height-sync-at-the-transport).

## The sequencer is not a height source

A height the user writes into a diff is exactly the floor `F(nonce)` or is absent. The gateway's own courier tip is a set of peer claims it did not read from a chain, so writing it into the log would let the user choose the logical time. It goes on the request-leg envelope, where the receiving host judges it against its own follower. Before the first host stamp `F` does not exist and a heartbeat carries no height. The first host-signed stamp seeds `F`, and a sequencer heartbeat may only copy it, so host-signed raises (confirm, finish, ack) are drained onto their own nonces before a span snapshots the floor. Turn state is a function of the log: the floor stamps the span, and the live tip must not advance the tracker.

## Heartbeat turns

`MaybeHeartbeat` opens a turn when due, or flushes the ack-carrying diffs of an open one. It addresses every slot concurrently, so a slow or dead host does not hold the rest, and an already persisted prefix goes out even if a later heartbeat fails. It is a no-op once the session leaves `Active`. A turn is named by the nonce its first heartbeat lands at, so there is no counter to keep in step with the log. Every slot acks at most once per turn, which bounds the flush to one guaranteed round plus one per slot.

`StartHeartbeatLoop` waits for router catalog admission, then runs at each deadline: the last turnover plus `Interval`, or, while a turn is open, the sooner of its `TurnTimeout` and one `Interval` from now (a free-running ticker would open a whole interval late). A turnover pokes the loop to re-arm. A deadline already past when a tick starts, and unchanged by it, is polled once per interval so the loop cannot spin. It never calls the seed RPC. With the cadence disabled no heartbeat goroutine starts, but the opening span below still does. A host that keeps failing is skipped for a growing backoff (one interval doubling to eight), cleared when it answers. Each send is bounded well under the interval. Completed turnovers are counted.

The operator sees heartbeat state through `CachedHeightSyncView` without the sequencer lock. Publishing is throttled (100 ms) with one trailing timer, so the last update of a burst is not lost, and `seq` is monotonic so an older snapshot cannot replace a newer one. A tip is fresh only if admissible and carrying the host's own observation time, so a host omitting the time cannot look age 0. A `SlotId` is host-chosen and anything outside the roster is refused to keep maps and metric labels bounded.

## The opening span

While `F` is empty the session sends one unstamped heartbeat per slot, without the poll tip, after catalog admission, whether or not the cadence is on. It carries heartbeats and any pending height acks: queued confirms and finishes are parked and restored at their original positions. It needs no force turn, because nonces 1 to the slot count already form a sync window in which every host anchors its response, and a force turn would require a request anchor before any reply filled the peer-tip cache. Until a host ack raises `F`, it resends the unacked heartbeats of the open turn on their original nonces once per interval (an unstamped turn never closes by deadline); after `F` is set the ordinary cadence owns the floor. Concurrent flushes share one flag so that one with nothing to send cannot clear another's park.

## The floor chat gate

The first inference of a session waits for a usable floor. `floorChatReady` means: `F` is non-empty at the next nonce, the header map has a positive time for that pair, and that time is within two cadence intervals of the gateway clock. The next span goes out one interval after the last turnover, and `time(F)` is already behind that turnover by the ack round trip, so a window of one interval would be stale exactly when the replacement is sent. Two intervals cover the cycle. Bootstrap additionally requires at least half of the participants (distinct validator addresses, each counted once, over any of its slots) to have an applied ack with a block. That roster bar applies only before the gate first opens; after that a fresh floor keeps it open and a stale one stays pending while one refresh span is sent. A chat that finds a span sent within the last interval sends none, and a fresh floor or a floor with a missing map time sends nothing. Once the first `MsgStartInference` commits, the gate is no longer consulted.

`WaitFloorChat` blocks until the gate opens, the 30 s bootstrap budget (`heightSeedGate`) expires, or the context ends. The budget is a cutoff only while the gate has never opened. Before catalog admission starts the clock, a caller whose context has no deadline waits 2 s (`WaitHeightSeedChatBudget`), and the error is `catalog_pending`. `WaitFloorWarmup` keeps waiting past a missed cutoff, since a later ack can still open the gate. The snapshot is published after each commit and recovery, a stored header time wakes waiters, and readers check admission and header time live, so `HeightSeedStatus` and waiters never take the sequencer lock. Errors are typed (`HeightSeedError`); the gateway maps the code to `X-Devshard-Error` and 503.

`WaitFloorWarmup` subscribes to the gate watch before it rechecks the gate, so a change between the two is not missed.

## The height seed RPC

Separate from the floor gate. `SeedHeightSync` asks the roster for an anchor (`POST /sessions/:id/height-sync`) and succeeds when at least half of the unique targets return one. In-process clients have no seed RPC. With `WithRequireHeightSeed` it joins the session's seed loop, which retries forever after catalog admission (a missed state is not terminal); otherwise it runs in the caller until quorum, an unreachable quorum or cancellation, and a miss degrades to an unstamped first nonce unless the gate refuses chat. The sweep that reaches hosts quorum did not need runs in the background and `Close` waits for it. `HeightSeedStatus` reports the floor gate, which the gateway's scheduler reads.

## Wiring

`WithHeightSyncCadence` records `K` and optional scheduler slots, but `MsgForceHeightSyncTurn.slots_num` always equals the group size: the state machine rejects any other value, so courier scheduler defaults must not override it. `WithHeartbeatConfig` and `WithHeartbeatClock` override the scheduling and the wall clock, which is never written into a diff. `WithObservedHeight` injects the height source; production uses the HTTP clients' observed tips. A session with neither cadence nor an injected peer-tip cache is unwired and publishes no operator view.

An operator snapshot (`SnapshotHeightSync`) only reads the anchor tally; sealing follows the gateway tip as responses are processed. The publish mutex (`heightSyncPublishMu`) is never taken while holding `s.mu`.
