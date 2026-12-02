# One schedule for gateway timeouts

**Status:** Proposal. Steps 1 through 7 are implemented.  
**Branch:** `ak/gateway-timeout-refactoring`, cut from `upstream/devshard/v7` at `f21ae163b`.  
**Related:** `cmd/gateway/docs/race.md` ("Timeout votes", "The swept vote and the retried vote"), `cmd/gateway/engine/README.md` ("The Stop barrier and the escrow hold").

This note replaces the gateway's two timeout posters with one process-wide schedule. The schedule starts no goroutine per nonce. The vote it posts stays `MsgTimeoutInference`, built by `user.Session.VoteTimeout`.

---

## What is there now

A nonce that is still open has two possible posters.

**The race.** `engine.settle` queues one task per vote group on `settleQueue`, which keeps one `time.AfterFunc` per distinct deadline and posts at most `Engine.MaxConcurrentTimeoutVotes` (default 64, read live) at once. The task calls `HandleTimeout`, which loops over `WaitTimeoutDeadline` and `VoteTimeout`. `WaitTimeoutDeadline` does more than sleep:

- It skips a closed nonce, a reached nonce cap, and a record with no anchor (`timeoutUnarmed`).
- For an execution label on a record that is still `Pending`, it publishes the queued confirm (`SendPendingDiff`), and falls back to a refusal label if the record still has not started.
- It publishes a queued finish (`closedByPendingFinish`) and skips the vote when the finish closes the nonce.
- It sleeps until the floor reaches the mark (`timeoutDueAtFloor`), or until a wall deadline of `now + TimeoutRemaining + TimeoutBuffer`. If the wall deadline passes first, it pushes the floor (`DriveTimeoutFloor`) and loops.
- A refusal wait that sees the record become `Started` loops into an execution wait.

A refusal carries the prompt. A failed refusal is retried at 30s, 60s, 120s, and 240s, four times at most. An execution vote is posted once. The race's registration holds the escrow and the `Stop` barrier until its last vote, retries included, is posted or given up. When a group's first vote is posted, the race releases the winners' held finishes and decides the held winners' samples.

**The sweep.** The 15s escrow lifecycle tick (`escrow.TickInterval`) reconciles, reloads, reads the chain, parks, settles, prunes, and then runs `registry.SweepExecutionTimeouts`. That scan keeps `Started` records whose mark plus `TimeoutBuffer` (5s) the floor has reached. A nonce at or above `racesFromNonce` also waits out `TimeoutSweep.GraceSeconds` (default 120), so the sweep stays out of the way of a race that is still deciding that nonce. The sweep votes at most `TimeoutSweep.BudgetPerTick` (default 8) per tick, at most half of it per escrow first, and retries a failed vote after 1, 2, 4, … ticks, capped at 128. A nonce found unvoteable is never retried. `SweepBeforeFinalize` runs the same selection with no grace before an escrow finalizes. After a restart `adoptRecoveredNonces` moves `racesFromNonce` past every recovered nonce.

A refusal never enters the sweep. Verifiers hash the prompt against the record, and only the race and the owed-vote book have it. `ReplayOwedVotes` puts a saved refusal back on a race task at the next boot.

**Clocks on v7.** Both kinds measure the floor's block time. The mark is the record's anchor (`StartedAtTimeMs` for a refusal, `ConfirmedAtTimeMs` for an execution) plus the protocol window. `state.TimeoutDue` passes exactly when the floor reaches the mark, and a timeout transaction applies on that same check. The race votes at the mark; `TimeoutBuffer` only decides when it pushes a floor that has not arrived. The sweep votes at the mark plus `TimeoutBuffer` plus the grace. While the floor's block time is unknown, nothing is due.

**What this costs.** Two posters, two arithmetics for one mark, a grace timer that only approximates "the race is done", and a restart backlog drained at 8 votes per 15s. A goroutine sleeping per nonce is what `settleQueue` was built to avoid, yet each deadline group still owns a timer, and each race task sleeps inside `WaitTimeoutDeadline`.

---

## Proposal

```mermaid
flowchart LR
    S["Session<br/>confirm, finish, floor, open"] -- "Register / Handoff / Cancel / FloorMoved" --> Q
    R["Race"] -- "Claim at commit<br/>Register with Tried, Settled at settle" --> Q
    B["Owed-vote book replay"] -- "Register refusal" --> Q
    Q["timeouts.Schedule<br/>one timer, per-escrow floor heaps"] -- "Run under the posting limit" --> V["TimeoutReady + VoteTimeout"]
    Q -- "Drive" --> D["DriveTimeoutFloor"]
    F["Settlement"] -- "Flush" --> Q
    V --> M["MsgTimeoutInference"]
```

One schedule holds every timeout vote the gateway owes. Sessions push facts into it: the mark a vote may run from, and the block time their floor has reached. When a floor crosses a mark, the vote runs on its own goroutine under the existing posting limit. Nothing waits per nonce. One wall timer covers wall gates and floor pushes for the whole process.

The session registers an execution action when a confirm applies, and once per `Started` record when it opens. That is the sweep's selection, done on the event instead of on a 15s scan. A race claims each nonce it commits, so the session's action for that nonce does not start while the race is still deciding it. At settle the race registers what it decides to post, with callbacks for its held finishes, held winners, and escrow hold, and then releases its claims. The claim replaces `racesFromNonce` and the grace: it ends exactly when the race does, not 120s later. The 15s tick stops selecting timeouts.

The schedule is memory and dies with the process, together with every race and claim. What survives a reboot is the journal: a `Started` record carries its anchor, and session open registers it again. A refusal comes back from the owed-vote book, which keeps the prompt.

---

## Names

| Today | Now |
| --- | --- |
| `timeoutWindowLocked` inside `TimeoutDue`, `TimeoutRemaining`, `StartedInferencesPastDeadline` | `state.TimeoutMarkMs`, one function for the mark. `TimeoutDue` stays the protocol check. |
| `Session.TimeoutDeadline` (wall deadline) | `Config.DriveSlack` on the schedule: how long the floor gets to arrive on its own before it is pushed. |
| `WaitTimeoutDeadline` | `Session.TimeoutReady`, one pass with no sleep. `WaitTimeoutDeadline` becomes a loop over it for hosts and tests. |
| `settleQueue` timeout tasks, `HandleTimeout` on the gateway | `timeouts.Schedule`. `settleQueue` keeps miss claims. |
| `SweepExecutionTimeouts` (escrow, registry, session), `sweepDue`, `sweep_memory` | `Register` at confirm and at session open. The backoff becomes a `Retry` outcome. |
| `racesFromNonce`, `adoptRecoveredNonces`, `TimeoutSweep.GraceSeconds` | `Schedule.Claim`, held by the race from commit to settle. `GraceSeconds` stays readable as a deprecated no-op. |
| `SweepBeforeFinalize` | `Schedule.Flush`. |
| `TimeoutSweep.BudgetPerTick` | The limit of one pre-finalize `Flush`. The tick does not read it. |
| `Engine.MaxConcurrentTimeoutVotes` | Unchanged. The schedule's `Limit`, read before each start. |

---

## The mark

```go
// state/anchor.go
func TimeoutMarkMs(rec *types.InferenceRecord, config types.SessionConfig, reason types.TimeoutReason) (int64, error)
func (sm *StateMachine) TimeoutFloorMs() (int64, error)
```

`TimeoutMarkMs` is the record's anchor plus its window, saturating at `MaxInt64`. It shares `timeoutWindow` with `TimeoutDue`, so a vote is due exactly when `TimeoutDue` passes: the floor is at or past the mark. A record with no anchor returns `ErrTimeoutNotArmed` and is not registered. A record in the wrong status returns `ErrInvalidTimeoutReason`. `TimeoutFloorMs` is the block time `TimeoutDue` reads, or an error while it is unknown.

The mark carries no buffer. The race already votes at the mark, and a timeout transaction applies there. `TimeoutBuffer` becomes the schedule's `DriveSlack`: when the wall clock says the floor should have reached a mark, the floor gets 5s to arrive by heartbeat or traffic before the schedule pushes it. That keeps the race's push timing and drops the sweep's extra 5s.

When the async header-time work lands, a session on the wall clock registers `MarkMs: 0` and `NotBefore` at its wall deadline. The schedule already gates on both.

---

## The schedule

Package `devshard/cmd/gateway/timeouts`. The engine, the registry, and the escrow manager use it. Hosts do not.

```go
type Kind = types.TimeoutReason

type Outcome uint8 // Done, Retry, Wait

type Result struct {
    Outcome Outcome
    Applied bool
    RetryAt time.Time
}

type Action struct {
    EscrowID    string
    Nonce       uint64
    Kind        Kind
    MarkMs      int64     // floor block time from which the vote may run; 0 is no floor gate
    NotBefore   time.Time // wall instant before which it does not run; zero is none
    Run         func(ctx context.Context) Result
    HoldRetries bool      // hold the escrow until the action leaves, not only until its first try
    Tried       func()    // once: after the first Run that does not Wait, or when it leaves untried
    Settled     func()    // once: when the action leaves
}

type Lane struct {
    Drive func(ctx context.Context)            // push this escrow's floor
    Hold  func() (release func(), ok bool)     // make the escrow busy to settlement
}

type Config struct {
    Limit      func() int    // posting limit, read before each start; 0 is none
    DriveEvery time.Duration // least time between two pushes of one floor; default wait after a Retry
    DriveSlack time.Duration // TimeoutBuffer on the gateway
    Now        func() time.Time
    After      func(time.Duration, func()) *time.Timer
}

func New(cfg Config) *Schedule
func (s *Schedule) Open(escrowID string, lane Lane)
func (s *Schedule) Close(escrowID string)
func (s *Schedule) Register(action Action) bool
func (s *Schedule) Handoff(from Kind, to Action) bool
func (s *Schedule) Cancel(escrowID string, nonce uint64, kind Kind)
func (s *Schedule) Claim(escrowID string, nonce uint64) (release func())
func (s *Schedule) FloorMoved(escrowID string, floorMs int64)
func (s *Schedule) Flush(ctx context.Context, escrowID string, limit int) (due, applied, failed int)
func (s *Schedule) Stop(ctx context.Context)
func Flushing(ctx context.Context) bool
```

**Lock.** The schedule's lock is a leaf. It calls nothing while it holds it, so a session may call it under the session's own lock. `Run` and `Drive` run on goroutines the schedule starts, or on the `Flush` caller's. `Tried`, `Settled`, and `Hold` run in order on one callback goroutine, never on the caller's stack. `Hold` and the callbacks must not take the escrow's finalize lock, because `Flush` waits for them while its caller holds it.

**Lanes.** Each escrow has a lane: its floor, a heap of actions ordered by mark, and its `Drive` and `Hold`. `Register` for an escrow without a lane returns false and calls nothing. `FloorMoved` pops that lane's crossed actions only, oldest first. A floor of zero or less is unknown, and nothing crosses.

**Running.** A crossed action whose `NotBefore` and retry time have passed waits in one ready heap: first attempts before retries, then oldest mark. Up to `Limit()` run at once, each on its own goroutine. One timer is set to the earliest wall gate, retry, or floor push.

**Claims.** `Claim(escrow, nonce)` keeps every action of that nonce from starting until the returned release is called. A crossed action waits beside the heaps, still holding its escrow, and joins the ready heap on the last release. Claims nest and release is idempotent. Claims live on the schedule, not on a lane, so a claim taken before the session registers still applies. `Flush` and `Stop` ignore claims, as `SweepBeforeFinalize` ignores the grace today.

**Outcomes.**

- `Done` drops the action and calls `Tried` and `Settled`.
- `Retry` calls `Tried` and runs it again at `RetryAt`, or `DriveEvery` from now.
- `Wait` keeps it untried. With a `RetryAt` it runs again then. Without one it runs after the floor moves past what the schedule last saw.

**Replacing.** `Register` with the same escrow, nonce, and kind replaces the action and keeps the callbacks of the one it replaced. While that action runs, the replacement waits and runs after it, never beside it. `Cancel` while it runs calls the callbacks at once and ignores the result. `Handoff(from, to)` drops the action of kind `from` and carries its uncalled callbacks to `to`. It is the refusal that became an execution: whoever waits on the vote owed for that nonce keeps waiting, and the hold does not lapse.

**Floor push.** A lane with a mark ahead and a known floor is pushed at `observedAt + (mark − floor) + DriveSlack`, then no sooner than `DriveEvery` (one heightsync block time) after the last push. At most one push per lane runs at a time. A quiet session therefore gets one push per mark, not one per nonce.

**Hold.** The lane holds its escrow while any action waits for its first try, or has `HoldRetries`. `Wait` and a claim are not tries. Hold changes are merged on the callback goroutine, so a release and a new hold in quick succession may stay one hold.

**Flush.** `Flush(ctx, escrow, limit)` runs one escrow's crossed actions, ignoring retry delays and claims but honoring `NotBefore`, on the caller's goroutine, each once, at most `limit` of them. It first waits for that escrow's running vote. `Run` sees `Flushing(ctx)`, so the registry's closure skips the finalize `TryLock` its caller already holds. It returns after the callbacks those Runs caused, so the hold is current when settlement decides. `failed` counts `Retry` outcomes; a closed or unvoteable nonce is not a failure.

**Stop and Close.** `Stop` runs every crossed action whose `NotBefore` has passed, ignoring retry delays and claims, never retrying. It drops everything else, waits for running votes, pushes, and callbacks until `ctx` ends, and gives back every hold. `Register` returns false after it. `Close(escrow)` drops that lane's actions and gives back its hold.

---

## One vote

`Session.TimeoutReady(ctx, nonce, kind)` is one pass of `WaitTimeoutDeadline` with no sleep:

1. A closed nonce, a reached nonce cap, or an unarmed record is a skip.
2. A queued finish is published. If it closes the nonce, that is a skip.
3. For a refusal, a queued confirm for that nonce is published. If the record is then `Started`, the refusal is a skip: the confirm hands it off (see [Who registers what](#who-registers-what)).
4. If the floor has not reached the mark, the result is "await floor".
5. Otherwise the vote is ready.

`WaitTimeoutDeadline` becomes a loop over `TimeoutReady` with its current sleep and push, so hosts and tests keep today's behavior.

A schedule `Run` is built by the registry, which owns the session and the escrow. It is `TimeoutReady` then `VoteTimeout`, plus the registry's checks:

| Seen in `Run` | Outcome |
| --- | --- |
| Skip from `TimeoutReady` | `Done` |
| Await floor | `Wait` (the lane push covers a quiet floor) |
| Chain max nonce unknown | `Wait` with `RetryAt` one tick ahead. Not a try, the hold stays |
| Finalize holds the escrow and not `Flushing(ctx)` | `Wait` with `RetryAt` one `DriveEvery` ahead. `Flush` posts it under that lock |
| Session left the active phase | `Done` |
| Applied | `Done`, `Applied` |
| `needsWait` from `VoteTimeout` (a receipt started the record) | `Done` for the refusal. The confirm's `Handoff` already registered the execution |
| `confirmed_before_vote` | `Wait` with `RetryAt`: the confirm is published and the hand-off follows |
| Unvoteable | `Done`. Never retried, as the sweep's skip |
| Execution vote failed | `Retry` at 1, 2, 4, … 15s ticks, capped at 128 |
| Refusal judged and not applied | `Done`. The book is paid |
| Refusal failed otherwise, escrow present | `Retry` at 30s, 60s, 120s, 240s; the fifth failure is `Done` and pays the book as given up |
| Refusal, escrow gone | `Done` |

The retry counter lives in the `Run` closure. A restart forgets it, as it forgets the sweep's memory today.

---

## Who registers what

**Session lane.** When the gateway opens a session (at boot, at a new escrow, and when settlement rehydrates one in `withServingSession`), the session:

1. calls `Open` with `Drive: DriveTimeoutFloor` and `Hold: holdForSweep`,
2. reports its floor with `FloorMoved`,
3. registers an execution action for every `Started` record, with no callbacks.

After that, every floor advance calls `FloorMoved`. A confirm that applies calls `Handoff(refused, execution)`, which is a plain `Register` when no refusal is registered. A finish or a timeout that closes a nonce cancels both kinds. Closing the session calls `Close`.

`Pending` records are not registered at open. Their refusal needs the prompt, which only the owed-vote book has.

A retired escrow drains while it is busy or swept (`busyOrSwept`), and the lane hold counts as swept. So its session, and its lane, stay open while it owes a first try, and the votes keep posting while it drains. An escrow that retires while an execution vote waits between retries closes its session and its lane. Settlement's rehydrated session reopens the lane, registers the record again, and `Flush` posts it if it is due, as `SweepBeforeFinalize` does today.

**Race.** The race claims each nonce in `raceCoordinator.launch`, before `runAttempt` dispatches it, so no receipt and no confirm can come before the claim. It keeps the claim until its settle has registered that nonce's vote. A race that ends with no vote for a nonce releases the claim then, and the session's action, if any, starts at its mark. The release is tied to the race registration, so a panicking race releases its claims too.

At settle, the race registers each step of `TimeoutPlan` through its `TimeoutPoster`. The poster builds the mark and the `Run`, because it owns the session. The race supplies the prompt and its callbacks. Steps are classified by the record's status, not by the race's `ReceiptTime`:

- `Pending`: a refusal with the prompt, `HoldRetries`, `Tried` for the group's held finishes and held winners, and `Settled` for the race registration. The book is written for every such nonce, including one with a receipt whose confirm has not applied. Today that nonce gets an execution wait that `WaitTimeoutDeadline` turns into a refusal, and it is not in the book.
- `Started`: an execution action with the same `Tried`, and with `Tried` also releasing the race registration. It replaces the session's action for that nonce and keeps its callbacks. An execution retry does not hold the escrow, as the sweep's backoff does not today.

A refusal that becomes `Started` while it waits is handed off by the confirm. Its callbacks then fire when the execution vote is tried, which is when the race fires them today.

**Owed-vote book.** `ReplayOwedVotes` keeps today's rule: a saved refusal is owed again only where `Targets.Target` holds its escrow, which means the escrow is registered and its session, and so its lane, is open. It registers the refusal with its prompt and `HoldRetries`, and the replay's race registration keeps holding that target until the action settles. Where the target is not held, or `Register` returns false, the book is paid and the vote dropped, as today. `Stop` drops an unposted refusal without paying the book, so the next boot registers it again.

**What the race does not post.** A `Pending` nonce that `TimeoutPlan` skips (a phase abort) is not registered, as nobody votes it today. A `Started` nonce it skips keeps the session's execution action, which starts when the claim is released. That is the vote the sweep was posting after the grace. A miss claim stays on `settleQueue` and leaves the execution action registered. If the claim closes the nonce, the close cancels the action. If not, the action is still there.

**Process stop.** The engine stops admitting races and waits for running races to register their votes and release their claims. Then the schedule stops: due votes post once, the rest drop, and every callback runs, which releases the race registrations. Sessions close last.

---

## Performance

| | Today | After |
| --- | --- | --- |
| A confirm | One race task holding a `settleQueue` entry | About two heap operations under one leaf lock |
| A race commit and settle | Nothing for the grace; it is arithmetic in the scan | Two map updates for the claim |
| A finish | The waiting task wakes on its recheck | One heap removal |
| Waiting | One `AfterFunc` per deadline group, plus a goroutine asleep in `WaitTimeoutDeadline` per running task | One timer for the process. No goroutine waits |
| Floor moves | The sweep scans every record of every escrow every 15s | Pops only the crossed actions: O(k log n) for k crossings |
| Quiet floor | One `DriveTimeoutFloor` per waiting task | At most one push per escrow at a time |
| Votes in flight | 64 on `settleQueue`, 8 per 15s from the sweep | 64, one limit for both kinds |
| Restart backlog of n overdue nonces | n / 8 ticks of 15s | Drains at the posting limit |
| Session open | Nothing; the next sweep scans | One pass over the records, the cost of one sweep pass |
| Memory | A task and its closures per vote group | About 150 bytes per open nonce |

Measured on Apple Silicon with `-race` off: `Register` then `Cancel` costs 0.36 µs. A floor move with 100 000 actions registered, 8 of them crossing and starting, plus 8 new registrations, costs 13 µs (`BenchmarkRegisterCancel`, `BenchmarkFloorMovedWithManyRegistered`).

The cost of a vote is unchanged: it is still `VerifyTimeout` to every other host, capped by `MaxConcurrentTimeoutVotes`.

---

## What changes in behavior

These cases change on purpose. Every vote that is posted today is still posted.

- An execution vote with no race left (after a restart, or for a nonce the race skipped) is posted at the mark, or when the race releases its claim, not 5s plus 120s later.
- A restart backlog is posted up to 64 at once instead of 8 per 15s.
- Votes are posted oldest mark first across escrows. The sweep's half-budget share per escrow goes away.
- A rebooted escrow with `Started` records stays busy to ordinary settlement until each vote is tried. Today only a live race held it. A forced settle is unchanged.
- A refusal whose confirm is still queued publishes the confirm and hands off. Today it is retried as a failed refusal.
- A `Pending` nonce with a receipt gets a refusal that is in the book. Today it gets an execution wait that turns into a refusal outside the book.

---

## Cases

Miss claims are listed because they share `settleQueue` with today's votes and must not be folded into the schedule.

| Case | Today | After |
| --- | --- | --- |
| `Pending` nonce committed | Race refusal task with the prompt, book written | Claimed at commit; at settle `Register(refused)`, `HoldRetries`, book written |
| `Pending` nonce with a receipt, confirm not applied | Execution task; `WaitTimeoutDeadline` turns it into a refusal, not in the book | Refusal by status, in the book |
| Receipt applies before the refusal mark | The wait loops into execution | `Handoff(refused, execution)` keeps the callbacks and the hold |
| Receipt applies while the refusal `Run` is in flight | `needsWait`, the race waits for execution | The refusal result is ignored. The `Handoff` already registered execution |
| Refusal with a queued confirm | `confirmed_before_vote`, retried as a failed refusal | `TimeoutReady` publishes the confirm, then the hand-off |
| Refusal failed, unjudged or not `ErrTimeoutNotApplied`, escrow present | Retried at 30s, 60s, 120s, 240s | `Retry` at the same delays, four times |
| Refusal judged and not applied | Book paid, no retry | `Done`, book paid |
| Refusal, escrow gone | No retry | `Done` |
| Refusal unvoteable | Skipped once | `Done` |
| `Stop` before a refusal mark | Task drops, book stays owed | Action drops, book stays owed, next boot registers it |
| `Stop` with a refusal retry waiting | Posted at once, no further retry | `Stop` posts it once, ignoring the delay |
| Book replay, escrow registered | Race task holding the target | `Register(refused)`, the replay registration holds the target |
| Book replay, escrow not registered | Book paid, vote dropped | Unchanged |
| `Pending` nonce `TimeoutPlan` skips | Not voted | Not registered |
| Confirm applies | Race waits for the execution deadline; the sweep may vote after the grace | Session `Handoff` registers execution. One poster |
| Execution mark passes while the race still decides | Sweep waits out the grace | The claim keeps the session's action from starting |
| Race settles a `Started` loser | Execution task on `settleQueue` | `Register(execution)` through the poster with the race's callbacks, then the claim is released |
| `Started` nonce `TimeoutPlan` skips | Sweep votes after the grace | The session's action starts when the claim is released |
| Race panics | Registration released; the sweep votes after the grace | Registration released with its claims; the session's action starts |
| Floor behind the mark, wall time past it | `DriveTimeoutFloor` inside the wait | The lane push after `DriveSlack` |
| Floor time unknown | Nothing due | Nothing crosses, no push |
| Record with no anchor | Unarmed, skipped | Not registered |
| Finish applies | `TimeoutPlan` omits it, or the wait wakes and skips | The close cancels both kinds |
| Queued finish at vote time | Published, vote skipped | `TimeoutReady` publishes it, `Done` |
| Execution vote failed | Sweep retries with backoff, no hold | `Retry` with the same backoff, no hold |
| Execution vote unvoteable | Sweep skips it forever | `Done` |
| Miss claim | `settleQueue` calls `HandleErrorMiss` | Unchanged. The execution action stays; the close cancels it |
| Restart, record `Started` | `adoptRecoveredNonces`, then the sweep at mark + 5s | Session open registers it at its mark. No race, no claim |
| Restart after a failed execution vote | Backoff forgotten, tried again | Backoff forgotten, registered again at open |
| `Stop` before an execution mark | Left for the next boot's sweep | Dropped, the next boot's session open registers it |
| Record `Finished` or `TimedOut` | Not selected | Not registered |
| Nonce cap reached | Sweep and vote skip | `TimeoutReady` skip, `Done` |
| Chain max nonce unknown | Sweep selects nothing | `Wait` with a retry time, hold kept |
| Finalize holds the escrow | Sweep `TryLock` fails, skips | `Wait` with a retry time. `Flush` posts it under the lock |
| Settlement about to finalize | `SweepBeforeFinalize`, no grace, backoff ignored | `Flush`, retry delays and claims ignored, `BudgetPerTick` per pass |
| Settlement rehydrates a session | Sweep finds its records on the next tick | Session open registers them before `Flush` runs |
| Escrow retired while a vote waits for its first try | The race registration or the sweep hold keeps it draining | The lane hold keeps it draining; the vote posts from the open lane |
| Escrow retired between execution retries | The session closes; the pre-finalize sweep on the rehydrated session votes it | The lane closes; the rehydrated session registers it again and `Flush` votes it |
| Session left the active phase | Sweep returns | `Done` |
| Ordinary settlement while a vote is owed | Race registration or sweep hold makes it busy | Race registration, or the lane hold until the first try |
| Forced settle | May finalize a `Started` nonce unvoted, at full reserve | Unchanged. `Flush` is the last chance |
| 15s tick | Lifecycle, then the sweep | Lifecycle only |

---

## Implementation plan

Each step lands with its tests before the next starts. Production keeps exactly one poster per nonce at every step. Suites named "stay green" run unchanged.

### Steps

Mark the status `[x]` when that step's tests are green and the change has landed. Each step link jumps to its heading. Each heading links back to [Steps](#steps).

| Status | Step | Delivers | Tests |
| --- | --- | --- | --- |
| [x] | [1. Mark](#step-1-mark) | `state.TimeoutMarkMs`, `TimeoutFloorMs`, no callers | `state/timeout_mark_test.go` |
| [x] | [2. Schedule](#step-2-schedule) | `timeouts.Schedule`, no callers | `cmd/gateway/timeouts/schedule_test.go` |
| [x] | [3. One-pass check](#step-3-one-pass-check) | `Session.TimeoutReady`; `WaitTimeoutDeadline` loops over it | `user/timeout_ready_test.go` |
| [x] | [4. Session sink](#step-4-session-sink) | Session calls a sink on open, floor, confirm, close; nil in production | `user/timeout_sink_test.go` |
| [x] | [5. Execution switch](#step-5-execution-switch) | Schedule posts every execution vote; claims replace the grace; the sweep stops | Rewritten sweep, settle, and engine execution tests |
| [x] | [6. Refusals](#step-6-refusals) | Refusals, retries, and the book on the schedule | Engine refusal and owed-vote tests |
| [x] | [7. Delete the old pieces](#step-7-delete-the-old-pieces) | No sweep, grace, `racesFromNonce`, or timeout tasks on `settleQueue` | Grace tests removed |

### Step 1. Mark

[Steps](#steps). `state.TimeoutMarkMs` and `StateMachine.TimeoutFloorMs`. `timeoutWindowLocked` delegates to the shared `timeoutWindow`, so `TimeoutDue` and the mark cannot drift.

`state/timeout_mark_test.go`:

- `TimeoutDue` refuses at `mark − 1` and passes at `mark`, for a pending refusal and a started execution.
- `StartedInferencesPastDeadline(0, 0, 0, n)` selects exactly the records whose mark the floor has reached.
- A missing anchor is `ErrTimeoutNotArmed`, a wrong status is `ErrInvalidTimeoutReason`, and a saturated window gives `MaxInt64`.
- `TimeoutFloorMs` is the block time `TimeoutDue` reads, and an error while the header time is unknown.

Stay green: `state/started_deadline_test.go`, `state/timeout_*_test.go`.

### Step 2. Schedule

[Steps](#steps). `cmd/gateway/timeouts`, with injected `Now` and `After`.

`cmd/gateway/timeouts/schedule_test.go`, run with `-race`:

- A thousand registrations start no goroutine, arm one timer, and keep one push entry for the escrow.
- `FloorMoved` releases one escrow's crossed actions, oldest first; an unknown floor releases nothing and pushes nothing.
- An already crossed action runs on `Register`; a wall gate runs on the timer.
- Replace runs only the replacement; `Cancel` drops; `Register` on an unopened escrow returns false.
- The posting limit is live, and zero is no limit. First attempts run before retries.
- `Retry` waits `RetryAt` or `DriveEvery`; `Wait` waits for the next floor, or for its `RetryAt`.
- Cancel and register while running: the result is ignored, and the replacement runs after, never beside.
- `Flush` waits for the running vote, ignores retry delays, honors the gates, sets `Flushing`, counts, and stops at its limit and its context.
- The floor push comes `DriveSlack` after the wall reaches the mark, then no sooner than the gap after the last push.
- The hold covers first tries, survives `Wait`, ends on `Retry` unless `HoldRetries`, and ends on `Close`.
- `Tried` and `Settled` run once, in order, keep across a replace, carry across a `Handoff`, and run off the caller's stack.
- A claimed nonce waits with its hold until the last release; another nonce is not held up; release is idempotent. `Flush` and `Stop` ignore claims.
- `Stop` posts the due once, drops the rest, gives back every hold, and refuses later registrations.
- Benchmarks: `BenchmarkRegisterCancel`, `BenchmarkFloorMovedWithManyRegistered`.

### Step 3. One-pass check

[Steps](#steps). `Session.TimeoutReady` as described in [One vote](#one-vote). `WaitTimeoutDeadline` becomes a loop over it with today's sleep, push, and execution-to-refusal fallback, so no caller changes yet.

`user/timeout_ready_test.go`:

- Closed nonce, nonce cap, and unarmed record are skips.
- A queued finish is published and skips the vote.
- A refusal with a queued confirm publishes it and skips once the record is `Started`.
- A floor behind the mark is "await floor"; at the mark it is ready; it never sleeps.

Stay green: `user/timeout_deadline_test.go`, `user/timeout_sweep_test.go`, and every engine test that calls `HandleTimeout`.

### Step 4. Session sink

[Steps](#steps). `user.Session` takes an optional sink with `Open`, `FloorMoved`, `Handoff`, `Cancel`, and `Close`. On open it reports the floor and registers each `Started` record; on every floor advance it reports the floor; on an applied confirm it hands off; on a close it cancels; on session close it closes the lane. Calls are made under the session lock, which the schedule's leaf lock allows. Production passes nil, so nothing votes from here.

`user/timeout_sink_test.go`, with a recording sink:

- Open reports the floor before it registers, and registers each `Started` record at `TimeoutMarkMs`; a `Pending` record and a record without an anchor are not registered.
- A confirm hands off; a finish and an applied timeout cancel both kinds; session close closes the lane.
- A session rehydrated by `withServingSession` opens and closes its lane.

### Step 5. Execution switch

[Steps](#steps). One change, so a nonce never has two posters:

- The gateway builds the schedule with `Limit` from `MaxConcurrentTimeoutVotes`, `DriveEvery` from the heightsync block time, and `DriveSlack: user.TimeoutBuffer`, and passes it as every session's sink. Lane `Drive` is `DriveTimeoutFloor`; `Hold` is the registry's `holdForSweep`.
- The registry builds each execution `Run`: chain max nonce, finalize `TryLock` unless `Flushing(ctx)`, phase, then `TimeoutReady` and `VoteTimeout`, with the outcomes in [One vote](#one-vote). `TimeoutPoster` gains a method that registers a step with the race's callbacks.
- The race claims each nonce in `launch`, before dispatch, and releases the claim with its registration, after settle has registered the nonce's vote.
- The tick stops calling `SweepExecutionTimeouts`. `sweepBeforeFinalize` calls `Flush` with `BudgetPerTick` and keeps its busy and bounded-retry decisions on `due`, `applied`, and `failed`.
- The race registers its `Started` steps through the poster instead of execution tasks on `settleQueue`. A race refusal task that sees the record start ends there instead of looping into an execution wait; the hand-off owns the vote.
- Process stop follows [Who registers what](#who-registers-what).

Tests rewritten onto the schedule clock:

- `user/timeout_sweep_test.go` and `cmd/gateway/registry/timeout_sweep_test.go`: the nonce is registered at confirm or open; a vote inside its mark is not posted; a refused verifier decision retries with the backoff; an unvoteable nonce is not retried. `TestTwoEscrowsShareOneTicksBudget` and `TestALoneEscrowStillGetsTheWholeBudget` become one oldest-first test under the posting limit. `TestSweepClaimsANonceFromBeforeTheRestartWithoutWaitingOutTheGrace` becomes: session open registers the recovered nonce and it posts at its mark. `TestSweepHonoursTheGraceBeforeClaimingANonce` becomes: a claimed nonce is not posted until its race releases it.
- `cmd/gateway/escrow/timeout_sweep_test.go`: a tick does not select timeouts; `TestAnUnforcedSettleWaitsWhileTheSweepSpentItsWholeBudget`, `TestAnUnforcedSettleRetriesAFailedVoteForABoundedTime`, `TestASettleWhoseSweepWasCancelledDoesNotFinalize`, and `TestASettleWhoseSweepFailsDoesNotFinalize` assert the same decisions against `Flush`.
- Registry: an escrow with an untried action is busy without counting a request, drains on `Retire` until the vote is tried, and then closes; a rehydrated session's `Started` record is flushed before finalize.
- Engine: `TestTwoHundredDeferredVotesStartOnTimeThroughSixtyFourPlaces`, `TestARaceWithTwoDeferredVotesIsSettledOnlyAfterTheLastOne`, `TestAVoteRefusedThenRecoveredFreesItsPlaceAndPostsAtTheExecutionDeadline`, `TestAVoteWhoseFinishAppliesEarlyIsPostedAtTheNextRecheck` (now: the finish cancels, `Run` is not called), `TestAVoteWhoseFinishAppliedIsPostedAtStopNotLeftOwed`, `TestStopCancelsAPostWaitingOnAFrozenFloor`, `TestStopReturnsWhenAQueuedVotesDeadlineKeepsSliding`, and `TestStopDoesNotCancelAVoteThatIsDue`.
- New `engine/schedule_execution_test.go`: two unfinished losers register two execution actions and no `settleQueue` task; held winners are decided when their vote is tried; a race that panics releases its claims.

Stay green: `TestStartedInferencesPastDeadline*` until [step 7](#step-7-delete-the-old-pieces).

### Step 6. Refusals

[Steps](#steps). The race registers its `Pending` steps as refusals by record status, through the poster, with the prompt, `HoldRetries`, and callbacks, and writes the book for each. Retries are `Retry` outcomes. `ReplayOwedVotes` registers from the book where the target is held, and pays the book where it is not, as today. `Stop` drops an unposted refusal and leaves the book owed.

Keep green, with the schedule clock injected: `TestAFailedRefusedVoteIsPostedAgainAfterTheFirstDelay`, `TestAVoteARetryCannotChangeIsNotRetried`, `TestARefusedVoteIsRetriedFourTimesAtMost`, `TestStopPostsAWaitingRetryAtOnceAndSchedulesNoMore`, `TestAnUnjudgedRefusedVoteIsPostedAgain`, `TestAPostedRefusalVoteIsPaidInTheBook`, `TestAVoteStillOwedAtStopStaysInTheBook`, `TestAVoteGivenUpOnIsPaidInTheBook`, `TestAReplayedVoteHoldsItsEscrowUntilPosted`.

New `engine/schedule_refusal_test.go`:

- A `Pending` nonce with a receipt is registered as a refusal and written to the book.
- A refusal with a queued confirm publishes it and hands off; the race's callbacks fire after the execution try.
- The refusal `Run` receives the prompt; an execution `Run` for another nonce receives none. One schedule holds both.
- A replayed refusal for a registered escrow holds its target until the action settles; one for an escrow that is not registered pays the book and registers nothing.

### Step 7. Delete the old pieces

[Steps](#steps). Delete `SweepExecutionTimeouts` on the escrow manager, registry, and session, `sweepDue`, `sweep_memory`, `racesFromNonce`, `adoptRecoveredNonces`, the grace argument of `StartedInferencesPastDeadline` (or the function, if it has no caller left), the gateway's `HandleTimeout` calls, and the timeout tasks on `settleQueue`. `TimeoutSweep.GraceSeconds` stays readable and is ignored, with a log line when it is set.

- Delete `TestStartedInferencesPastDeadlineWaitsOutTheRaceGraceOnlyFromRacesFrom`.
- Replace `BenchmarkStartedInferencesPastDeadline` with the schedule benchmarks if the function goes.

After this step, `rg 'SweepExecutionTimeouts|racesFromNonce|adoptRecoveredNonces'` in `devshard/cmd/gateway` and `devshard/user` finds nothing.
