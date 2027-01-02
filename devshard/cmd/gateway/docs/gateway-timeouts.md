# One schedule for gateway timeouts

The gateway posts execution and refusal timeouts from one process-wide schedule. Compose wires it in `app/compose.go`. The vote stays `MsgTimeoutInference`, built by `user.Session.VoteTimeout`. The schedule starts no goroutine per nonce.

**Related:** `race.md` ("Timeout votes", "The swept vote and the retried vote"), `../engine/README.md` ("The Stop barrier and the escrow hold").

---

## What it replaced

A nonce that is still open has two possible posters.

**The race.** `engine.settle` queues one task per vote group on `settleQueue`, which keeps one `time.AfterFunc` per distinct deadline and posts at most `Engine.MaxConcurrentTimeoutVotes` (default 64, read live) at once. The task calls `HandleTimeout`, which loops over `WaitTimeoutDeadline` and `VoteTimeout`. `WaitTimeoutDeadline` does more than sleep:

- It skips a closed nonce, a reached nonce cap, and a record with no anchor (`timeoutUnarmed`).
- For an execution label on a record that is still `Pending`, it publishes the queued confirm (`SendPendingDiff`), and falls back to a refusal label if the record still has not started.
- It publishes a queued finish (`closedByPendingFinish`) and skips the vote when the finish closes the nonce.
- It sleeps until the deadline of the session's clock (`TimeoutDeadline`). With `HeightsyncTimeoutClock` off that is the wall anchor plus `TimeoutBuffer`. With it on, the vote is due once the gateway's wall clock passes the block time of the record's stamp plus the window: a refusal reads that time from the header map, an execution takes the carried confirm time and reads the map only without one, and a missing time does not open. Neither clock waits for the floor to reach the mark.
- A refusal wait that sees the record become `Started` loops into an execution wait.

A refusal carries the prompt. A failed refusal is retried at 30s, 60s, 120s, and 240s, four times at most. An execution vote is posted once. The race's registration holds the escrow and the `Stop` barrier until its last vote, retries included, is posted or given up. When a group's first vote is posted, the race releases the winners' held finishes and decides the held winners' samples.

**The sweep.** The 15s escrow lifecycle tick (`escrow.TickInterval`) reconciles, reloads, reads the chain, parks, settles, prunes, and then runs `registry.SweepExecutionTimeouts`. That scan keeps `Started` records whose mark plus `TimeoutBuffer` (5s) the floor has reached. A nonce at or above `racesFromNonce` also waits out `TimeoutSweep.GraceSeconds` (default 120), so the sweep stays out of the way of a race that is still deciding that nonce. The sweep votes at most `TimeoutSweep.BudgetPerTick` (default 8) per tick, at most half of it per escrow first, and retries a failed vote after 1, 2, 4, … ticks, capped at 128. A nonce found unvoteable is never retried. `SweepBeforeFinalize` runs the same selection with no grace before an escrow finalizes. After a restart `adoptRecoveredNonces` moves `racesFromNonce` past every recovered nonce.

A refusal never enters the sweep. Verifiers hash the prompt against the record, and only the race and the owed-vote book have it. `ReplayOwedVotes` puts a saved refusal back on a race task at the next boot.

**Clocks on v7.** Both kinds measure the floor's block time. The mark is the record's anchor (`StartedAtTimeMs` for a refusal, `ConfirmedAtTimeMs` for an execution) plus the protocol window. `state.TimeoutDue` passes exactly when the floor reaches the mark, and a timeout transaction applies on that same check. The race votes at the mark; `TimeoutBuffer` only decides when it pushes a floor that has not arrived. The sweep votes at the mark plus `TimeoutBuffer` plus the grace. While the floor's block time is unknown, nothing is due.

**What this costs.** Two posters, two arithmetics for one mark, a grace timer that only approximates "the race is done", and a restart backlog drained at 8 votes per 15s. A goroutine sleeping per nonce is what `settleQueue` was built to avoid, yet each deadline group still owns a timer, and each race task sleeps inside `WaitTimeoutDeadline`.

---

## Design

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

One schedule holds every timeout vote the gateway owes. Sessions push facts into it: the mark a vote may run from, and the block time their floor has reached. When a floor crosses a mark, the vote runs on its own goroutine under the existing posting limit. Nothing waits per nonce. One wall timer covers wall gates and floor pushes for the whole process. The exception is the vote a failed shadow probe owes, which waits in the shadow runner's `engine.VoteQueue` outside this schedule, where its rounds are spaced by the vote pacer that the schedule does not apply.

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
| `Engine.MaxConcurrentTimeoutVotes` | Unchanged. The schedule's `Limit`, read before each start. The schedule gives each escrow at most half the limit, rounded down (32 of 64 by default), with one vote allowed at 1 and no cap at 0. |

---

## The mark

```go
// state/anchor.go
func TimeoutMarkMs(rec *types.InferenceRecord, config types.SessionConfig, reason types.TimeoutReason) (int64, error)
func (sm *StateMachine) TimeoutFloorMs() (int64, error)
```

`TimeoutMarkMs` is the record's anchor plus its window, saturating at `MaxInt64`. It shares `timeoutWindow` with `TimeoutDue`, so a vote is due exactly when `TimeoutDue` passes: the floor is at or past the mark. A record with no anchor returns `ErrTimeoutNotArmed` and is not registered. A record in the wrong status returns `ErrInvalidTimeoutReason`. `TimeoutFloorMs` is the block time `TimeoutDue` reads, or an error while it is unknown.

The mark carries no buffer. The race already votes at the mark, and a timeout transaction applies there. `TimeoutBuffer` becomes the schedule's `DriveSlack`: when the wall clock says the floor should have reached a mark, the floor gets 5s to arrive by heartbeat or traffic before the schedule pushes it. That keeps the race's push timing and drops the sweep's extra 5s.

Execution and refusal votes register with `MarkMs: 0`: a run first asks the session for that vote's deadline (`user.Session.OpenVoteDeadline`) and waits for it. Nothing queued is published before then, so a confirm and finish still ride on the next request's diff. A refusal whose verifiers return errors, while the schedule floor is still below the proof-close mark, chains a successor at that mark. Past the proof window the verifier votes yes without contacting the executor (see "How a verifier judges a refusal" below).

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
    Next    *Action   // with Done: the successor that takes the action's place
}

type Action struct {
    EscrowID     string
    Nonce        uint64
    Kind         Kind
    MarkMs       int64     // floor block time from which the vote may run; 0 is no floor gate
    NotBefore    time.Time // wall instant before which it does not run; zero is none
    Run          func(ctx context.Context) Result
    HoldRetries  bool      // hold the escrow until the action leaves, not only until its first try
    Tried        func()    // once: after the first Run that does not Wait, or when it leaves untried
    Settled      func()    // once: when the action leaves
    NoLongerOwed func()    // once: when neither this process nor the next will run the action again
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

**Lock.** The schedule's lock is a leaf. It calls nothing while it holds it, so a session may call it under the session's own lock. `Run` and `Drive` run on goroutines the schedule starts, or on the `Flush` caller's. `Tried`, `Settled`, `NoLongerOwed`, and `Hold` run in order on one callback goroutine, never on the caller's stack. `Hold` and the callbacks must not take the escrow's finalize lock, because `Flush` waits for them while its caller holds it.

**Lanes.** Each escrow has a lane: its floor, a heap of actions ordered by mark, and its `Drive` and `Hold`. `Register` for an escrow without a lane returns false and calls nothing. `FloorMoved` pops that lane's crossed actions only, oldest first. A floor of zero or less is unknown, and nothing crosses.

**Running.** A crossed action whose `NotBefore` and retry time have passed waits in one ready heap: first attempts before retries, then oldest mark. Up to `Limit()` run at once, each on its own goroutine. Votes on different nonces of one escrow can run together. They share its [finalize lock](../registry/README.md#votes). A queued or active `Finalize` or `SweepBeforeFinalize` blocks new shares. One timer is set to the earliest wall gate, retry, or floor push.

**Claims.** `Claim(escrow, nonce)` keeps every action of that nonce from starting until the returned release is called. A crossed action waits beside the heaps, still holding its escrow, and joins the ready heap on the last release. Claims nest and release is idempotent. Claims live on the schedule, not on a lane, so a claim taken before the session registers still applies. `Flush` and `Stop` ignore claims, as `SweepBeforeFinalize` ignores the grace today.

**Outcomes.**

- `Done` drops the action and calls `NoLongerOwed`, `Tried` and `Settled`. With a successor in `Next` the entry stays: the successor takes the action's place with the callbacks still owed.
- `Retry` calls `Tried` and runs it again at `RetryAt`, or `DriveEvery` from now.
- `Wait` keeps it untried. With a `RetryAt` it runs again then. Without one it runs after the floor moves past what the schedule last saw.

**Replacing.** `Register` with the same escrow, nonce, and kind replaces the action and keeps the callbacks of the one it replaced. While that action runs, the replacement waits and runs after it, never beside it. `Cancel` while it runs calls the callbacks at once and ignores the result. `Handoff(from, to)` drops the action of kind `from`, calls its `NoLongerOwed`, and carries its uncalled `Tried` and `Settled` to `to`. It is the refusal that became an execution: whoever waits on the vote owed for that nonce keeps waiting, and the hold does not lapse. If a refusal is still running, its replacement execution waits in the schedule until the refusal returns, without occupying another posting slot.

**Floor push.** A lane with a mark ahead and a known floor is pushed at `observedAt + (mark − floor) + DriveSlack`, then no sooner than `DriveEvery` (one heightsync block time) after the last push. At most one push per lane runs at a time. A quiet session therefore gets one push per mark, not one per nonce.

**Hold.** The lane holds its escrow while any action waits for its first try, or has `HoldRetries`. `Wait` and a claim are not tries. Hold changes are merged on the callback goroutine, so a release and a new hold in quick succession may stay one hold. The registry takes the hold again after the escrow is published, because a hold taken while it is still opening finds nothing to hold.

**Flush.** `Flush(ctx, escrow, limit)` runs one escrow's crossed actions, ignoring retry delays and claims but honoring `NotBefore`, on the caller's goroutine, each once, at most `limit` of them. `SweepBeforeFinalize` takes the whole finalize lock before calling `Flush`. The schedule waits for running actions on that lane to return. Each synchronous `Run` sees `Flushing(ctx)` and skips `TryShare`. Unless the context ends, `Flush` waits for callbacks before returning so settlement sees the current hold. `failed` counts `Retry` outcomes; a closed or unvoteable nonce is not a failure.

**Stop and Close.** `Stop` runs every crossed action whose `NotBefore` has passed, ignoring retry delays and claims, never retrying. It drops everything else, waits for running votes, pushes, and callbacks until `ctx` ends, and gives back every hold. `Register` returns false after it. `Close(escrow)` drops that lane's actions and gives back its hold.

---

## One vote

`Session.TimeoutReady(ctx, nonce, kind)` is one pass of `WaitTimeoutDeadline` with no sleep:

1. A closed nonce, a reached nonce cap, or an unarmed record is a skip.
2. A queued finish is published. If it closes the nonce, that is a skip.
3. For a refusal, a queued confirm for that nonce is published. If the record is then `Started`, the refusal is a skip: the confirm hands it off (see [Who registers what](#who-registers-what)).
4. Otherwise the vote is ready. The floor mark is not waited on here: the run waits on the session's own deadline (`OpenVoteDeadline`) before it asks.

`WaitTimeoutDeadline` becomes a loop over `TimeoutReady` with its current sleep and push, so hosts and tests keep today's behavior.

A schedule `Run` is built by the registry, which owns the session and the escrow. It is `TimeoutReady` then `VoteTimeout`, plus the registry's checks:

| Seen in `Run` | Outcome |
| --- | --- |
| Skip from `TimeoutReady` | `Done` |
| Chain max nonce unknown | `Wait` with `RetryAt` one tick ahead. Not a try, the hold stays |
| `Finalize` or `SweepBeforeFinalize` waits for or holds the lock outside `Flushing(ctx)` | `TryShare` fails. The vote returns `Wait` with `RetryAt` one retry interval ahead (`Registry.retryEvery`) |
| Session left the active phase | `Done` |
| Applied | `Done`, `Applied` |
| `needsWait` from `VoteTimeout` on a record still `Pending` (the session's deadline is ahead of the mark) | `Wait` with `RetryAt` at that deadline, at least one tick ahead |
| `needsWait` from `VoteTimeout` (a receipt started the record) | `Done` for the refusal. The confirm's `Handoff` already registered the execution |
| `confirmed_before_vote` | `Wait` with `RetryAt`: the confirm is published and the hand-off follows |
| Unvoteable | Not registered. A `Run` that still sees it returns `Done` and is not retried |
| Execution vote failed | `Retry` at 15s, then 30s; the third failure (`voteRoundLimit`) is `Done` and reported as given up |
| The caller's context ended during the refusal round | `Wait` with `RetryAt` one `DriveEvery` ahead. Not a round, the vote is still owed |
| Refusal judged and not applied, wall clock | `Done`. The book is paid |
| Refusal short of weight, header clock | `Retry` at 30s, then 60s. A feed that has not caught up is not the group's answer |
| Recovery closed the nonce, no error | `Done`, reported skipped. The book is paid |
| Refusal whose verifiers returned errors, escrow present | `Retry` at 30s, then 60s. The third failure chains a successor at `RefusalProofMarkMs` when the schedule floor is still below it, and the hold stays. The successor votes once the proof window closes, and the book is paid when it ends. If the floor is already at that mark, the third failure is `Done`, reports the give-up and pays the book |
| Refusal, escrow gone | `Done` |

The retry counter lives in the `Run` closure. A restart forgets it, so a vote resumed by the next process gets `voteRoundLimit` rounds again.

**How a verifier judges a refusal.** A verifier votes no only on evidence that the executor started: a verified `ConfirmStart` it already holds, or a receipt the executor returns to the challenge. Every other outcome of the challenge is a yes: no answer at all, an answer without a receipt, and any HTTP or RPC error the executor answers with, including 404, 500, 503 `storage_busy`, and an answer over the decode limit (a receipt is small, so an executor that follows the protocol never sends one that large). A lagging executor is still brought up to date and challenged again while its tip moves, as before. The default refusal deadline is 10 seconds (`DefaultRefusalTimeoutSeconds`). One probe waits 10 seconds (`RefusalQueryTimeout`), and the receipt call has that same cap. A `SessionHead` or a receipt that never arrives, and a connection or response timeout on the way to the executor, are the executor's absence: the verifier votes yes on that round. Past `RefusalProofClosed` the verifier votes yes without contacting the executor.

**What the ledger hears.** The schedule's votes report to the same recorder the engine's do (`registry.SetVoteReport`, bound in `app/compose.go`; `app/observers.go`, `scheduledVoteEvent`): `started` on the first round, then `skipped` when the record no longer takes the vote, or `failed` when the group answered no or every round failed. A vote that used every round is an Error line, "timeout vote gave up after its last round", with its rounds; one the group answered no stays the Warn "timeout vote failed". An applied vote reports nothing of its own: the timeout in the composed diff settles the nonce (`accounting`, `RecordAppliedTimeout`), and a later report never replaces that applied outcome. So every scheduled vote ends final in the ledger, `unfinished_refused` or `unfinished_execution` with its outcome, and none stays in flight. A restart restores an unfinished nonce as `abandoned_by_restart`; the resumed vote reports again and its outcome replaces that.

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

- `Pending`: a refusal with the prompt, `HoldRetries`, `Tried` for the group's held finishes and held winners, `Settled` for the race registration, and `NoLongerOwed` for the book. The book is written for every such nonce, including one with a receipt whose confirm has not applied. Today that nonce gets an execution wait that `WaitTimeoutDeadline` turns into a refusal, and it is not in the book.
- `Started`: an execution action with the same `Tried`, and with `Tried` also releasing the race registration. It replaces the session's action for that nonce and keeps its callbacks. An execution retry does not hold the escrow, as the sweep's backoff does not today.

A refusal that becomes `Started` while it waits is handed off by the confirm. Its `NoLongerOwed` pays the book at the hand-off; its `Tried` and `Settled` fire with the execution vote, which is when the race fires them today.

**Callbacks of an action that leaves early.** `Cancel` and `Close` call all three; a vote the group accepts closes its own nonce, so `Cancel` reaches it while it runs, and calls `NoLongerOwed` during a stop too. `Handoff` calls `NoLongerOwed` for the action it drops, because the refusal's prompt is not read again. `Stop` calls `Tried` and `Settled` for what it drops and leaves `NoLongerOwed` uncalled: the next process still owes that vote.

**Owed-vote book.** The race writes a refusal into the book before it registers it, so a vote that ends at once finds its row, and the refusal's `NoLongerOwed` pays the book. Where the record turned `Started` in between, the poster registers the execution and pays the book; a vote the schedule does not take is paid by the race. A round its caller's context cut short is `Wait`, not a failure, so the vote stays registered and owed. `ReplayOwedVotes` keeps today's rule: a saved refusal is owed again only where `Targets.Target` holds its escrow, which means the escrow is registered and its session, and so its lane, is open. It registers the refusal with its prompt and `HoldRetries`, and the replay's race registration keeps holding that target until the action settles. Where the target is not held, or `Register` returns false, the book is paid and the vote dropped, as today. `Stop` drops an unposted refusal without paying the book, so the next boot registers it again.

**What the race does not post.** A `Pending` nonce that `TimeoutPlan` skips (a phase abort) is not registered, as nobody votes it today. A `Started` nonce it skips keeps the session's execution action, which starts when the claim is released. That is the vote the sweep was posting after the grace. A miss claim stays on `settleQueue` and leaves the execution action registered. If the claim closes the nonce, the close cancels the action. If not, the action is still there.

**Process stop.** The engine stops admitting races and waits for running races to register their votes and release their claims. Then the schedule stops: due votes post once, the rest drop, and every `Tried` and `Settled` runs, which releases the race registrations. The `NoLongerOwed` of a vote it drops does not run. Sessions close last.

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
| Receipt applies before the refusal mark | The wait loops into execution | `Handoff(refused, execution)` pays the book and keeps `Tried`, `Settled` and the hold |
| Receipt applies while the refusal `Run` is in flight | `needsWait`, the race waits for execution | `Handoff` pays the book and registers execution at once. It runs only after the refusal returns, and the schedule ignores the refusal result |
| Refusal with a queued confirm | `confirmed_before_vote`, retried as a failed refusal | `TimeoutReady` publishes the confirm, then the hand-off |
| Refusal failed, unjudged or not `ErrTimeoutNotApplied`, escrow present | Retried at 30s, 60s, 120s, 240s | Silence and a connection or response timeout vote yes on the first round. Other collection failures `Retry` at 30s, then 60s; the third round chains a successor while the floor is below the proof-close mark, and gives up once the floor is there. A short vote retries only on the header clock; on the wall clock it is final |
| Refusal judged and not applied | Book paid, no retry | `Done`, book paid |
| Refusal, escrow gone | No retry | `Done` |
| Refusal unvoteable | Skipped once | Not registered. Reported `skipped`. A replay pays the book |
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
| Execution vote unvoteable | Sweep skips it forever | Not registered. Reported `skipped` |
| Miss claim | `settleQueue` calls `HandleErrorMiss` | Unchanged. The execution action stays; the close cancels it |
| Restart, record `Started` | `adoptRecoveredNonces`, then the sweep at mark + 5s | Session open registers a voteable record at its mark. No race, no claim |
| Restart after a failed execution vote | Backoff forgotten, tried again | Backoff forgotten, registered again at open |
| `Stop` before an execution mark | Left for the next boot's sweep | Dropped, the next boot's session open registers it |
| Record `Finished` or `TimedOut` | Not selected | Not registered |
| Nonce cap reached | Sweep and vote skip | `TimeoutReady` skip, `Done` |
| Chain max nonce unknown | Sweep selects nothing | `Wait` with a retry time, hold kept |
| `Finalize` or `SweepBeforeFinalize` waits for or holds the lock | The sweep skips a busy escrow | A failed `TryShare` returns `Wait` with a retry time. Synchronous votes in `Flush` use the sweep's exclusive lock |
| Settlement about to finalize | `SweepBeforeFinalize`, no grace, backoff ignored | `Flush`, retry delays and claims ignored, `BudgetPerTick` per pass |
| Settlement rehydrates a session | Sweep finds its records on the next tick | Session open registers them before `Flush` runs |
| Escrow retired while a vote waits for its first try | The race registration or the sweep hold keeps it draining | The lane hold keeps it draining; the vote posts from the open lane |
| Escrow retired between execution retries | The session closes; the pre-finalize sweep on the rehydrated session votes it | The lane closes; the rehydrated session registers it again and `Flush` votes it |
| Session left the active phase | Sweep returns | `Done` |
| Ordinary settlement while a vote is owed | Race registration or sweep hold makes it busy | Race registration, or the lane hold until the first try |
| Forced settle | May finalize a `Started` nonce unvoted, at full reserve | Unchanged. `Flush` is the last chance |
| 15s tick | Lifecycle, then the sweep | Lifecycle only |
