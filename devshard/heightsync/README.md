# heightsync

Height sync lets the parties of one escrow (the user's sequencer and the hosts) agree on mainnet block height as a logical clock for the session log. This package owns the log-plane rules, the heartbeat turn model, the anchor cadence on the transport envelope, the signatures and wire helpers, and the height-sync metrics. Related pages: [schedule and parameter values](../docs/height-sync-params.md), [errors, marks and disputes](../docs/height-sync-errors-and-disputes.md), [tests](../docs/height-sync-tests.md).

## Reference height

Every height written into the log (inference legs, `MsgHeartbeat`, `MsgHeightAck`) is a reference height: it answers "what is the honest logical time of this nonce", never "what does this follower see". A producer stamps `max(own_tip, F(m))` or omits the stamp. A first-party oracle reading lives only in the `HeightSyncSection` on the envelope.

A stamp is present only when its block hash is non-empty, because proto3 cannot tell a missing height from zero. A leg without a hash is skipped by every check; reading absence as height 0 would make a present-then-absent start and confirm pair look like a regression.

A stamp is judged against the floor at the nonce that produced it, not the nonce it lands at, because a leg is queued into a later diff and pipelining guarantees the floor moves in between. The producing nonce needs no wire field: a confirm or finish carries `inference_id`, which is the nonce assigned when the inference was prepared; a start or heartbeat is sequencer-composed, so it is produced where it lands; an ack answers the heartbeat at `ref_nonce`, so its basis is `ref_nonce + 1`.

Host-signed stamps (ack, confirm, finish) and sequencer-composed stamps (heartbeat, start) have different weight. A user-signed stamp is a claim, not a proof of a round-trip: it never raises the floor, never advances the turn clock and never discharges a heartbeat.

A Finish is stamped with the reading of the response-leg envelope already attached to that hop, not with a later oracle tip, so the signed stamp matches the envelope across a block boundary.

## Floor

`F(m)` is the reference height the log had established at nonces strictly below `m`. It is the high-water mark of host-signed stamps and nothing else: any such stamp above the standing floor raises it, nothing lowers it, and user-signed stamps are ignored. A reorg leaves it where it was and producers carry it until the live branch passes it.

The floor has deliberately no cap on the size of a raise and no corroboration quorum. Implausible heights are instead marked at admission (L5a, `|H - local_aligned| > D`), and compose refuses a host stamp more than `HostRaiseRejectBlocks` above the polled tip ([values](../docs/height-sync-params.md)). A cap on the floor itself would break the case it was meant for: one participant stamping height 1 into a fresh escrow would pin the floor so that no honest host at the real tip could ever move it.

The floor is a function of the applied log alone (no clock, no oracle, no admission decision), so every verifier computes the same floor and the same L0 verdicts. Claims within one diff are ordered by signer so that a tie is always attributed to the same one. Each point remembers its author, which is what keeps blame with the originator of a bad height rather than with the honest parties that carried it. The sequencer signs as a reserved id above every slot id.

Each point also carries the header time of the stamp that first set it. The first non-zero time wins: a later stamp for the same height and hash fills a zero, and one with a different time is logged as a mismatch without rewriting the point.

The index keeps a bounded window of `DefaultFloorWindow` (4096) raises. One entry is added per raise, not per nonce, so at one block per second this covers more than an hour of continuous advance. When the floor at some nonce has been pruned the check is skipped, because substituting a higher floor would reject honest stamps. `Clone` shares the stored hash slices, so a stored hash is never rewritten in place.

Money moves only on a height that has settled: the seal and drain clocks read the newest point at least `SealDrainFloorLagBlocks` (4, twice `D`) below the current floor. The latest floor is a single host stamp, so the lag leaves time for a mismatch to be marked.

The floor is derived state. It is stored in the state snapshot but not hashed into the state root, and retention settings are not stored. A restored blob is validated (nonces and heights in order) before it is trusted, because the search would otherwise answer with a height the log never established and nothing downstream would notice. An absent blob means replay from the journal; an invalid one must be discarded.

## Log-plane checks

Every diff is checked against L0 to L7. L0, L0b, L1, L3 and L7 are pure functions of the log, and L2 also reads slot keys, warm keys and the authorization callback; L0 to L3 can reject the whole diff without consuming the nonce. L4 and L5a need the envelope section and only mark. L6 needs the verifier's own follower and stays pending until the block is available.

| Check | Rule | On failure |
| --- | --- | --- |
| L0 | A stamp is not below the floor at its producing nonce. A sequencer stamp is also not above it. | Below: invalid (`height_regression`). Sequencer above: mark, logged at error level |
| L0b | A confirm is not above its finish. Both are signed by the executor; start is not compared with either, because a lagging executor behind the user's carried height is honest. | invalid |
| L1 | Framing and size bounds on heartbeats and acks (block hash at most 32 bytes, peer-seen bitmap of exactly `ceil(slots/8)` bytes) | invalid (`bad_framing`) |
| L2 | The ack signature recovers to an identity of the slot | invalid (`ack_sig_invalid`) |
| L3 | `ref_nonce` names a heartbeat in this diff or already folded | invalid (`ack_causality`) |
| L4 | The logged height agrees with the envelope of the same exchange | mark |
| L5a | The section is within the live band of the verifier's tip | mark |
| L6 | The logged height and hash match the verifier's follower | deferred mark |
| L7 | A sync-vector entry claiming ACKED names an ack that is in the log | mark |

L2 accepts the same identity set that confirm, finish, vote, repair and settlement use: the cold slot key, the warm key bound to the slot, a warm key bound to another slot of the same validator, or one approved by the authz check that finishes use. Hosts sign with the warm key after cutover, and a heartbeat ack can name a slot that has never executed, so its binding may not exist yet. The warm-key check must not write bindings: a dropped trial transaction must not bind a key. `VerifyAck` accepts only the slot key itself, so a check that must also accept those other keys calls `VerifyAckAllowed`. The signature covers the domain `heightsync.ack.v1` and every field except `host_sig`, `observed_time_ms` included.

L3 has no turn-number rule. A turn is named by the nonce its heartbeat span starts at, which the log assigns, so no sequencer-chosen counter exists that could jump far ahead and prune the retained turns.

The upper bound of L0 applies to the sequencer only. The user holds no protocol oracle, so its only truthful stamp is a floor some host already established. Exceeding it is a mark rather than a rejection so that a stale replica with a lower floor cannot stall an escrow; the claim is inert because it never enters the floor.

L4 applies one producer rule to both legs: with a floor view, a request-leg heartbeat and a response-leg ack must each equal `max(anchor, F(m))`, where `m` is the producing nonce (the landing nonce for a heartbeat, `ref_nonce + 1` for an ack). A caller without a floor view checks only `height >= anchor`. A carry-forward request section relays a peer's tip, so nothing first-party is left to bind a heartbeat against.

L6 attributes what it finds. A pair identical to the floor at the producing nonce is the floor being echoed, and the mark names the signer that established it.

A diff is evaluated many times (the compose trial loop, replay, catch-up, a rolled-back apply), so the checks themselves never count metrics. A rejection is counted where the verdict is acted on, and a mark where it enters a mark log.

Envelope admission failures belong to the transport plane. `INVALID(strong_required)` is a local decision to refuse an exchange and has no log-plane counterpart.

## Stamp time

A stamp carries `observed_time_ms`. When the local header map already holds the same height and hash with a positive time, that time is used, and a different candidate is rejected with `ErrStampTimeMismatch`. A map miss, a different hash or no time never blocks, waits or fetches. A confirm time earlier than the recorded start time is rejected with `ErrConfirmTimeBeforeStart`, on apply as well as when composing or checking evidence, because the bound depends only on the record.

A host-signed raise whose carried time jumps more than `StampTimeRaiseDelta` (45s) past the floor's time is logged. `StampFutureSkew` (30s) bounds how far a stamp may be ahead of the composing gateway's or a challenge verifier's wall clock; apply reads no wall clock, so that every replica reaches the same result.

When composing, a host stamp that would raise the floor to more than `D` above the polled tip is logged as needing strong proof, and above `HostRaiseRejectBlocks` it is refused. Separately, the sequencer drops host-signed stamps that would raise the floor without matching the response-leg envelope of that hop. An ack for a slot the responding host does not own is left alone, because dropping it would stall a turn on gossiped mempool copies. A Finish is inside the proposer signature and cannot be rewritten, so an unbacked raise is omitted whole.

## Marks

A mark is append-only evidence: kind, slot, turn start, nonce, and the blob and signature that a later verifier cannot recompute. A marked leg that repeats the floor also names the originator of the pair. Marks never invalidate a diff. A request-leg L4 mark stores `sha256(escrow_id || body || timestamp)`, which is exactly what the transport signature covers, so it verifies offline after the admission window has passed; a response-leg mark stores the origin blob and signature.

Both mark logs are rings of 1024 entries that drop the oldest, blobs over 256 bytes are hashed, and one diff returns at most 1024 marks. An attacker-chosen body therefore cannot grow memory. Most marks (L5a, L6) fire on honest lag and are logged at debug level; a mark naming authored misbehaviour is logged at error level.

## Anchors and cadence

An anchor is a `height-anchor-v1` section with a height and hash. With `K` the turn spacing and `S` the slot count, a nonce is in a sync turn when it is at most `S`, when it is at least `K` and `n % K < S`, or when an escrow-forced window covers it. `K` must be at least `S`, so turns never overlap; zero values take the defaults. A forced turn that ends strictly inside a periodic window swallows the rest of that window.

Outside sync turns a courier with a recipient and a propagator may lazily emit an anchor for a peer that has not yet been sent the current height. Everything else is omitted. A forced window or forced anchor makes an unavailable oracle an error; otherwise the section is left out, and counted as an oracle miss unless there is no oracle source at all.

When the oracle is quiet but a header was received earlier, the cached tip is still sent with `TipStaleAfterMs`, which is advisory and not signed. The response leg is signed by the originating host; a courier carrying it forward keeps the originator fields and does not overwrite them.

The user-side gateway reads heights only from its peer-tip cache and never from a local oracle. Hosts use their own follower.

## Origin signatures and freshness

The origin signature covers a domain string and the canonical protobuf of the section fields, without the signature itself. The originator id and time let a receiver judge a carried section: one whose originator time (or, when that is unset, section timestamp) is missing or older than the freshness budget is rejected as `stale_origin` and kept as dispute evidence. Without that rule a carrier could replay a cached pair forever. The budget `DefaultOriginatorFreshness` is longer than the time a producer takes to give up, so that a height claim does not expire first; the value and its derivation are in [height-sync parameters](../docs/height-sync-params.md).

A receiver classifies an accepted inbound anchor as oracle-backed, peer-ahead or peer-aligned by comparing it with its own oracle. A sync-turn request without an anchor is recorded as audit evidence and still served. Audit attestations are kept in bounded rings per peer.

## Turns and heartbeat

The heartbeat answers one question: has a full turnover landed within `Interval`? A turnover is `Q = ceil(2/3 * slots)` distinct host-signed height claims, from heartbeat acks or from executor stamps on ordinary traffic, so a busy session emits no heartbeats. A user-signed stamp never counts. Everything the producer schedules is wall clock and local; none of it reaches the log. A producer with no height sends no heartbeat, except the single bootstrap span sent while the floor is empty.

A turn is a span of `slots` consecutive heartbeat nonces, one per slot (`executor(n) = n mod slots`). The nonce chain has no gaps, so a span's heartbeats land as a prefix from the span start. The producer stops waiting for a turn after `TurnTimeout`, or as soon as the log has already decided it. It sleeps until the real next deadline instead of ticking at `Interval`, which would open a turn only on every other tick. `SettleTurn` releases the producer from an open turn without counting a turnover, so only `Q` claims restart the `Interval` budget.

Verifiers fold heartbeats and acks into turn records that are a pure function of the log. Completion means `Q` slots answered within the ack window and certifies only reachability, never a height: all of the acks may carry one originator's claim lifted from the floor. An ack counts whatever its sync state says, so a host with a dead follower can still complete turns. A settled turn does not change: a late ack neither un-degrades nor un-completes it.

The ack window starts at the height the heartbeat asked about (only a height with a hash counts) and is `D_ack` blocks wide. Lateness is judged from the host's own stamp, the one timestamp in the log the sequencer cannot forge. The turn clock is advanced by host-signed stamps only, never by user stamps or a live oracle read, so one sequencer stamp cannot close every open window.

No wire field names a turn: field 1 stays reserved on `MsgHeartbeat` and `MsgHeightAck` so that a sequencer-chosen id cannot return.

The newest `DefaultTurnRetain` (64) turns are kept, counted as turns rather than by subtracting nonces. The map from heartbeat nonce to turn is kept separately, because L3 needs it. The chat gate counts participants with an applied ack that carries a block inside the retained turns.

Each heartbeat carries the sequencer's sync vector for the previous turn, and each ack reports the host's sync state. A host with a header is synced even when the heartbeat carried no stamp. `CATCHING_UP` is only reported.

## Configuration

`HeartbeatConfig` splits by who needs a "now": scheduling knobs (`Interval`, `TurnTimeout`, `IdleTimeout`) are wall clock, evaluation knobs (`AckDeadlineBlocks`, `DeltaBlocks`, `BlockTime`) are blocks. Values, derivations and validation constraints are in [height-sync parameters](../docs/height-sync-params.md).

A runtime snapshot may overlay only the scheduling knobs, zero meaning "keep the default". Evaluation knobs stay compiled because they feed turn records and L0, and two hosts on different snapshots must not compute different verdicts for one log. An overlay that fails validation is clamped to the compiled defaults and counted (`OverlayClampCount`, `LastOverlayClampReason`).

Hosts that disagree on `D_ack`, originator freshness or lease identity must not serve one escrow together. `FleetCompat` is the token that captures this; `devshardd --print-fleet-compat` prints it and `versiond` refuses a blue/green overlap when the two binaries differ.

## Close-ready

Close-ready is a level-triggered arming decision: a host that has seen at least one contact from the user and then none for longer than `IdleTimeout` arms. It measures its own wall clock, because a host that hears nothing cannot see blocks advance either. Any user-signed traffic disarms it. A missing ack is never a reason, and arming emits no vote, round or transaction; finalization consumes the evidence (silence measured, armed intervals, degraded turns). Degraded turns are context, not fraud. The values are this host's own account and other hosts cannot recompute them.

## Repair

When a turn's ack window has closed with missing slots, a host probes those slots directly. The trigger uses log-derived height, never a live oracle tip, and covers every retained turn, not only the latest. Each probe is signed in both directions under `heightsync.repair.v1`; this is the one place where a request is signed, since no courier user is on the path. The responder never answers `UNREACHABLE`: the requester records that on timeout or an unverifiable reply.

The prober sends at most one probe per turn and slot and at most `slots` per interval window (configurable), staggers them by `((own_slot - slot) mod slots) * δ_probe`, backs off exponentially on unreachable slots, stops when close-ready has armed, and rechecks the log after the stagger so that an ack that landed costs no unicast. The responder answers once per turn and requester per window, replays the stored signed answer on retry, and does not assign blame. Callers reject unknown turns before spending the budget, so invented turn ids never reach the oracle.

## Anchor tally

The tally buckets host-signed height claims by the height they stamp. A bucket is provisional until the observed tip passes it by `D_ack`; only the gateway's tip advances that watermark, never a host's claim. Claims behind it count as late and claims more than `D_ack` ahead of the tip count as future. Before the first tip there is nothing to refuse a claim against, so open buckets are capped at four times the debug ring (32). A large tip jump does bounded work under the session lock: the skipped heights are counted as having no claim without a histogram sample each. Counting starts when the first tip arrives: at the lowest height already claimed, so that claim is counted, or otherwise at the tip minus `D_ack`.

## Metrics and logs

Anchor counters and log-plane instruments are both registered by `devshardd` only. The gateway must not register the log-plane instruments, which would publish permanently zero host series. Registration is idempotent. Names and log keys are a contract with dashboards and log parsers, so renaming one breaks them. `heightsync: decide` and `heightsync: cadence` debug lines explain each anchor and heartbeat decision; skipped and discharged cadence events are sampled once per interval in the ring and the log while the totals count every occurrence.
