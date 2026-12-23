# Escrows

An escrow is a funded account on chain that pays for inference. Every nonce the gateway spends is drawn from one, so an escrow's lifecycle is where the gateway's money lives: it is created ahead of need, rotated around epoch switches, retired when it empties, and settled once — after which nothing can ever settle it again.

Owned by [`escrow/`](../escrow/) (the lifecycle) and [`registry/`](../registry/) (which escrows are routable right now). The two are separate: the registry answers "can a request use this escrow", the manager answers "should this escrow exist at all".

## The one invariant everything else protects

**The row is the key.** `devshards.private_key_env` names the environment variable holding the only signing key that can settle that escrow. Nothing else on the machine records it. Delete the row before the settlement lands and the escrow's balance is stranded on chain permanently.

Every ordering rule below follows from that:

| Rule | Where |
| --- | --- |
| the row is written **before** the create transaction is broadcast | `commitments.go`, `createFor` → `onPrepared` |
| retirement with settlement off **parks**, it does not delete | `settlement.go`, `retire` |
| the row is deleted only after a settlement is confirmed | `settlement.go`, `deleteSettled` |
| an escrow is taken out of routing before it is settled | `settlement.go`, `settle` → `park` |

## The states a row can be in

The state is not a column; it is the combination of four:

| `active` | `settlement_pending` | `settle_tx_hash` | Means |
| --- | --- | --- | --- |
| true | false | `""` | serving |
| false | true | `""` | parked: out of routing, waiting to settle |
| false | true | set | settled, broadcast not yet confirmed |
| row deleted | — | — | settled and confirmed; the escrow is finished |
| false | false | `""` | deactivated by hand, or gone from chain (`gone_from_chain` set) |

A deleted row leaves nothing for `escrows_json` to recognise, so the boot seed writes a settled escrow back as serving; publication reads the chain, refuses to open an escrow it reports settled and deletes the row again ([`operations.md`](./operations.md), "Boot", steps 4 and 5).

*Starved*, *full* and *idle* are not states of a row: `liquidity.Classify` computes them from the escrow's money each tick and nothing stores them (see [`liquidity/README.md`](../liquidity/README.md), "Flags"). A starved escrow stays serving and routing spends it first on requests it can afford; only a nonce cap, a planned retire or the settlement deadline takes a row out of service.

`rotation_role` (`regular` / `temp`) and `rotation_epoch` say which set the escrow belongs to — a regular is labelled with the latest epoch, a temp with the epoch it bridges into, the effective epoch plus one; `route_prefix` is the URL path this escrow's hosts serve on, falling back to the gateway's own prefix when empty.

`chain_epoch` and `amount` are what the chain stamped on the escrow and locked for it, 0 until read; `gone_from_chain` marks a row the chain confirmed it no longer holds. None of the three is a state: no upsert writes them (`store/README.md`, "The devshard registry"). The tick reads the first two lazily, sixteen unresolved rows a tick, each tick starting after the last row the previous one read so a row that never resolves cannot starve the rest; a row's first failed read is narrated once (`escrow chain epoch and amount unresolved`). A create reads them as soon as its row is registered (`escrow/chain_facts.go`; see [`escrow/README.md`](../escrow/README.md), "Chain epochs and amounts").

`committed` below is the commitment row of a create not yet resolved; every other state is the devshard row the create produced.

```mermaid
stateDiagram-v2
    [*] --> committed: commitment written, then create tx sent
    committed --> serving: create lands, devshard row written (createFor, or reconcile later)
    committed --> [*]: tx can no longer land
    serving --> parked: planned retire / nonce cap / settlement deadline
    serving --> inactive: gone from chain, or Deactivate
    inactive --> serving: Activate, or re-registration as active
    parked --> broadcast: settle tx sent
    broadcast --> [*]: confirmed, row deleted
    broadcast --> parked: rejected, or past its TTL
```

## The tick

`escrow/manager.go`, `runTick`. The escrow manager does all lifecycle work on one tick, every **15 s** (`TickInterval`), single-threaded per process apart from the settlement and the timeout sweep it starts off the tick. A taken reserve also wakes the tick at once rather than at the next 15 s (`escrow/reserve.go`, `OnReserveTaken`).

The tick has thirteen steps in a fixed order, listed with the reason for each in [`escrow/README.md`](../escrow/README.md), "The tick". Two properties of that order matter outside the package:

- **Steps 1 to 11 run whatever `rotation.enabled` says**, because each is about an escrow that already exists: crash recovery (`reconcile`), the chain facts a money deadline reads, the settlement deadline, settlement, the missing-escrow check, the timeout sweep and the depletion marks are not rotation features. Only the bridge step, or outside its window the retirement of surplus reserves, is skipped when the toggle is off.
- **One failure does not stop the tick.** Steps 1–12 return their errors into an `errors.Join`; one failing model or escrow never stops the others. Step 13, the funding planner, returns only what executing a plan failed at: a failed read is narrated as `FundingPlanFailed` and never fails the tick. `Stop()` cancels the context and waits for the tick in flight, so shutdown never races a half-finished rotation.

### Votes

The schedule posts execution and refusal votes at their mark. A tick does not select them. `timeout_sweep.grace_seconds` stays readable and is ignored: a log line says so when it is set. The lane holds an escrow while a vote waits for its first try, so a retirement cannot close the session mid-vote, and the escrow reports `IsBusy` meanwhile. The hold is not a request, so it never counts in `ActiveUsers` and never moves the escrow's load score (`registry/views.go`, `Registry.holdForSweep`).

Before `Finalize`, `SweepBeforeFinalize` waits for all shares of the escrow's [finalize lock](../registry/README.md#votes) to be released and flushes due votes and ready CPU poll steps under exclusive access, one budget per attempt (`registry/timeout_sweep.go`). `Finalize` then acquires the whole lock separately. An unforced settle that found the whole budget due and landed a vote returns `ErrDevshardBusy`, and so does one whose flush failed a vote, for `failedSweepRetryWindow` from the first failure (`escrow/settlement.go`, `sweepBeforeFinalize`).

`devshard_gateway_timeout_sweep_total` counts what each settle-time flush applied and failed to apply. See [`race.md`](./race.md), "The swept vote and the retried vote". The same schedule [polls CPU usage challenges](gateway-timeouts.md#cpu-usage-challenges) and can advance ready work in the sweep.

## Creating an escrow

`commitments.go`, `createFor`. Every create follows one rule: **no broadcast without durable intent.** The manager writes a commitment row (tx hash, model, role, epoch, created-at) before it broadcasts, and a failed write aborts the create. If the process dies after the broadcast, the commitment is the only trace, and it is enough: `reconcile` resolves it on a later tick by asking the chain what became of the transaction, inside a window of `commitmentReconcileGrace` = `chain.UnorderedTxTTL` (9 min) + 2 min of index lag. The signer is resolved by name from `model.private_key_env`; the key itself is never written anywhere.

Two refusals come before the commitment, and a create that fails on chain for insufficient funds is treated as the second. None of them opens the create breaker, so a raised `amount` or a topped-up wallet takes effect on the next tick:

- **The amount is below the creation floor.** The manager refuses a create whose `amount` cannot pay one full-context request of its model plus the chain's create fee. The floor is a minimum for creating an escrow, not a threshold that retires one. An operator's create answers 400.
- **The wallet cannot pay.** The chain client refuses a create when the signer's spendable `ngonka` is below `amount` plus the fee plus what this process's other in-flight creates on that signer have reserved, without writing a commitment or broadcasting. A create that still fails on chain for insufficient funds, or that CheckTx rejects for it, returns the same error, so the planner backs off. Reservations live in the process, so one signing key must belong to one gateway process.

The steps, how each refusal is priced and narrated, and the five outcomes of reconciling a commitment are in [`escrow/README.md`](../escrow/README.md), "Creating an escrow" and "Reconciling a commitment row".

### The create breaker

`breaker.go`. Per `(model, role)`: each failure raises the cooldown (1, 2, 4 ticks, capped at `maxCreateBreakerCooldownTicks` = 4), and `gated` burns one tick per call. Cooldowns are counted in **ticks, not seconds** — a stalled tick loop does not silently expire them.

A gated create returns `errCreateSuppressed`, which is not "nothing to do": the bridge reads it as a signal to take its degrade path (below) rather than retire escrows for replacements that were never created.

## Rotation: the epoch bridge

Around an epoch switch, hosts re-form and an escrow created under the old epoch stops being funded by the new one. The bridge covers that gap with **temp** escrows.

```mermaid
graph LR
    A["serving on<br/>regular escrows"] -->|"≤ PrePoCBlocks<br/>to the switch"| B["prepareBridge:<br/>create temp, retire regular"]
    B -->|"PoC over,<br/>requests unblocked"| C["the planner: create regulars for the spread,<br/>retire temps once it is met"]
    C --> A
```

`prepareBridge` runs whenever the switch is within `rotation.pre_poc_blocks` — a bridge half-built is worse than one built early. Inside that window the funding planner retires nothing but a nonce-capped escrow, and when the bridge's money runs short it creates temps and nothing else. Temps are retired only while requests are not blocked, so the retire is a no-op on a network that never bridged.

Six rules shape a bridge; the mechanics of each are in [`escrow/README.md`](../escrow/README.md), "The bridge across proof-of-compute":

- **Temps carry the epoch they bridge into.** `prepareBridge` labels and counts its temps by the effective epoch plus one (`escrow/epochs.go`, `bridgeLabel`), not by the latest epoch, which moves at PoC start while the window is still open. One window therefore funds one temp set, whether it crosses PoC start or a PoC longer than the window holds it entirely.
- **The bridge is capped at the model's room.** A model with `max_unsettled` set funds at most `max_unsettled` less every row the chain still holds for it and every open commitment (`escrow/budget.go`, `unsettledCount`; `escrow/rotation.go`, `bridgeRoom`). An open temp commitment for the bridge label counts toward `temp_count`, so an unconfirmed create is not bought again; it still counts as short for the partial-fill check, so the regulars keep serving until it lands.
- **The bridge is sized from the need.** The target per model is `max(temp_count, NeedEscrows)`, the planner's last `ceil(need / (amount − create fee − full cost))`, held to `max_unsettled − target_count − reserve_count` (never below `temp_count`) so the next epoch's regulars still fit. Temps beyond `temp_count` are best effort: once `temp_count` temps exist, an error that stops the fill does not start the degrade path, and only an error other than a declined create or a gated breaker is returned. See [`escrow/README.md`](../escrow/README.md), "The bridge across proof-of-compute".
- **A drained bridge is refilled.** The fill counts rows, so temps that have spent their money still meet `temp_count`. The funding planner keeps reading the model's money inside the window and funds its guard shortfall, held to `temp_count`, and its capacity shortfall as temps at the bridge label, at the planner's rate and within `max_unsettled − max(counted, temps + target_count + reserve_count)`: the room left once the temps, open temp commitments among them, and the next epoch's regulars and reserves are set aside. See [`funding/README.md`](../funding/README.md), "Inside the bridge window".
- **A bridge that cannot fill degrades instead of retiring.** A fill that ends with fewer temps at the bridge label than `temp_count` (no room, a model the network does not serve, or creates stopped part way) is `errBridgePartialFill`: `promoteRegularsToTemp` relabels the existing regulars to `temp` in place, so they keep serving and none is retired with nothing in its place. The relabel writes the role only (`SetDevshardRotationRole`), so a concurrent write to the same row is not clobbered. The error is written to `rotation_status.create_error` on every tick while the room stays short, and does not fail the tick.
- **After PoC the planner takes over.** Its spread shortfall funds the regular set the temps bridged to, and the old temps are retired once the spread is met, regulars first (`escrow/apply_plan.go`, `retireBridgedTemps`; [`escrow/README.md`](../escrow/README.md), "The funding planner").

Failures are recorded per model in `rotation_status` (`stage`, `epoch`, `create_error`, `completed`) and skipped, never aborted.

## Depletion

A depleted escrow is worse than a dead one: its in-flight count is low precisely because every request fails, so the load score **prefers** it. `OnBalanceExhausted` marks it (no I/O — the request path never reaches the chain), and the next tick drains the marks (`escrow/planned_lifecycle.go`, `drainPlannedMarks`). A nonce-cap mark retires the escrow through `retire`. A balance mark is dropped and counted in `devshard_gateway_planner_ignored_marks_total`, and the escrow keeps serving what it can pay. `markSpent` marks a serving escrow no request reached, by the same rule.

If the operator still offers a model no escrow can serve (`models` names it), `api/routes.go`'s `routableModel` answers `503` with `Retry-After` for that model, rather than the `400` a model nobody offers gets. Both reach only a caller the model's access tier admits; anyone else is refused `401` first.

## The reserve

Each model keeps `reserve_count` (default 1) full escrows in the `reserve` role that routing takes only when no regular escrow can pay for a request — the case a large prompt against evenly drained regulars hits, while each regular still covers the retirement floor — the model's context length as prompt bytes at four bytes per token — and a prompt runs denser in bytes than that estimate. The funding planner funds the reserves as standbys at the model's `amount`, never across the proof-of-compute bridge. The first request that takes one turns it into a regular escrow, and the tick it wakes promotes the row (`promoteTakenReserves`) before the planner reads the model. A reserve does not count toward `target_count` or the `full_context_slots` guarantee; a promoted one does. A reserve left over from an earlier epoch or past a lowered `reserve_count` is retired on the next tick outside the bridge (`retireSurplusReserves`). See [`escrow/README.md`](../escrow/README.md), "The reserve".

## The funding planner

The funding planner always runs and always executes: on every tick it reads each model's money (`liquidity`), plans creates and retires (`funding`), journals the decision, exports it and executes it. Only a nonce-cap mark retires an escrow outside the plan; the planner funds and retires every other escrow itself. See [`escrow/README.md`](../escrow/README.md), "The funding planner".

## Gone from chain

When the gateway publishes its escrows at start, a row the chain lacks is marked gone from chain and a row the chain holds as settled is deleted, as settlement would, so neither stays in the unsettled count (`app/devshards_publish.go`, `unservableDeactivation`).

`checker.go`. A host reporting an escrow absent only *marks* it; `TriggerEscrowCheck` confirms with the chain on the next tick. Only a confirmed not-found deactivates: a lookup error and a found escrow both leave it serving. **Ambiguity is never a reason to deactivate.**

Routing stops before the row is written, so a confirmed-absent escrow takes no further request even if the write fails. A confirmed absence also marks the row `gone_from_chain`, which takes it out of the `max_unsettled` count, out of the planner's parking and out of `settleOffTick`, even with `settlement_pending` still set: a gone escrow has nothing left to settle. Reactivating a row (`Activate`, or a re-registration with `active = 1`) clears the mark in the same write, so a row put back by hand and later parked counts and settles again (`store/devshards.go`, `SetDevshardActive`; `escrow/budget.go`, `goneFromChain`).

A row already out of service needs no host report: once its settle deadline has passed and the chain answers it no longer holds the escrow, the tick marks it the same way (`escrow/deadline.go`, `markPrunedPastDeadline`; [`escrow/README.md`](../escrow/README.md), "Settlement by deadline").

## Settlement and retirement

`settlement.go`. `settle` is the single path — operator (`Settle`), rotation (`retire`) and the tick (`settleOffTick`) all go through it, so they share the dedup, the ordering and the busy check.

```mermaid
graph TD
    S["settle(record)"] --> D{"another settle<br/>in flight?"}
    D -->|yes| IF["ErrSettlementInFlight"]
    D -->|no| P["park: inactive + pending, then Retire from routing"]
    P --> AS{"a settle tx<br/>already on chain?"}
    AS -->|"confirmed"| OK["done, caller deletes the row"]
    AS -->|"inside its TTL"| IF
    AS -->|"lookup failed"| ERR["error, row kept"]
    AS -->|"none, or rejected / expired (hash cleared)"| B{"requests or vote holds,<br/>and not forced?"}
    B -->|yes| BUSY["ErrDevshardBusy — drains, retried"]
    B -->|no| GC{"settled on chain, or absent<br/>past its pruning epoch?"}
    GC -->|yes| GONE["ErrEscrowPruned / ErrEscrowSettledOnChain,<br/>caller deletes the row"]
    GC -->|"no, absent too early, or lookup failed"| F["Finalize → BuildSettlement → save hash → broadcast → await commit"]
    F -->|failed| ERR
    F -->|committed| CLR["clear pending"]
    CLR --> OK
```

**Park comes before the reconciliation.** The caller deletes the row on success, and a row that is gone can no longer take the escrow out of routing — an escrow put back into service by hand would otherwise keep serving with nothing left to un-publish it.

For the same reason `Activate`, a registration (`register`, `POST /v1/admin/devshards`) and an import (`ImportDevshard`, `POST /v1/admin/devshards/import`) refuse a row that is parked or carries a settle hash (`ErrDevshardNotActivatable`, HTTP 409): serving from it again spends nonces the settlement does not account for. The refusal is part of the write itself (`store.ActivateDevshardUnlessParked`, `store.UpsertDevshardUnlessParked`), and the escrow is published through a registry `Listing` taken before that write: a park that lands before the write is refused by it, and one that lands after it retires the escrow, which the listing records even while the session is still opening, so the escrow is never left routable ([`registry/README.md`](../registry/README.md), "Publishing, retiring and draining").

**`alreadySettled`** decides whether a previous broadcast counts, using the hash and the `settle_tx_at` stamp:

| Chain says | Conclusion |
| --- | --- |
| committed and succeeded | settled; reconcile and let the caller drop the row |
| not found, inside the TTL | still landing — `ErrSettlementInFlight`, do not rebroadcast |
| not found, past the TTL | clear the hash; a fresh transaction is right |
| committed and rejected | clear the hash; retry |
| endpoint unreachable | fail the tick — not an answer |

A row with a settle hash and no `settle_tx_at` stamp counts as **past** the window — the opposite default from the create path: keeping a stale commitment costs a row, keeping a stale settle hash costs an escrow that is never settled at all. Rebroadcasting one that was still landing costs a fee once, and the stamp that write leaves governs every tick after it.

**Deferred, not failed.** `ErrDevshardBusy` and `ErrSettlementInFlight` both mean "not yet": the next tick retries. An escrow stays busy for as long as a race still owes it a timeout vote, not only while its requests run, because a race holds its escrow until its votes are posted: a refused vote that failed is retried for up to about seven and a half minutes, and an execution vote falls due half an hour after the work was confirmed, so a retired escrow can wait that long before its settle runs outside its margin, while inside the margin the settle is forced through. Each deferred tick parks the row again, which is a no-op on a parked row and is not narrated a second time (`escrow/settlement.go`, `parkNarrationOf`). `deferredRetire` filters both errors out of rotation's error set, so an ordinary bridge does not report an error for every escrow that happened to be draining. A started nonce still unresolved in the completion journal reads the same way: `Registry.Finalize` wraps `user.ErrInferenceCompletionPending` as `ErrDevshardBusy`, because the refusal comes from the session and not from the busy check. A forced settle does not take that path: `Registry.FinalizeForced` detaches the journal for its finalize, so inside the margin the settle is never deferred on the journal ([operations.md](./operations.md), "The completion journal").

**With `rotation.settlement_enabled` off**, `retire` only parks. The row survives, carrying the key name, and `settleOffTick` picks it up the moment settlement is switched on, or once its chain epoch is over while previous-epoch settlement is on (below).

`settleOffTick` walks the parked rows in deadline order: a passed deadline first, then the earliest settle-by height, rows with no deadline last, ties by escrow id. The tick picks its rows first, then settles each in its own goroutine, and leaves a row any settle already has in flight, an operator's included, to that settle. A row inside its settlement margin is settled with force, which crosses the busy check, and does not count against the budget. The other rows settle at most `pendingSettleBudget` = 4 at once, the ones still settling from earlier ticks counted, and rows inside the margin at most `urgentSettleBudget` = 8 at once, so a backlog drains without one stalled finalize holding the rest.

Settle transactions are unordered, so settles signed by the same key do not contend for a sequence. A row a finished settle already dropped is settled, not failed, so a tick working from an older list reports nothing for it.

**Per model.** A model's own `settlement_enabled` in `rotation.models_json` overrides the global toggle for that model's escrows, both ways; a model that sets nothing, or an escrow whose model is not in the list, follows the global toggle (`models.go`, `settlementPolicy`). `retire` and `settleOffTick` read it; an admin settle ignores it, since an operator asked for that one. The list is read whatever `rotation.enabled` says, and a list that does not parse leaves every model on the global toggle.

**Previous-epoch settlement.** `rotation.previous_epoch_settlement_enabled`, and a model's own `previous_epoch_settlement_enabled` over it, settle an escrow only once its chain epoch E is over, never in E itself. With it on and `settlement_enabled` off, `retire` still only parks; from the switch into E+1 `settleOffTick` settles that parked row under its usual budget, and the deadline pass parks a still-serving row inside its margin and settles it, as it does with settlement on (`settlementPolicy.settles`).

The epoch is over only when it is provably so (`ownEpochOver`, `epochs.go`): the effective epoch's lower bound (the latest less one while the effective epoch is unknown) must exceed the chain epoch's upper bound (the label while the chain epoch is unresolved). The two flags resolve model over global each on its own, so a model's `settlement_enabled: false` does not turn off a global previous-epoch flag; set the model's `previous_epoch_settlement_enabled: false` as well to keep it unsettled. With `settlement_enabled` on it changes nothing.

**An escrow the chain has pruned.** The chain deletes an escrow `DevshardPruningThreshold` epochs after the one that funded it, distributing an unsettled one's amount across the group (`inference-chain/x/inference/keeper/pruning.go`), so a row parked past that has nothing left to settle and every attempt would fail on `escrow N not found`. After the busy check and before `Finalize`, `settle` asks the chain for the escrow (`endedOnChain`); only an answer that it is absent counts, and a failed query lets the settle go on.

Absent counts only once the row's resolved `chain_epoch` is `DevshardPruningThreshold` epochs behind the effective epoch, the same test that passes the settlement deadline, read on the effective epoch's floor — the latest less one while the effective epoch is unknown — because the deadline's own fallback to the latest reads one epoch ahead during PoC (`prunableOnChain`, `effectiveEpochFloor`): before that, a node behind the escrow's create height answers absent too, and dropping the row would lose the only key that can settle a live escrow, which the chain then splits across the group. A row whose `chain_epoch` is unresolved is judged on its label instead, the latest epoch the chain can have funded it in, never on the label less one that the settlement deadline reads: the lower bound would take an escrow as pruned an epoch before the chain may have pruned it. Without that, a row the chain pruned before its epoch was resolved would be retried every tick and count against `MaxUnsettled` for good. A row with neither is never taken as pruned. Absent too early, the settle goes on as for a failed query, and a broadcast the chain rejects keeps the row for the next tick.

An absent escrow past that epoch returns `ErrEscrowPruned` and the row is dropped (`settleAndDrop`): the tick moves on silently, and the admin settle answers 410 Gone. An escrow the chain reports present but `Settled` is the same case (`endedOnChain`, `ErrEscrowSettledOnChain`): its settlement already landed, from this gateway's lost record or anyone else's, so it is dropped without a second finalize or broadcast. An escrow check that finds a serving escrow settled parks it (`TriggerEscrowCheck`), which takes it out of routing and leaves its row to that drop.

## Settlement by deadline

`escrow/deadline.go`. The chain settles an escrow only while the effective epoch is the epoch it stamped, E, or E+1; at E+2 it prunes the escrow and splits its whole amount across the group (`inference-chain/x/inference/keeper/msg_server_settle_devshard_escrow.go`, `devshard_pruning.go`). The money deadline therefore reads the row's `chain_epoch`, never its `rotation_epoch`: the label is the latest epoch at create time, one ahead of the chain's during PoC, so a deadline read from it is one epoch late. While `chain_epoch` is unresolved the label less one stands in, and while the snapshot's effective epoch is unknown the latest stands in, so either guess alone reads a deadline early, never late. The one double fault reads it late: an effective epoch unknown during PoC labels the temp N+2, and if its `chain_epoch` is also still unresolved the deadline reads the label less one, N+1, one epoch late, until lazy resolution fills `chain_epoch` (within minutes).

At effective E+1 the escrow must settle before the switch into E+2. Once the chain height is within `rotation.settle_margin_blocks` (600) of that switch, or the deadline has passed, `parkAtDeadline` acts on every tick, whatever `rotation.enabled` says and whether the model is still configured. It parks a row its model's settlement policy settles (`escrow parked at its settlement deadline`), so that `settleOffTick` settles it, and it narrates every row it must leave alone (`escrow deadline passes unsettled`, with the reason `settlement_disabled`, `operator_deactivated`, `key_missing` or `deadline_passed`).

The margin should cover two settle windows, because a settle that never commits is rebroadcast only once its TTL passes. A shorter margin is journalled `settle margin shorter than two settle windows`, and nothing is refused. A chain snapshot older than `chain_snapshot_max_age_seconds` is read at a projected height, so a frozen snapshot reads a deadline early; that is journalled `escrow deadlines read past a stale chain height`.

The action for each kind of row, how the margin is measured and how a pruned row is marked gone are in [`escrow/README.md`](../escrow/README.md), "Settlement by deadline".

## Draining: the registry side

`Retire` takes the escrow out of the routing set immediately, but its session stays alive until the requests already dispatched on it finish and its vote holds are released. The entry sits in `draining` for that whole time, and `Add` refuses the same id with `ErrDraining` — a second session over storage the first still holds would corrupt it.

The close runs with the registry lock **released**: flushing takes the session lock, and a dispatch takes the session lock before the registry lock, so holding both here in the opposite order wedges every later route and settlement behind one retirement.

`entry.close()` flushes the snapshot and then closes the session **unconditionally**, and reports the two separately. The entry stays in `draining` only when the store was not released; a failed flush with a successful close frees the id, because holding it would refuse that escrow for the rest of the process's life. On the last release the failure is counted (`DrainCloseFailures`) rather than raised: the request that held the escrow open has already been answered, and there is nobody left to hand it to. A `Retire` with nothing in flight returns it to its caller instead.

## Height sync

Mainnet height is the escrow's logical clock: every host and the sequencer keep a signed `(height, hash)` inside the escrow's own log, so a verifier replaying the diffs recomputes the same time. The protocol lives in the session (`user/heartbeat.go`, `user/heightsync_seed.go`); the gateway's part is to open the cadence and to carry the heights hosts report ([`heights/README.md`](../heights/README.md)).

**Only the user side can open a turn.** A busy escrow pays nothing for this — a host's own stamp on `confirm`/`finish` discharges the cadence. A quiet one has no such traffic, and if nobody opens a heartbeat turn it never syncs at all, while its hosts count the silence toward arming close-ready. `StartHeartbeatLoop` is therefore started per serving session, and the session's `Close` stops it.

**The escrow's floor never comes from the gateway's own reading of the chain.** A floor height and its block time are what a host signed into the escrow's log (`observed_time_ms`), so every replica reads the same values and the floor rises, the timeouts arm and a host-stamped Finish applies without a lookup. Every session also keeps a header-time map, `heights.NewHeaderTimes` (a commit-verified CometBFT read over the resolved RPC endpoint (`DEVSHARD_CHAIN_RPC`, or the one derived from the gRPC host when empty) when it is usable and, if derived, answers at startup, otherwise the follower when it is on, otherwise a direct read over the dialled chain client). The session reads it to date a stamp it composes, to check a carried time against the block it names (a disagreement is refused at compose and only warned at apply), and, with `HeightsyncTimeoutClock` on, to date a refusal. A heartbeat stamps the floor the log already holds (`referenceStampLocked` reads `HeightSyncFloorAsOf`, nothing else), and where a live tip is wanted the session falls back to the host clients' own response-leg anchors (`observedHeightLocked`). The gateway is a courier: it carries heights, and cannot raise the floor even if it wanted to — a sequencer-composed stamp never raises `F` and never counts toward a turnover. The optional follower (`DEVSHARD_GATEWAY_CHAIN_ORACLE`, off by default) adds a trust label on each carried tip, how far it sits from the gateway's own reading, and serves the block-time lookups only when no verified source is configured; nothing else the protocol reads depends on it ([`heights/README.md`](../heights/README.md)).

**The heartbeat is always on.** No setting turns it off: a quiet escrow's floor advances only through its heartbeat, and a `v7` timeout applies only once the floor's block time has passed the vote's mark, so without it a quiet escrow's timeouts would never apply. `GATEWAY_HEIGHT_SYNC_ENABLED=false` still stops the whole cadence, heartbeat included.

Without a heartbeat nothing would compose a finished request's receipt and Finish on a quiet escrow, so its reservation would stay held: the moment an attempt's Finish is released — when the attempt is judged, or once its error-miss claim is posted — the dispatch arms the session's quiet settle (`api/dispatch.go`, `hostReply.ReleaseFinish` → `Session.ArmQuietSettle`), without waiting for the race's other votes. The next request's Start diff carries the leftovers and cancels the timer, so a busy escrow pays no extra fee; after `DEVSHARD_QUIET_SETTLE_DELAY` of quiet (5 minutes by default, see [`operations.md`](operations.md)) the session composes them on a nonce of their own, which the ledger files as a `flush` service nonce.

**`GATEWAY_HEIGHT_SYNC_ENABLED` and `DEVSHARD_REQUIRE_HEIGHT_SEED` ship on,** so a deployment syncs without being told to. `GATEWAY_HEIGHT_SYNC_ENABLED=false` turns the cadence off for a fleet whose hosts do not carry height sync, which would otherwise skip a heartbeat every interval and log it. `DEVSHARD_REQUIRE_HEIGHT_SEED=false` is for the e2e stand, where hosts have no catalog and no oracle.

**An escrow's first inference waits for its floor.** A `v7` or later session rejects a start while its height floor is empty, so with height sync on both the warmup and the chat path hold such a session's first inference until the floor opens ([`registry/README.md`](../registry/README.md), "The first-inference floor gate"). The warmup also waits for the router catalog and the seed, because a probe teaches nobody before the group is reachable and before the escrow's log carries a height. The chat path does not wait on `WaitHeightSeed`: an escrow that never seeds is reported by `heightsync: seed_incomplete`. With `GATEWAY_HEIGHT_SYNC_ENABLED=false` nothing raises a floor and nothing is held, so a `v7` session's starts are rejected by its own state machine.

**A host that keeps failing is skipped, not abandoned.** After the second failed heartbeat in a row a host is skipped for one interval, then two, four and eight, and stays at eight while it fails (`user/heartbeat.go`, `heartbeatBackoff`). Any answer from it — a heartbeat or an inference — clears the count, so a host that comes back is sent the next heartbeat. Only the heartbeat backs off: requests still reach the host and are what bring it back. `heartbeat send failed` carries the `backoff` and the `catch_up` length it tried to send.

**The cadence runs the fleet's schedule, not the compiled one.** The heartbeat's `Interval`, `TurnTimeout` and `IdleTimeout` come from the runtime-params feed ([`app/runtime_params.go`](../app/runtime_params.go)), so governance moving `height_sync_interval_ms` moves them for every session opened after it — a live escrow keeps the schedule it opened with, because the interval is read once when its loop starts. Only that half is overlaid: `AckDeadlineBlocks`, `DeltaBlocks` and `BlockTime` stay compiled, because they are folded into `SyncTurnRecord` and every replaying verifier must recompute the same verdict from them. An overlay that would fail `Validate` is clamped back to the compiled schedule and counted, and a feed that answers nothing yields the compiled 24 s (`heightsync.DefaultHeartbeatInterval`), because zero on the wire means keep the default.

## Failure modes and their causes

| Symptom | Cause |
| --- | --- |
| `escrow is still draining` on activation | a request from the previous incarnation has not finished; wait a tick |
| `devshard cannot be activated` (409) | the escrow is parked for settlement — settle it, do not re-serve it |
| `settlement already in flight`, repeatedly | a settle tx is inside its 11-minute window; it resolves on its own |
| the same escrow settles every tick and never clears | the broadcast is landing but `settle_tx_hash` is not being written — check the store |
| rotation logs "the network serves no such model" | the chain's snapshot lists no host for that model; the escrow is skipped |
| a bridge creates nothing and retires nothing | the create breaker is gated after repeated failures; look for the earlier create error |
| an escrow's whole `Amount` is paid out to the group's slots instead of settling normally | it stayed unsettled past the chain's window — an escrow must settle inside its epoch or epoch+1 (`inference-chain/x/inference/keeper/msg_server_settle_devshard_escrow.go`, `SettleDevshardEscrow`), or `DevshardPruningThreshold` (2) epochs after the one that funded it, the chain splits its entire balance across the group instead of paying by settlement, whatever its state (`inference-chain/x/inference/keeper/devshard_pruning.go`, `DevshardPruningThreshold` and `distributeUnsettledEscrow`) |
| `funding guarantee broken` in the journal; `devshard_gateway_funding_guarantee` below 0 | the model holds fewer full regular escrows than `full_context_slots` (a standby does not count) and a guard create is held back: the wallet cannot pay (`EscrowCreateUnderfunded`), the create breaker is gated, an epoch PoC is running outside the bridge window, or requests are refused outside a confirmation PoC (`poc_mode` off). Inside the bridge window the guard asks the temps for `temp_count` full escrows when that is lower, so the gauge can read below 0 there without this line. Written once per episode, which lasts until the guard shortfall is zero |
| `model amount cannot fund a full escrow` | the model's `amount` is too small: `amount − create fee < slot` at the current prices, so a fresh escrow could never be full (full is a balance of one slot, the same test `liquidity.Classify` applies). The guarantee is off for that model and capacity follows demand alone; raise `amount` in `rotation.models_json` |
| `escrow budget reached` | the creates the planner wants exceed the room left under `max_unsettled` (every row the chain still holds plus open commitments counts). It creates only what fits; when the deficit exceeds the rows already parking it parks one starved escrow at a time, each settled one frees a place and is refilled full, always inside the budget. Steady churn here means demand needs more than a full budget holds |
| a short wallet: creates refused with `EscrowCreateUnderfunded`, one starved escrow parked at a time | the planner marks the model wallet-short on the first refusal and parks one starved escrow while nothing is parking, so the money it still holds returns to the wallet by settlement; a landed create or a top-up clears it |
| `escrow parked at its settlement deadline` for a row the chain data lags behind | deadlines read past a stale snapshot: once the snapshot is older than `chain_snapshot_max_age_seconds` they are read at a projected height (`escrow deadlines read past a stale chain height`), one block per measured block time or per second; only an API that stops answering is projected |

## Where to change what

| To change | Go to |
| --- | --- |
| how often the lifecycle runs | `escrow/manager.go`, `TickInterval` |
| how long a tx is considered still-landing | `escrow/commitments.go`, `commitmentReconcileGrace` |
| how many parked escrows settle at once | `escrow/settlement.go`, `pendingSettleBudget` |
| how early a closing settlement window parks an escrow | `rotation.settle_margin_blocks` (`GATEWAY_ROTATION_SETTLE_MARGIN_BLOCKS`); the rule is `escrow/deadline.go` |
| how hard a failing create is throttled | `escrow/breaker.go`, `escalatedCooldownTicks` |
| when the bridge starts | `rotation.pre_poc_blocks`, read in `escrow/manager.go`, `tick` |
| how many escrows a model gets | `rotation.models_json`: `temp_count`, `target_count` (1 when absent; an explicit value below 1 is rejected), `reserve_count` (1 when absent; 0 turns reserves off; negative is rejected), `max_unsettled` (absent: target + temp + reserve + 4; below target + temp + reserve + 1 is rejected), `full_context_slots` (absent: 2; below 1 is rejected; both read by the funding planner), `settlement_enabled` (absent follows `rotation.settlement_enabled`), `previous_epoch_settlement_enabled` (absent follows `rotation.previous_epoch_settlement_enabled`), `escrow/models.go` |
| what the planner decides: the guarantee, `need`, the rate bucket, the retires | `funding/` (`plan.go`, `retire.go`, `bucket.go`); the arithmetic is described in [`funding/README.md`](../funding/README.md) |
| how a decision is executed: the retires, the creates, the drain of depletion marks | `escrow/apply_plan.go`, `escrow/planned_lifecycle.go` |
| which escrow a request takes: the tiers and the money floor | `scheduler/escrow_pick.go` |
| what makes an escrow routable | `registry/registry.go`, `Add` / `unpublish` |
