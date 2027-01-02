# `warmup` — teaching a new escrow to its own group

The `warmup` package teaches a newly published escrow to its own group of hosts before real requests reach it. Read this before you change what happens between publishing an escrow and routing to it.

An escrow is published to the chain before its hosts know it exists. Without a probe, the first real request pays that discovery one host at a time.

## What it owns

- **`Prober`** — on publication, spends one nonce on a probe so every host in the group learns the escrow and catches up on its diff chain. Built only when `warm_new_escrows` is on, and `nil` otherwise. It skips an escrow that holds an inference, live or sealed (`warmup.go`, `holdsInferences`). A spent nonce alone does not skip it: a `v7` escrow spends nonces building its floor before its first inference.
- **`Voter`** (`settle.go`) — the vote on a nonce the gateway committed outside the scheduler's serving path, shared with [`shadow`](../shadow/README.md), whose probes are settled the same way.
- **`VotePacer`** (`pace.go`) — the rate at which a shadow probe's vote rounds start. See "Vote pacing".
- **The settlement of that nonce** (`settle.go`). The probe's nonce is committed outside the scheduler, so nothing else would ever settle it: the escrow would pay the reserve and the host would escape the miss. A refused probe votes its own timeout. A vote the poster hands back as deferred waits for the poster's `VoteDeadline` on this goroutine and settles again (`Voter.Settle`), and a nonce no round can pass is skipped as unvoteable. The shadow runner's failed probes are not settled on a goroutine: `Voter.Owe` holds each in an `engine.VoteQueue` (see "Owed votes"). The warmup's twenty-minute budget bounds only the wait for the group, the seed, the floor and the probe; the vote waits for its own deadline, which for an execution timeout lies past the budget, and ends only with that deadline or the gateway's shutdown. The escrow stays held for as long as the vote is owed, as a race's does. Whatever the probe's answer, the warmup then arms the session's quiet settle, as a released dispatch does: a fresh escrow may take no request for minutes and a reserve none at all, and without it the probe's receipt and Finish wait for retirement while the hosts hold the inference open.

**The probe's vote survives a restart.** The probe is written into the owed-vote book with its prompt as soon as its nonce is committed, and paid out once it is served or its vote is posted (`settle.go`, `owe`, `paid`). A probe the gateway stopped on, during the send or while its vote waited, stays in the book, and the next process replays it as a race's owed refusal ([`docs/race.md`](../docs/race.md), "Owed refusal votes across a restart"). A [`shadow`](../shadow/README.md) probe keeps its vote the same way once it fails.

## Vote pacing

A failed probe is voted as a timeout, and each vote round asks every other verifier of the group for one `VerifyTimeout`. Every round costs the same whether or not it reaches the threshold, so the rate of rounds is the rate of failed probes, and a shadow host that stops answering turns each probe that reaches it into a round. A verifier grants this gateway a per-peer budget of weighted messages, and a `VerifyTimeout` spends part of it that the gateway's chats to the same host would otherwise use.

- **Rounds start at a bounded rate.** The `VotePacer` is one token bucket for the process, `VoteRoundsPerSecond` rounds a second with a burst of `VoteRoundBurst`, so while the backlog stays within `VoteMaxWait` no verifier is asked for more than the burst plus one second of that rate from shadow probes in any second, whichever shadow host failed. `VoteRoundsPerSecond` is 10, `VoteRoundBurst` 20 and `VoteMaxWait` 2 minutes. Only the shadow runner's voter has one; the warmup's own probe votes once per escrow and is not paced.
- **The pacer sits between the wait and the vote.** A step carrying `Pace` waits for the record's own deadline first (`WaitTimeoutDeadline`), then takes a round from the pacer, then votes (`VoteTimeout`), as a step without the pacer does less the pacing. A wait of half an hour for an execution timeout holds no pacing slot.
- **A delayed vote is still accepted.** The protocol refuses a vote that is too early and never one that is late (`docs/race.md`, "The timeout-vote queue"), so a round that waits for its slot is voted as it would have been: the nonce is voted, the host's miss is recorded when the vote reaches the threshold, and no nonce is spent, skipped or burned for it. What the wait costs is the escrow's vote hold, which lasts as long.
- **The wait is bounded by `VoteMaxWait`.** A round whose slot lies further out than that gives its slot back and starts at once, as without a pacer. So a backlog never holds a round longer than `VoteMaxWait`, nothing is dropped, and a load that stays above `VoteRoundsPerSecond` for longer than the bound is let through at the load's own rate: the bound limits bursts and the backlog they leave, not a load that is permanent.
- **A pacer that waits holds a goroutine only while a round is due.** A vote waits for its deadline in the queue ("Owed votes"), and the round that reaches its deadline then waits for the pacer on the queue's goroutine, at most `VoteMaxWait`.

## Owed votes

A failed shadow probe's vote is owed for as long as its deadline lies away: a refused round ends about two minutes after the failure, and a round that recovered a receipt waits for the execution deadline, half an hour at the chain default. `Voter.Owe` holds each owed vote as a record in an `engine.VoteQueue`, the timer-driven queue the engine keeps for a race's votes, instead of a goroutine asleep until the deadline.

- **One record per vote, no goroutine while it waits.** The record holds the poster, the params the nonce was committed with, the step and the caller's `done`. The probe goroutine returns once its result is reported. The queue asks the poster's `VoteDeadline` again when its timer fires, runs one `SettleTimeout` round, and puts a deferred vote back at the poster's new deadline, so a refused round that recovered a receipt is voted again as an execution round, once.
- **The prompt is dropped when a round moves the vote to execution.** A refused vote sends the prompt to the verifiers; an execution vote never reads it. When a deferred round reports it now waits for an execution round, the record resolves its poster again with no prompt and drops the params' own. A vote whose host confirmed before its first round runs none until the execution deadline, so it keeps the prompt until it ends.
- **`done` runs exactly once.** It runs when the vote has its outcome, when no poster could be resolved, when the nonce is unvoteable, and when the wake context ends. A vote still queued when the wake context ends is finished at once with the context's error and posts no round, as `Settle` does when its wait is cut.
- **A shadow vote gets one attempt, by design.** A round that is not deferred ends the vote even when it failed, for example because the verifiers could not be reached: `done` runs and the shadow runner marks the vote paid. A race's refusal vote is retried; a shadow probe's is not. A vote cut by shutdown is the exception and stays in the owed-vote book.
- **The queue never limits how many rounds run at once.** The pacer spaces them; the shadow runner's cap on owed votes (`shadow/README.md`, "The cap on owed votes") bounds how many exist.
- **The warmup's own probe votes through `Settle`.** It votes once per escrow, so it waits on its own goroutine.

## What it does not own

It is not a health check and not a scheduler. It runs once per escrow, on publication.

## Boundaries

- **`Stop` ends the warmup with the process.** It cancels the probes in flight, waits for them, and refuses later publications. The shutdown calls it in the escrow-lifecycle step, so a probe cut by a restart still reaches the ledger and the owed-vote book before either closes.
- **The warmup writes no line.** Its transitions — no nonce to spend, warmed, the ledger refusing the escrow, its own vote — are narrated through `SetNarrator`, bound to the journal by `app/routing.go` beside `Serve` in `newRouting`. The journal omits a nil error and writes a failed vote at Warn. A probe the book refuses is written by the journal (`renderProbeRefused`) from the error `nonces.Recorder.RecordProbe` returns.
- **Both dependencies bind after construction.** The registry exists only after the warmup it publishes to, and the vote path only after the sessions the race shares with it — hence `Serve` and `Settle` rather than constructor arguments. `Settle` also binds `Probes`, the journal through which the probe's nonce reaches the ledger, and the owed-vote book.
- **The probe's nonce is the gateway's own work, not a user's.** The ledger records it under its own terminal so it lands on neither side of a serving ratio.
- **The probe's timeout kind is read from the receipt, the way the engine reads it.** A host that receipts and then hangs outlives `probeTimeout`, so the send errors and its reply never arrives; the receipt is therefore taken as it arrives. A kind fixed at `refused` files the expensive failure as the cheap one.
- **The escrow is opened in the ledger here, not left to the sweep.** The sweep opens escrows on its own schedule, which has not necessarily run yet — and this nonce is spent on a just-published escrow. An attempt the ledger refuses would lose the terminal that keeps the gateway's own nonce out of the host's record. The open is a direct write, so it lands before the probe, which reaches the ledger through the journal.
- **It opens nothing before the chain has named an epoch.** The snapshot carries `EpochIndex` 0 until the observer's first successful read, and `Book.OpenEscrow` pins the first epoch it is given for the escrow's life — so an escrow opened at 0 is invisible to every epoch-scoped query and cannot be cleared, because the admin reset route refuses epoch 0. A probe that skips the open loses its own terminal for that one nonce, which is the smaller loss. The escrow is opened by the sweep once the chain answers ([`nonces/README.md`](../nonces/README.md), "The judgements it does make").
- **`EscrowPublished` is announced under the registry's lock**, so it must return without doing work.

## Read next

- [`docs/escrows.md`](../docs/escrows.md) — where publication sits in the escrow's life.
