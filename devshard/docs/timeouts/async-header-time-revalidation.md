# Async header time: implementation revalidation

**Plan:** [async-header-time-timeout-plan.md](async-header-time-timeout-plan.md)
**Design:** [async-header-time-timeout.md](async-header-time-timeout.md), [bootstrap-heartbeat-floor-plan.md](bootstrap-heartbeat-floor-plan.md), [header-time-poll-mock-plan.md](header-time-poll-mock-plan.md)
**Status:** Review. [Issue 1](#issue-1)–[Issue 9](#issue-9), [Issue 11](#issue-11), and [Issue 12](#issue-12) are fixed. [Issue 10](#issue-10) is by design. Stamped-block-time plan ([stamped-block-time-plan.md](stamped-block-time-plan.md)) steps 1–8 are Done (`v7` requires non-zero stamp times).

The time rule itself is sound. A header time is a chain fact: `time(height, hash)` is the same on every replica that has the row. Timeout, drain and auto-seal are decided from carried stamp/floor times ([stamped-block-time-plan.md](stamped-block-time-plan.md)). Timeout apply counts votes only and does not read the map. Issue bodies below that still described pre-stamp map-wait / zero-time apply were updated to match that landing.

## Summary

| # | Severity | Issue |
|---|---|---|
| [1](#issue-1) | Critical | [A map miss is written into state as time 0](#issue-1) — fixed |
| [2](#issue-2) | Critical | [Drain and auto-seal branch on whether the map has a row](#issue-2) — fixed |
| [3](#issue-3) | Critical | [The auto-seal clock is the max stored confirm time](#issue-3) — fixed |
| [4](#issue-4) | High | [Timeout apply still repeats the due check](#issue-4) — fixed (votes only) |
| [5](#issue-5) | High | [`header_pending` from an executor is a vote for its refusal](#issue-5) — fixed |
| [6](#issue-6) | High | [Any group member can spend a host's single answer](#issue-6) — fixed |
| [7](#issue-7) | Medium | [The gateway's refusal trigger depends on the stored start time](#issue-7) — fixed |
| [8](#issue-8) | Medium | [The execution challenge stamp has no hash](#issue-8) — fixed |
| [9](#issue-9) | Medium | [`HeaderTimeMs` fetches and waits while the state-machine lock is held](#issue-9) — fixed |
| [10](#issue-10) | Low | [`EnsureFrom` fills whole ranges, including heights it then drops](#issue-10) — by design |
| [11](#issue-11) | Low | [Timers, answer memory and challenge goroutines are not bounded](#issue-11) — fixed |
| [12](#issue-12) | Low | [The step 8 tests cover only the paths that do not diverge](#issue-12) — fixed |

The state-root rollout is not an issue: see [Rollout](#rollout).

---

## Issue 1

[↑ Summary](#summary)

**Critical.** A map miss was written into state as time 0. **Fixed** (then superseded by stamped block time).

Original fix stopped copying a missing map time into the record so apply could not freeze `0` as a clock. The record kept height/hash stamps; clocks were read from the map at decision time.

**Current (post [stamped-block-time-plan.md](stamped-block-time-plan.md)):** apply copies carried `observed_time_ms` into `StartedAtTimeMs` / `ConfirmedAtTimeMs`. Seal, drain, and `TimeoutDue` prefer those carried / floor times. The map is optimistic (miss autotrusts; hit + disagree rejects; later disagree warns). Confirm also stores `ConfirmedAtBlockHash` ([issue 8](#issue-8)). State-root entry still omits the time fields (stamped revalidation issue 11, by design).

---

## Issue 2

[↑ Summary](#summary)

**Critical.** Drain and auto-seal branched on whether the map had a row. **Fixed** (then superseded by stamped block time).

Original fix waited for map rows before seal/drain apply and stored resolved times on the local `DiffRecord.HeaderTimes`. That kept replicas from settling differently on miss vs hit.

**Current (post stamped block time):** seal and drain use carried stamp times and the carried `TimeMs` of the floor point at least 4 blocks below the current floor. `TimeoutDue` uses the carried time of the current floor. `DiffRecord.HeaderTimes` is deprecated decode-only; apply ignores it. A zero carried time on the point the clock needs is `ErrFloorTimeMissing` on every replica. Settlement does not wait for the map. A map row that disagrees with the claimed floor time is a warning; a later dispute rolls that timeout back. See [stamped-block-time-revalidation.md](stamped-block-time-revalidation.md) issue 4. A raise of more than 45 s, and the gateway and verifier wall-clock filters, are specified in [stamp-time-raise-bound-plan.md](stamp-time-raise-bound-plan.md).

The previous miss-vs-hit branch (live apply error vs replay refund) is gone. Timeout apply stays votes-only ([issue 4](#issue-4)).

---

## Issue 3

[↑ Summary](#summary)

**Critical.** The auto-seal clock was the max confirm-stamp header time. **Fixed.**

`stateClockLocked(sealNonce)` is the carried time of the floor point at least 4 blocks below the current floor. `autoSealLocked` seals a Finished record when

```text
elapsed = time(floor point at height(F) - 4) - ConfirmedAtTimeMs (carried)
elapsed >= InferenceSealGraceSeconds + ExecutionTimeout
```

That is the same interval rule as drain and the timeout challenge. Min/max confirm times in the live tail stay on `StateClockWindow` for diagnostics only. Seal/drain no longer wait on a pre-apply map snapshot ([issue 2](#issue-2) superseded).

---

## Issue 4

[↑ Summary](#summary)

**High.** Timeout apply still repeats the due check. **Fixed.**

`applyTimeout` checks reason vs status and vote quorum only. It does not call `checkTimeoutDueLocked` and does not wait on the header map. Timing stays on the gateway trigger and the verifier answer (`TimeoutDue` / `awaitVerifierDue`). A timeout-only diff is no longer a `decisionKinds` time decision, so `collectDecisionStampsLocked` does not collect heights for it.

---

## Issue 5

[↑ Summary](#summary)

**High.** `header_pending` from an executor is a vote for its refusal. — **fixed**

Seal/drain/timeout apply no longer return `ErrHeaderPending` for a missing map row ([stamped-block-time-plan.md](stamped-block-time-plan.md) steps 5–7). `classifyChallenge` accepts a refusal only when `unreachable()` says so; plain map-lag `ErrHeaderPending` is not a yes vote. Verifier-local `AnswerWait` for answering challenges from the map is unchanged.

---

## Issue 6

[↑ Summary](#summary)

**High.** Any group member can spend a host's single answer. — **fixed**

`beginAnswer` holds one check per `(inference, reason)`. A second call gets `ErrDuplicateChallenge`. Before the fix, Connect `VerifyTimeout` allowed any group member, so a colluding peer could spend the hold and leave the gateway with `Accept:false` (or a lost response with no replay).

### Fix

1. **Owner-only initiation:** Connect `VerifyTimeout` / `VerifyErrorMiss` use `bindOwnerStartProof` / `requireOwner` (escrow creator / gateway), matching HTTP. Group members can still `ChallengeReceipt` via owner-or-group auth.
2. **Replay stored vote:** After an accept vote is signed, `RememberTimeoutVote` stores `(signature, voter_slot)`. A later `ErrDuplicateChallenge` returns that vote instead of `Accept:false`. One check per `(inference, reason)` still holds. A local nil-executor preflight in `VerifyRefusedProgress` releases the hold without marking a vote so the real challenge can take it.

---

## Issue 7

[↑ Summary](#summary)

**Medium.** The gateway's refusal trigger depends on the stored start time. — **fixed**

Live refusal opens from the gateway wall clock (`sendTime` + `RefusalTimeout`) and does not read the header map. `timeoutUnarmed` skips only on `ErrTimeoutNotArmed` (no start/confirm height); a missing map row is `ErrHeaderPending` and is not treated as unarmed.

**Restart.** A zero `sendTime` (completion journal retry after process restart) restores the refusal trigger from `time(StartedAtHeight)` via `StoredAt`, the same local map execution uses for `ConfirmedAtHeight`. That map is persisted in `headertime.sqlite` / Postgres (`headertime.Cache`), so a restart does not need to redownload heights it already stored (subject to the retention floor). A map miss keeps the challenge closed and polls; it does not invent a new wall clock.

---

## Issue 8

[↑ Summary](#summary)

**Medium.** The execution challenge stamp has no hash. — **fixed**

`challengeStamp` for `TIMEOUT_REASON_EXECUTION` now returns `(ConfirmedAtHeight, ConfirmedAtBlockHash)`. `StampHeaderTime` / `storedStampTime` reject a map row whose hash disagrees, same as refusal. `applyConfirmStart` copies the confirm stamp hash onto the record (and into the state-root / snapshot codecs). Legacy empty hashes keep the height-only read.

---

## Issue 9

[↑ Summary](#summary)

**Medium.** `HeaderTimeMs` fetches and waits while the state-machine lock is held. **Fixed.**

Under `sm.mu`, seal/drain/`TimeoutDue` clocks read `StoredAt` only (`floorTimeMsLocked`, `stampTimeMsLocked`). Outside the lock:

1. Chat floor gate: `LookupHeaderTimeMs` → `StampHeaderTime` / `StoredAt` (never `HeaderTimeMs`).
2. Settlement drain pre-wait: `waitFloorTimeIfMissing` uses `EnsureHeights(F)` + map `Watch` / `StoredAt` poll (never `AwaitHeaderTimeMs` / `HeaderTimeMs`).
3. Comments/API match the StoredAt-only contract.

Fetching for a missing floor row is kicked via `EnsureHeights` only; a miss under lock is `ErrHeaderPending` / `ErrFloorTimeMissing`.

---

## Issue 10

[↑ Summary](#summary)

**Low.** `EnsureFrom` fills whole ranges, including heights it then drops. **By design — leave as is.**

`WarmUnfinishedHeaders` calls `EnsureFrom(LowestUnfinishedStartHeight)`, which queues every height from there toward the tip. That can fetch more than the few stamp rows a timeout clock needs, and heights below the write floor are still fetched then dropped (with `catchMissLimit` retries).

A sparse `EnsureHeights` alternative was considered. Contiguous fill is preferred: the map should not keep gaps under the tip; warm-up closing the range is the intended behavior. No code change.

---

## Issue 11

[↑ Summary](#summary)

**Low.** Timers, answer memory and challenge goroutines are not bounded. **Fixed.**

- `waitAnswer` uses `time.NewTimer` and `Stop`s on early return (ctx cancel / map notify). Test injectors keep a custom `After` channel.
- `applyDiffsLocked` drops `answerHolds` for inferences that leave the live map (sealed/drained) via `forgetAnswersLeftLive`.
- Concurrent in-flight checks are capped at `maxConcurrentAnswers` (32). Over capacity returns `ErrAnswerBusy`; `ServeVerifyTimeout` answers `accept=false` with no vote.

---

## Issue 12

[↑ Summary](#summary)

**Low.** The step 8 tests cover only the paths that do not diverge. **Fixed.**

`TestStateRootIgnoresHeaderMapDifferences` only covered start/confirm/finish. Acceptance coverage for the divergent seal/drain/timeout/replay paths (issues 1–4) is in `state/issue12_acceptance_test.go` and `host/timeout_answer_test.go`:

- [x] Two replicas, full vs empty map, seal-interval nonce over Finished past grace: equal roots (`TestIssue12_SealNonce_FullVsEmptyMapEqualRoots`).
- [x] Same pair, drain of Started past `ExecutionTimeout`: equal balance, host stats, roots (`TestIssue12_DrainStartedPastExec_FullVsEmptyMapAgree`).
- [x] Same pair, timeout diff with valid votes: both accept (`TestIssue12_TimeoutDiff_FullVsEmptyMapBothAccept`).
- [x] Full-map journal replayed onto empty map: `StateHash` matches at every nonce including seal and drain (`TestIssue12_RestartEmptyMap_ReplayMatchesPersistedHashes`).
- [x] Verifier map one block behind floor `F`: no vote within `AnswerWait`, then yes after `F` lands (`TestIssue12_VerifierOneBlockBehindFloor_NoVoteThenAccept`).

---

## Rollout

[↑ Summary](#summary)

The step 8 change to `marshalInferenceEntry` (`state/hash.go:287`) is not gated in code, and it does not need to be. An escrow is bound to the binary version that created it: routes carry `VersionedRoutePrefix(EffectiveStateRootAndProtocolVersion)` (`devshard/paths.go:16`), only new escrows start on the new version, and an existing escrow never switches. Old escrows keep their old roots on the old binary.
