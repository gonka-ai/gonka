# Stamp time raise bound

Source: [PR #2098 comment 6713154350](https://github.com/gonka-ai/gonka/pull/2098#issuecomment-6713154350).

**Status:** implemented.

## Decisions

1. A host-signed floor raise whose carried time is more than 45 s above the
   previous floor time is logged as strong check deferred. The floor entry
   keeps that carried `TimeMs`. Seal, drain, and `TimeoutDue` keep reading it.
2. The gateway filter is the 30 s wall-clock check on host-signed stamps. A
   drop for height above the gateway tip plus `D_ack` is out of scope.

## The attack

Catalog entry: [Future carried stamp time](../attacks.md#future-carried-stamp-time). Explanation: [A carried time can sit far ahead of the chain](../async-header-time-timeout.md#a-carried-time-can-sit-far-ahead-of-the-chain).

A host acks `h=999,990`, then `h=1,000,000`. Both acks carry a bogus hash and
an `observed_time_ms` ten years ahead. F becomes 1,000,000. Seal and drain then
read the point at least `SealDrainFloorLagBlocks = 4` below F, which is 999,990,
and that point carries the fabricated time as well. Drain then finds every live
record past due, and `settleLiveRecordLocked` settles each one Finished at
`ReservedCost`. The paying user funds work that was never done. Two Finish
stamps on the host's own confirmed inferences give the same result with no ack.

The same harm follows from a small height raise (1–2 blocks) with a time far in
the future. The height rules do not cover that case:

- L5a marks `|h − local| > D` for acks and heartbeats only.
- `FilterHostRaises` compares heights with the envelope only.
- `refuseFutureLocked` applies to the anchor tally only.

## Who is hurt by which clock

| Clock moved forward             | Drain outcome                          | Harmed party              |
| ------------------------------- | -------------------------------------- | ------------------------- |
| Floor `TimeMs` (seal/drain/due) | Live records due: Finished at Reserved | User (gateway pays)       |
| Confirm / finish anchor         | Record not due: TimedOut refund        | The executor that signed  |

The floor clock is what the 45 s log watches. The 30 s wall-clock checks are
what keep a future time out of a diff the gateway signs, and out of evidence a
verifier accepts. Backdated anchors are covered already:
`checkExecutorStampClockLocked` rejects them at compose and challenge when the
time is before the newest stored block, and logs them when the time is before
the previous floor.

## What stops the two-stamp payout

The paying gateway drops each of those stamps before it signs. Both times sit
years past its wall clock, so the 30 s filter removes the ack, confirm, or
finish, and the signed diff never carries them. A verifier drops the same
confirm or finish as challenge evidence, so the timeout vote still lands and
the executor takes the Missed.

Apply of a diff that already contains the time keeps it. Replicas that receive
that signed diff store the fabricated `TimeMs`, log the 45 s raise as strong
check deferred, and drain can still settle Finished. That matches the height
delta: the strong proof stays deferred, and the log is the record that it was
required. The gateway is the party that pays, and it is the party that refuses
to sign.

An honest stamp after a gateway outage can sit more than 45 s ahead of the
previous floor and still within 30 s of the gateway wall clock. The gateway
signs it. Apply logs the raise and keeps the time, so seal and drain follow
the stamp.

## Determinism

| Stage                                 | Runs on                          | May read                    |
| ------------------------------------- | -------------------------------- | --------------------------- |
| apply (`ApplyDiff`, journal fold)     | every replica                    | carried log data only       |
| compose (`localBestEffortJournaled`)  | gateway, before it signs         | wall clock, map, local tip  |
| challenge (`CheckEvidence`)           | gateway receipts, verifier votes | wall clock, map             |

The 45 s comparison uses the previous floor `TimeMs` and the claim's carried
time, so every replica logs the same raise and stores the same entry. The 30 s
checks read a wall clock, so they run only at compose and challenge.

## Part A: 45 s time-raise log

**Rule.** `StampTimeRaiseDelta = 45s`. When a host-signed claim sets or fills
a floor entry's `TimeMs` to more than 45 s above the previous retained entry's
`TimeMs`, log "strong check deferred" and store the claim's time. A previous
time of 0 (the first timed entry) produces no log. A raise inside 45 s
produces no log. The height is unchanged, so L0, lifts, and the chat gate
behave as they do today.

`heightsync.FloorIndex` stays as it is. It has no raise bound and no clamp.
Journal fold and snapshot restore keep producing the same entries they do now,
because nothing about the stored time changes.

**Where.**

- `heightsync/params.go`: `StampTimeRaiseDelta = 45 * time.Second`.
- `state/heightsync.go` `observeHeightSync`: read the tip time before
  `floor.Observe`. After it, if this diff's claims set the new tip, or filled
  a zero `TimeMs` on an existing point, and that time exceeds the entry below
  it by more than `StampTimeRaiseDelta`, log once for that entry. Fields:
  `escrow_id`, `height`, `author`, `prev_time_ms`, `carried_time_ms`. This
  function runs on apply and on the compose trial
  (`observeHeightSyncLocked`), so both stages emit the line. The stored
  `TimeMs` is the claim's value.
- `state/evidence.go` `checkEvidenceState`: the same comparison for a confirm
  or finish, stage `"challenge"`, log only. It returns no error. An honest
  confirm after an outage can sit more than 45 s past the floor, and the
  challenge still accepts it when the 30 s wall check passes.

The backward check in `checkExecutorStampClockLocked` stays as it is.

## Part B: gateway compose filter (30 s wall clock)

**Rule.** `StampFutureSkew = 30s`. The gateway does not include, and therefore
does not sign, a host-signed stamp whose
`observed_time_ms > gatewayWallNow + StampFutureSkew`. This covers acks,
confirms, and finishes. A Finish is dropped whole, because its stamp sits
under `proposer_sig`, which matches `omitHostRaise`.

**Where.** The per-tx loop in `StateMachine.localBestEffortJournaled`
(`state/machine.go`, the loop that already drops a tx on `ackHashMismatchLocked`
and on the `"compose"` executor clock check).

- `SMOption WithStampWallClock(func() time.Time)`, nil by default. With nil,
  apply, replay, and tests stay clock-free.
- `checkStampNotFutureLocked(stage, leg, height, carried)` runs when
  `stage != "apply"`, the wall clock is set, and `carried` is past
  `now + StampFutureSkew`. It returns `types.ErrStampTimeInFuture`. Callers:
  - `checkTxExecutorStampClockLocked` for confirm and finish;
  - a new ack branch in the same compose loop, `GetHeightAck()`.
- The gateway state machine passes `time.Now` at every site that adds
  `WithHeaderTimes`: `user/httpsession.go` and `user/recover.go`.

The mempool feed (`addPendingFromHostLocked`), the receipt confirm, and the
final-response finish all reach that loop. One check covers them. No second
filter in `FilterHostRaises`.

A stamp within 30 s of the wall clock stays in the diff even when it is more
than 45 s ahead of the previous floor. That case is Part A's log.

## Part C: verifier and validator challenge check (30 s wall clock)

**Rule.** At stage `"challenge"`, a confirm or finish with
`observed_time_ms > hostWallNow + StampFutureSkew` is not valid evidence. A
verifier then treats the timeout as unanswered and votes for it, so the
executor that dated its answer ahead takes the Missed.

**Where.** `checkStampNotFutureLocked` in `checkEvidenceState`, next to the
existing `"challenge"` executor clock check. Host roles reach executor
evidence through `Host.CheckEvidence → sm.CheckEvidence`:

- `verifiedConfirmIn` / `verifiedFinishIn` (`host/timeout.go`): the
  refused-timeout vote, the execution-timeout vote, and the refusal progress
  check.
- The gateway receipt check (`user/session.go`) uses the same function.

The host state machine passes `time.Now` at the sites that build it with
`WithHeaderTimes`: `cmd/devshardd/session/manager.go` and
`cmd/devshard-host/main.go`.

Validators on the inference-validation path read applied records and the
payload. They take no stamp time from the executor, so this change adds
nothing on that path.

## Out of scope

- The strong proof itself, for both the height delta and the time delta.
- Rewriting a floor entry's `TimeMs` when the raise exceeds 45 s.
- Dropping a host stamp because its height is above the gateway tip plus
  `D_ack`.
- Wall-clock checks on apply. Replicas with different clocks would split.
- Hosts refusing to co-sign a diff because of the wall clock, for the same
  reason.

## Tests

1. `state`, floor time kept:
   - a v7 raise of +10 y logs and `PointAsOf` `TimeMs` equals the carried
     value;
   - a raise within 45 s does not log;
   - the first timed entry does not log;
   - a zero-time fill that jumps more than 45 s above the entry below it logs,
     and the entry stores the fill;
   - a journal fold and a snapshot restore keep those carried times.
2. `state`, the reviewer's repro on `newVersionedFloorDriver` (v7), apply:
   - five records at floor 100; two signed acks (999,990 and 1,000,000, bogus
     hash, +10 y) through `ApplyDiff` keep both carried times, the 45 s log
     fires for each raise, and `liveTimeoutDueAtDrainLocked` +
     `settleLiveRecordLocked` still settle Finished at `ReservedCost`;
   - the two-Finish variant does the same.
   This locks decision 1. The payout stops in the compose test below.
3. `state` compose, fixed wall clock:
   - an ack, confirm, or finish at now+31 s is dropped; one at now+29 s is
     kept;
   - a stamp 40 s ahead of the previous floor and 10 s ahead of the wall clock
     is kept, and the 45 s line is not required (40 s is inside the delta);
   - a stamp 10 min ahead of the previous floor and 10 s ahead of the wall
     clock is kept, and the observe log fires;
   - the dropped Finish leaves no partial tx;
   - applying that same future tx on a replica with no wall clock accepts it
     and keeps the carried time.
4. `state` compose of the reviewer's two acks and of the two Finishes, with
   the wall clock at the real floor time: the signed diff contains neither
   stamp. Draining the records that were already live refunds them.
5. `state` `CheckEvidence`: a confirm or finish at now+31 s returns
   `ErrStampTimeInFuture`. One at now+10 s whose time is 10 min past the floor
   is accepted, and the 45 s line is logged.
6. `host` timeout: a refused-timeout vote whose executor evidence is a confirm
   at now+10 min votes for the timeout.
7. `user` session: a future-dated host ack in the mempool never appears in a
   signed diff.
8. Regression: the existing floor, seal/drain, stamp-time, and e2e timeout
   suites on both clocks.
