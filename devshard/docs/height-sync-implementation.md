# Height sync — implementation constraints

This document records the rules in `devshard/heightsync` that a change can break without any type error. It covers stamps and the floor, envelope anchors, the turn and heartbeat model, close-ready, repair, the anchor tally and metrics.

Related documents own their own subjects and are not repeated here: [the protocol proposal](./proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md) owns the wire rules, [errors, marks and disputes](./height-sync-errors-and-disputes.md) owns checks L0 to L7 and their verdicts, [parameters](./height-sync-params.md) owns values and derivations, and [tests](./height-sync-tests.md) is the scenario catalogue.

## Stamps and the floor

### Stamp presence is the block hash

A height written into the log counts as a stamp only when its block hash is non-empty, because proto3 cannot tell a missing height from zero. `StampPresent` is the single test, and L0, L0b, the floor and the turn window all skip a leg without a hash.

Keep: never read a hashless height as zero or as a real height. Reading absence as zero turns a present-then-absent start and confirm pair into a height regression on every verifier, and admitting a hashless height into `HReq` would pin a turn's deadline low and mark every honest ack late.

Tests: `TestStampPresent_EmptyHashIsAbsent`, `TestStampPresent_PresentThenAbsentIsNotRegression`, `TestTurnTracker_HashlessHeartbeatDoesNotPinTheWindow`.

### A stamp is judged at the nonce that produced it

A producer stamps `max(own_tip, F(m))` or omits the stamp, and `m` is the nonce whose handling produced it, not the nonce the leg lands at. A leg is queued into a later diff, so the floor has usually moved by then. `RefProducingNonce` derives `m` without a wire field: a confirm or finish carries `inference_id`, which is the nonce assigned when the inference was prepared; a start or heartbeat is sequencer-composed, so it is produced where it lands; an ack answers the heartbeat at `ref_nonce`, so its basis is `ref_nonce + 1`, which includes that heartbeat's own stamp.

Keep: a new message type that carries a height needs a case in `RefProducingNonce`, and the answer must be one past the highest nonce its producer had certainly applied. Judging against the landing floor fails honest acks and confirms whenever the pipeline is busy.

Tests: `TestRefStamp_CoversEveryDiffResidentHeight`.

### Host stamps raise the floor, sequencer stamps never do

`F(m)` is the highest host-signed stamp at nonces below `m`. Acks, confirms and finishes raise it; `MsgHeartbeat` and `MsgStartInference` are signed by the user, carry the reserved signer `SequencerSigner` (the maximum `uint32`, which no dense slot id reaches) and are skipped by `Observe`. Nothing lowers the floor: after a reorg producers keep carrying it until the live branch passes it.

The same split applies to the turn clock and the heartbeat. `LogResidentHeight` and `HostSignedStamp` read host stamps only, so one user stamp cannot close every open ack window, and `Heartbeat.NoteClaim` must never receive a user-signed stamp because it proves no round-trip. `ExecutorStamp` excludes `MsgStartInference` for the same reason.

Keep: any new height source must be classified as host-signed or sequencer-composed in `SequencerComposed`, `HostSignedStamp` and the claim builder that feeds `Observe`.

Tests: `TestFloorIndex_SequencerStampsNeverRaise`, `TestLogResidentHeight_IgnoresUserStamps`, `TestTurnTracker_UserStampDoesNotDegradeOpenTurn`.

### Where a raise is judged

Implausible heights are handled where they enter, not in the fold: L5a marks a section with `|H - local_aligned| > D`, and compose refuses a host stamp more than `HostRaiseRejectBlocks` above the polled tip.

Keep: do not bound the raise inside `FloorIndex`. With a bound, one participant stamping height 1 into a fresh escrow pins the floor at 1: every honest host at the real tip is then too far above it to move it, and nothing lowers it. `QuorumForRoster` belongs to turn completion and the heartbeat.

Tests: `TestFloorIndex_PoisonedLowFloorRecovers`, `TestFloorIndex_BootstrapSeedsFromTheFirstHostStamp`.

### Folding one diff into the floor

`Observe` skips claims with height zero or no hash, sorts the rest by signer and then height so that two claims tying at one height are always attributed to the same signer, and appends at most one entry per diff. Each entry keeps its author, which is what lets L6 blame the originator of a bad height instead of the honest parties that carried it. A carry equals the standing floor, so it adds no entry and does not change the author.

`appendEntry` replaces the last entry when the nonce is not higher than it. This is a second observation of the same nonce; appending it would break the ascending nonce order that `AsOf`, `PointBehind` and `PointAtHeight` binary-search. It also copies the hash, and nothing rewrites a stored hash in place, so `Clone` can share the slices with the trial-apply copy.

Keep: entries stay ascending in nonce and in height, and a stored hash stays immutable. The recorded time mismatches are output of the last `Observe` only: read them with `DrainTimeMismatches` before the next call; `Clone` does not copy them.

Tests: `TestFloorIndex_CarryOfTheFloorAddsNoEntry`.

### A pruned floor is unknown, not higher

The index keeps `DefaultFloorWindow` (4096) raises, one entry per raise rather than per nonce, which at one block per second is more than an hour of continuous advance. For a nonce at or before a dropped entry `AsOf` returns `known = false`, and callers must skip the check.

Keep: never substitute the oldest retained floor. It is higher than what the producer could have known and rejects honest stamps.

Tests: `TestFloorIndex_PrunedRangeIsUnknownNotHigher`.

### Seal and drain read a floor that has settled

The latest floor is one host stamp, so the seal and drain clocks call `PointBehind` with `SealDrainFloorLagBlocks` (4, twice `D`) and read the newest point at least that far below the current floor. `behind = false` means the log has not yet moved far enough past any retained point, so there is no settlement clock yet; `known = false` means that point may have been pruned. The returned `TimeMs` is the older point's.

Keep: money moves only on a height that already has this many later floor blocks. Do not fall back to the latest point when `behind` is false.

### Floor time is first non-zero wins

Each point carries the header time of the stamp that first set it. A later host stamp for the same height and hash fills a zero time; one with a different non-zero time is reported as a `FloorTimeMismatch` and does not rewrite the point. Callers warn and do not roll back.

### A restored floor is validated before use

The floor is derived state: it travels in the state snapshot envelope, is not hashed into the state root, and retention settings are not stored. `FloorIndexFromProto` distinguishes three inputs: a nil proto means an older snapshot omitted the floor and the caller must replay the journal; an empty proto is a valid empty fold; a blob whose nonces or heights are out of order returns `ErrFloorBlobInvalid` and must be discarded.

Keep: a present blob is authoritative on restore, so this function is the only place that can reject one. `AsOf` binary-searches the entries and reads the last as a running maximum, so an unordered blob would answer with a height the log never established, and only on the restoring replica.

Tests: `TestFloorIndexFromProtoRejectsUnfoldableBlobs`, `TestFloorIndexProtoLongFoldRoundTrip`.

## Composing stamps

### A host raise must match the response envelope of its hop

`FilterHostRaises` drops a host-signed stamp that would raise the floor without matching the response-leg envelope of the same hop. The envelope speaks only for the responding host on this hop, so do not extend the filter to a carry at or below the floor, to a sequencer-composed tx or to gossiped mempool copies from other slots: dropping those would stall a turn.

A Finish stamp is inside `proposer_sig`, so an unbacked raise cannot be rewritten and the whole tx is omitted. The executor avoids that by stamping the response-leg envelope it has already attached (`FinishObserved`), not a later oracle tip, so the two still match across a block boundary.

Tests: `TestFilterHostRaises_MismatchedEnvelopeOmitsRaise`, `TestFinishObserved_EnvelopeWinsOverLaterTip`.

### Stamp time never blocks or fetches

`ResolveObservedTimeMs` reads the local header map through `StoredStampTime`, which must not fetch or wait. A hit with the same height, hash and a positive time wins, and a different non-zero candidate is rejected with `ErrStampTimeMismatch`. A miss, another hash or no time returns the candidate unchanged, possibly zero.

Apply reads no wall clock, so that every replica reaches the same result. `StampFutureSkew` (30s) applies only while composing and when a stamp is offered as challenge evidence; a host-signed raise whose time jumps more than `StampTimeRaiseDelta` (45s) past the floor's is logged. A confirm time earlier than the recorded start time is rejected with `ErrConfirmTimeBeforeStart` on apply too, because that bound depends only on the record.

Tests: `TestResolveObservedTimeMs_MapHitDisagreeRejects`, `TestResolveObservedTimeMs_HashMismatchTreatedAsMiss`.

## Anchors, cadence and freshness

### Sync-turn windows

An anchor is a `height-anchor-v1` section with a height and hash. With `K` the turn spacing (default 10) and `S` the window width (default 1), nonce `n` is in a sync turn when `1 <= n <= S`, when `n >= K` and `n % K < S`, or when an escrow-forced window covers it. `NewAnchorScheduler` rejects `K < S` with `ErrInvalidConfig`, because overlapping windows make the cadence ambiguous. A forced turn that ends strictly inside a periodic window swallows the rest of that window (`ComputeCadenceSwallow`).

`NonceInSyncTurn` on the receiver must agree with `AnchorScheduler.Decide` on the sender: change one and the other together.

Tests: `TestComputeCadenceSwallow_ScenarioC`, `TestComputeCadenceSwallow_ScenarioD_NoSwallow`.

### Omission, oracle miss and error

Outside sync turns a courier with a `Recipient` and a `LazyPropagator` may emit an anchor for a peer that has not been sent the current height; host emitters set neither, so they never emit lazily. When an anchor was due and the oracle gave no header, `Decide` returns `oracleMiss = true` and omits the section; a forced window or `ForceAnchor` returns the error instead. `ForceAnchor` exists for tests and hosts without a force-turn transaction.

When the feed is quiet but a header was received earlier, the cached tip is still sent with `TipStaleAfterMs`, which is advisory only.

### The gateway reads heights from peers only

The user-side gateway builds its scheduler on the peer-tip cache (`PeerTipOracleSource`), never on a local follower; hosts use `NewAnchorSchedulerFromOracle`. `SourceKind` reports which one a scheduler has, and tests assert the gateway's.

Test: `TestAnchorScheduler_SourceKind`.

### Originator fields survive carry-forward

`OriginatorSenderID` and `OriginatorTimestampMs` name the first observer of a (height, hash) pair and when it built the anchor. A courier re-emitting a cached section leaves `DecideHints.OriginatorSenderID` empty so that they are copied from the cache rather than overwritten with its own. The response leg is signed by the originating host over the `heightsync.origin.v1` domain.

Tests: `TestDecide_PeerTipOracleSource_WarmCachePreservesOriginator`.

### A carried anchor expires

A section with an originator id or originator time is a carry-forward. `ClassifyInboundRequestAnchor` rejects it as `stale_origin`, and keeps it as `dispute_carrier` evidence, when the time it carries is missing or older than the freshness budget (`DefaultOriginatorFreshness`, 120s). First-party anchors are not gated. Without the gate a carrier could replay one cached pair forever. The budget is longer than a producer's patience so a claim does not expire before the producer gives up; see [parameters](./height-sync-params.md).

### Receiver classification and audit

An accepted inbound anchor is classified against the receiver's own tip as peer-ahead (`TrustUntrustedPeer`) or peer-aligned (`TrustPeerAligned`). A request inside a forced sync turn that arrives without a valid anchor is recorded as `force_request_anchor_missing` audit evidence, with zero height and no hash.

Keep: hosts still serve such a request normally. Audit attestations live in bounded per-peer rings.

## Turns and heartbeat

### What counts as a turnover

The heartbeat asks whether a full turnover landed within `Interval`. A turnover is `Q = ceil(2/3 * slots)` distinct slots with a host-signed height claim, from heartbeat acks or from executor stamps on ordinary traffic, so a busy session sends no heartbeats. Everything the producer schedules is wall clock and local; none of it reaches the log. `SettleTurn` releases an open turn without counting a turnover.

A producer with no height (`hNow == 0`) does not claim one: `Due` returns false and `SpanTxs` returns nil. The one exception is `BootstrapSpanTxs`, a single span with empty stamps sent while the floor is empty, which is not counted as a skipped cadence tick.

Tests: `TestHeartbeat_ExecutorClaimsDischargeCadence`, `TestHeartbeat_RepeatedSlotClaimsAreNotAQuorum`, `TestHeartbeat_NoObservedHeightSkips`.

### Producer wake-up

`NextWake` sleeps until the next real deadline: with a turn open, the sooner of `TurnTimeout` from the open and one `Interval` from now; otherwise `lastTurnover + Interval`; with no turnover yet, `Interval` from now. The short poll while a turn is open lets a degraded record settle and pending acks flush. A past deadline is raised to one millisecond so the loop cannot spin.

Keep: do not replace this with a ticker of length `Interval`. A turnover lands just after a tick, the next tick is not yet due, and turns then open almost `2 * Interval` apart. The callback registered with `SetTurnoverWake` runs without the heartbeat's lock, and must keep doing so; the session uses it to interrupt a sleep armed from an older turnover.

Tests: `TestHeartbeat_NextWakeFollowsTurnoverNotTwoIntervals`.

### Opening, abandoning and settling a turn

An open turn suppresses new ones until `TurnTimeout`; then `Due` returns `ReasonTurnTimeout`, so one unreachable slot cannot stall the cadence. `OpenTurn` on a still-open turn counts it abandoned and drops its claims; the log still degrades that turn's record on logged heights. A discharged-by-inference event is recorded only when no turn is in flight.

Tests: `TestHeartbeat_StalledTurnReopensAfterTurnTimeout`, `TestHeartbeat_SettledTurnDoesNotWaitOutTurnTimeout`.

### A turn is named by its first nonce

A turn is a span of `slots` consecutive heartbeat nonces, one per slot (`executor(n) = n mod slots`). The nonce chain has no gaps, so a span's heartbeats land as a prefix from the span start, and `TurnStartFor` derives the id from the log. No wire field names a turn, and field 1 stays reserved on `MsgHeartbeat` and `MsgHeightAck`: a sequencer-chosen id could jump far ahead and prune every retained turn.

Keep: a batched span puts several heartbeats in one diff, and the second joins the turn the first opened before the tracker has folded it. Code that needs turn ids for a diff before `Observe` runs (the log plane's `turnIndex`) must continue the fold across the diff rather than ask the tracker once per message.

Tests: `TestLogPlane_TurnIdentityIsLogAssigned`, `TestDevshardTx_HeartbeatFieldNumbers`.

### Ack window and lateness

The window starts at the height the heartbeat asked about and is `D_ack` blocks wide; an ack is late when its own observed height exceeds `h_req + D_ack`, even if the local clock is still inside the window. The host's stamp is the one timestamp in the log the sequencer cannot forge. `D_ack` must cover the producer's whole turnover budget: acks for one span are stamped as each host is reached, so their heights climb across it.

The height passed to `Observe` must be derived from the log (`LogResidentHeight`), never a live oracle read: turn state is a pure function of the log.

Tests: `TestTurnTracker_SpanAcrossBlockBoundariesCompletes`, `TestHeartbeatConfig_AckWindowFollowsTheSchedule`.

### Completion is reachability, and a settled turn is final

A turn completes when `Q` distinct slots answered inside the window. An ack counts whatever its `sync_state`, so a host with a dead follower still holds up its end by echoing the floor. Completion is not a height certificate: all `Q` acks may carry one originator's height lifted from the floor, and `CompletedAtOrAbove` is operator bookkeeping only.

Keep: do not filter acks by `sync_state`, and do not let a late or repeated ack change the state of a settled turn (its ack record is still overwritten). A slot that already answered in time could otherwise re-ack at a higher height and pull its turn back below quorum.

Tests: `TestTurnComplete_IsNotAHeightCertificate`, `TestHeightAck_OracleUnavailableCountsTowardQuorum`, `TestTurnTracker_CompletedTurnIsFinal`.

### Retention

The tracker keeps the newest `DefaultTurnRetain` (64) turns, counted as turns: ids are nonces, so subtracting from the newest id would keep far fewer. The heartbeat-nonce-to-turn map is not pruned with the records, because L3 validates `ref_nonce` against it; it grows by one entry per heartbeat. An ack whose turn record is gone is dropped, not used to create a new record. `SlotsWithBlockAck` counts slots with an applied ack carrying a block inside the retained turns, and the chat gate depends on it; `noteBlockAck` runs with the tracker's lock held.

`SeedCompleted` restores the last completed height and latest turn start from a snapshot when the journal cannot be replayed; later `Observe` calls still only move them forward.

Tests: `TestTurnTracker_OrphanAckIgnored`.

### Sync state and sync vector

`EvaluateSyncStateFromHeader` takes the header already fetched for this exchange, so the ack's stamp matches the response-leg anchor; do not call the oracle a second time. A hash-only oracle is enough for `SYNCED`, and a host with a header is `SYNCED` when the heartbeat carried no stamp. `CATCHING_UP` is only reported.

A heartbeat's sync vector reports the previous turn. An `ACKED` entry must name an ack that is in the log (L7); `MISSING`, `UNREACHABLE` and `REJECTED` entries without an ack blame nobody.

Tests: `TestEvaluateSyncStateFromHeader_DoesNotCallLatest`, `TestHeartbeat_HashOnlyOracle_TurnCompletes`, `TestLogPlane_L7SameDiffAckSatisfiesVector`.

## Close-ready

A host arms when it has had at least one contact from the user and then none for longer than `IdleTimeout`. Contact is any user-signed traffic: an applied diff, a heartbeat, or this host's mempool transaction being included. It disarms and restarts the budget.

Silence is measured on the host's own wall clock, because a host that hears nothing cannot see blocks advance either. `Armed` re-evaluates on read, so no ticker and no inbound event is needed. A missing ack is never a reason, and arming emits no vote, round or transaction; finalization consumes `TimeoutEvidence` and the retained `[armed_at, disarmed_at)` intervals. Those values are one host's own account and others cannot recompute them. Degraded turns are context, not fraud.

Tests: `TestCloseReady_ArmsWithoutAnyTick`, `TestCloseReady_MissingAckDoesNotArm`, `TestCloseReady_NoContactNeverArms`.

## Repair

### Trigger

Probe the slots missing from a turn only after its ack window has closed (`MissingAcksDue`, not `MissingAcks`), on every retained turn (`RepairDueAll`, not only `Latest`). The height used must be log-derived. Probing earlier duplicates acks the producer is still collecting.

Tests: `TestMissingAcksDue_RequiresWindowClosed`, `TestRepairDueAll_IncludesDegradedOlderTurn`.

### Prober budget

One probe per (turn, slot), at most `R_max` per window (`R_max = slots` when unset), stagger `((own_slot - slot) mod slots) * δ_probe`, and exponential backoff for a slot that was `UNREACHABLE`. The window is elapsed time, not blocks: a prober missing acks is by definition not learning heights. `Begin` reports armed for the whole prober, so callers stop the loop. `AfterWait` rechecks the log after the stagger; an ack that landed costs no unicast and still consumes the (turn, slot) slot, so it is not retried.

Tests: `TestRepairProbe_BudgetAndStagger`, `TestRepairBudget_WindowRollsOnElapsedTime`, `TestRepairBudget_BackoffSkipsRetry`, `TestRepairProbe_ArmedHostStopsProbing`.

### Responder budget

The responder admits one oracle read per (turn, requester) and at most `R_max` per window. Callers must reject unknown turns first, so that invented turn ids never reach the map or the oracle. Then the order is `Replay` (a stored signed answer is the reply), `Allow` (admission), and `Remember` once signing succeeded. `Allow` admits a pair once, so run every cheap rejection before it. `Remember` ignores a pair that was never admitted, so an invalid request cannot occupy the map, and `Replay` returns a copy so callers cannot change the retained body.

The responder never answers `UNREACHABLE`: the requester records that on timeout or an unverifiable reply. Both legs are signed under `heightsync.repair.v1`; this is the one signed request in height sync, since no courier user is on the path.

Tests: `TestRepairResponderBudget_OnePerTurnSlotAndWindow`, `TestRepairResponderBudget_ReplaysSignedResponse`.

## Peer-seen bitmap

Bit `j` means this host holds a height claim from slot `j` that is fresh within the originator budget; `Bytes` clears expired bits. Only a claim made by that slot marks it: an ack from it (including the ack this host builds for its own slot) or a repair `HEIGHT`. A sequencer-composed heartbeat addressed to a slot is not a claim from it. The wire length is exactly `ceil(slots/8)` (`PeerSeenByteLenValid`), empty only when there are no slots.

Test: `TestPeerSeen_BitmapAndExpiry`.

## Anchor tally

The tally buckets host-signed height claims by the height they stamp, and seals a bucket once the observed tip is `D_ack` past it. Rules:

- Only `ObserveTip`, the gateway's tip, initializes or advances the seal cursor. Host claims never do, or a host could choose what counts as late.
- Claims below the cursor count as late; claims more than `D_ack` above the tip count as future. Neither opens a bucket. Buckets opened before the first tip that turn out to be above `tip + D_ack` are dropped and counted as future. Height zero is ignored.
- Before the first tip there is nothing to refuse a claim against, so open buckets are capped at four times the debug ring size (ring default 32). Keys already open keep counting.
- At the first tip the cursor starts at the lowest open claim, or at `tip - D_ack` when there is none.
- `D_ack = 0` is treated as 1, otherwise every scrape would seal the current tip and publish a false dip.
- A large tip jump seals at most `retain` heights with full detail. Skipped open buckets fold into the histograms and skipped empty heights only raise `without`, with no zero sample, so that the work under the session lock stays bounded.
- The sealed ring is shifted in place, so dropped entries are not kept alive behind the slice header, and has one spare slot because sealing appends before it trims.

Tests: `TestAnchorTally_HostClaimDoesNotPinNext`, `TestAnchorTally_OpenBoundedBeforeFirstTip`, `TestAnchorTally_FutureAboveTipRefused`, `TestAnchorTally_LargeTipJumpIsBounded`.

## Heartbeat configuration

`HeartbeatConfig` splits by who needs a "now": `Interval`, `TurnTimeout` and `IdleTimeout` are wall clock and producer-local; `AckDeadlineBlocks`, `DeltaBlocks` and `BlockTime` are blocks and feed verdicts. A runtime snapshot may overlay only the first group, zero meaning "keep the default". The evaluation values stay compiled, because two hosts on different snapshots must not compute different late flags or floors for one log. An overlay that fails `Validate` is clamped to the compiled defaults and counted (`OverlayClampCount`, `LastOverlayClampReason`). Values and constraints are in [parameters](./height-sync-params.md).

`FleetCompat` is the token for the settings that hosts of one escrow must share: `D_ack`, originator freshness and lease identity. `devshardd --print-fleet-compat` prints it and `versiond` refuses a blue/green overlap when the two binaries differ.

Tests: `TestHeartbeatConfig_InvalidOverlayIsClamped`, `TestFleetCompat_PinsScheduleAndLeaseIdentity`.

## Metrics, logs and the operator view

Only `devshardd` registers them. `RegisterAnchorMetrics` and `RegisterLogPlaneMetrics` are separate so that a process that only emits anchors can register the first without publishing permanently zero series from the second. The log-plane setters do nothing until registration, and registering again on another registry is safe. Metric names and log keys are a contract with dashboards and log parsers.

Counting happens once per fact, never during evaluation: one diff is evaluated many times (compose trial loop, replay, catch-up, a rolled-back apply). Rejections are counted where the verdict is acted on (`ObserveLogPlaneReject`) and marks where they are retained (`MarkLog.Append`). The cadence ring samples skipped and discharged events once per `Interval`, so totals are kept on `Heartbeat` and never derived from the ring.

`OperatorView` is a copied snapshot for scrape and `GET /v1/debug/heightsync`; callers must not hold the dispatch lock while collecting it. An origin tip without an observation time has `AgeKnown = false`, ages from local receipt and is never `Fresh`. Durations marshal as milliseconds (Prometheus gauges stay in seconds), and histogram bucket bounds marshal as strings because `encoding/json` cannot encode a float-keyed map. The stale-oracle diagnostics read cached state only and must not make an RPC.

Tests: `TestObserveLogPlaneReject_CountsOnlyActedOnVerdicts`, `TestMarksCountedOnRetentionNotEvaluation`, `TestRegisterAnchorMetrics_LeavesLogPlaneToTheVerifier`, `TestOperatorView_DurationsMarshalAsMilliseconds`.
