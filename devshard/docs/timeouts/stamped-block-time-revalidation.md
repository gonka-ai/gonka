# Stamped block time: implementation revalidation

**Plan:** [stamped-block-time-plan.md](stamped-block-time-plan.md)  
**Related:** [async-header-time-revalidation.md](async-header-time-revalidation.md), [async-header-time-timeout.md](async-header-time-timeout.md), [bootstrap-heartbeat-floor-plan.md](bootstrap-heartbeat-floor-plan.md)  
**Status:** Review. Plan steps 1–8 are marked Done. [1](#issue-1)–[12](#issue-12) addressed ([11](#issue-11) by design).

## Summary

| # | Severity | Concern | Proposed fix | Status |
|---|---|---|---|---|
| [1](#issue-1) | Critical | Compose never passes floor `TimeMs` as the optimistic candidate on map miss (step 2 claim false). Under v7, zeros fail apply with `ErrStampTimeMissing`. | When the stamp height is F, pass `floor.TimeMs` into `ResolveObservedTimeMs` as `candidate` (gateway start/heartbeat; host ack/finish after floor lift). Keep map-hit disagree → reject. | Fixed |
| [2](#issue-2) | High | Tests hide [1](#issue-1): map-hit only, host fixtures on v6, no empty-map floor-carry compose under `StampRequiresTime`. | Add empty-map gateway start/heartbeat and host ack/finish compose tests asserting `ObservedTimeMs == floor.TimeMs`. | Fixed |
| [3](#issue-3) | High | v7 StampRequiresTime rollout assumed “compose always fills times”; that is false until [1](#issue-1). | Land [1](#issue-1)+[2](#issue-2) before enforcing StampRequiresTime on v7; fix upgrade notes that claim fill-on-all-tags. Compose fix landed; tag stays v7 (no v8 bump). | Fixed |
| [4](#issue-4) | High | Zero floor `TimeMs` aborts settlement drain (`ErrFloorTimeMissing`), not skip-one-candidate. | Map prefer for drain/seal clock; wait on settlement drain when carried is 0; log carried≠map; post-drain late mismatch is an accepted tradeoff. | Fixed |
| [5](#issue-5) | Medium | `TimeoutDue` still may `HeaderTimeMs`-fetch under `sm.mu` when floor time unset. | Under lock: `StoredAt` only; miss → `ErrHeaderPending` (retry outside lock). | Fixed |
| [6](#issue-6) | Medium | Deferred map-disagree warn covers live start/confirm only; not floor `TimeMs`; confirm warn omitted hash. | Also warn when map disagrees with floor point; confirm warn passes `ConfirmedAtBlockHash`. | Fixed |
| [7](#issue-7) | Medium | `DiffRecord.HeaderTimes` still in types/storage though apply ignores it. | Deprecate or delete fields/write helpers; keep decode for old journals only. | Fixed |
| [8](#issue-8) | Medium | `finishRefusedChallenge` still yes-votes any challenge error (legacy refused-timeout path). | Use `unreachable(err)` only (same as progress); update tests to net/Connect unreachable cases. | Fixed |
| [9](#issue-9) | Medium | `TagHeaderPending` / server `header_pending` mapping still on challenge paths. | Remove if apply no longer returns `ErrHeaderPending`; keep AnswerWait surfaces as ordinary unavailable if needed. | Fixed |
| [10](#issue-10) | Low | Dead `headerWait` / `WithHeaderWait`; `dropOrDefer` never defers. | Delete unused options; simplify or remove deferred channel. | Fixed |
| [11](#issue-11) | Low | v7 omits stamp times from `marshalInferenceEntry` (root = heights/hashes only). | None for ship — documented choice. Future tag can hash times behind a new gate. | By design |
| [12](#issue-12) | Low | Host floor-carry tests omit `ObservedTimeMs` asserts. | Fold into [2](#issue-2): assert non-zero time on ack/finish under StampRequiresTime + empty map. | Fixed |

### Implementation / test status

| Plan step | Claimed | Verified | Linked concerns |
|---|---|---|---|
| Step 1 — wire `observed_time_ms` | Done | OK | — |
| Step 2 — compose fills stamp time | Done | OK | [1](#issue-1), [2](#issue-2), [12](#issue-12) (fixed) |
| Step 3 — apply copy + optimistic check | Done | OK | [6](#issue-6) (fixed) |
| Step 4 — floor stores `TimeMs` | Done | OK | — |
| Step 5 — seal/drain carried-only | Done | OK (map prefer + wait-on-zero at settlement; TimeoutDue StoredAt-only) | [4](#issue-4), [5](#issue-5) (fixed) |
| Step 6 — drop map wait / HeaderTimes | Done | OK | [7](#issue-7) (fixed), [10](#issue-10) (fixed) |
| Step 7 — remove apply-path `header_pending` | Done | OK | [8](#issue-8) (fixed), [9](#issue-9) (fixed) |
| Step 8 — StampRequiresTime on `v7` | Done | OK | [3](#issue-3) (fixed), [11](#issue-11) |

Full plan text: [stamped-block-time-plan.md](stamped-block-time-plan.md).

**Matches plan:** apply optimistic check + record copy; floor first-non-zero-wins; seal/drain map-prefer then carried (settlement wait when carried is 0); progress `classifyChallenge` ignores plain pending; v7 `StampRequiresTime` / `ErrStampTimeMissing`; times omitted from canonical inference entry.

**Does not match (remaining):** none for ship ([11](#issue-11) by design).

---

## Issue 1

[↑ Summary](#summary)

**Compose never uses floor TimeMs on map miss.**

**Severity:** Critical · **Status:** Fixed · Unblocks [3](#issue-3)

Step 2 of the plan claims map miss still composes with time from the optimistic height source (carried floor stamp). Production never passes floor `TimeMs` as `candidate`.

**Plan:** map miss → do not block; take `observed_time_ms` from floor/event — never wait for the map.

**Code:**

- Gateway start / heartbeat: `resolveStampTimeLocked(h, hash, 0)` — candidate always `0` (`user/session.go`, `user/heartbeat.go`).
- Host ack / finish floor-lift: tip candidate cleared when `referenceStamp` lifts to F (`host/heightsync.go`, `host/host.go`).
- `ResolveObservedTimeMs` returns `candidate` on miss (`heightsync/stamp_time.go`). Floor already stores `TimeMs` (first-non-zero-wins).
- On **v7**, apply rejects stamped `observed_time_ms <= 0` → `ErrStampTimeMissing` (`state/stamp_time_apply.go`).

**Effect:** After floor raise before the poller fills → composed zeros → apply reject → stalled starts / heartbeats / acks / finishes.

### Proposed fix

1. When composing a stamp whose height is the current floor F, set `candidate = floor.TimeMs` (if `> 0`) before `ResolveObservedTimeMs`.
2. Gateway: always stamps F — read `HeightSyncFloorPointAsOf` (or equivalent) under the same lock as the height stamp.
3. Host: when `refH` / `obsH` equals F after lift, use floor `TimeMs` instead of zeroing the candidate.
4. Keep map-hit disagree → reject; map miss → return floor candidate.
5. Gate with [issue 2](#issue-2) before calling step 2 Done again.

**Landed:** `floorStampCandidateLocked` / `floorStampCandidate` feed start, heartbeat, confirm, ack, and finish compose. Empty-map tests in `user/stamp_time_compose_test.go` and `host/stamp_time_compose_test.go`.

---

## Issue 2

[↑ Summary](#summary)

**Tests hide the compose gap.**

**Severity:** High · **Status:** Fixed · Coverage for [1](#issue-1) · Includes [12](#issue-12)

Plan step 2 checkboxes look green while production compose is wrong.

**Evidence:**

- User compose test is map-hit only; helper proves candidate works but start/heartbeat never supply floor time (`user/stamp_time_compose_test.go`).
- Host fixtures pin **v6** (`host/fixture_version_test.go`) — zero times still apply; no `StampRequiresTime` compose coverage.
- Confirm map-miss test uses tip height == stamp height, not floor lift + empty map.
- Host floor-carry / heartbeat-ack tests do not assert `ObservedTimeMs` ([12](#issue-12)).

### Proposed fix

1. **Gateway:** raise F with time `T`, empty header map, compose start and heartbeat under StampRequiresTime → `ObservedTimeMs == T`.
2. **Host:** raise F with `T`, empty map, height ack / finish that lifts to F → `ObservedTimeMs == T`.
3. **Reject:** map `(H, hash) → T1` vs candidate `T2` → compose reject (keep existing coverage).
4. Run host compose drivers with `WithStateRootAndProtocolVersion("v7")`, not only v6.
5. Extend lagging-host floor tests to assert non-zero `ObservedTimeMs` ([12](#issue-12)).

**Landed:** empty-map start/heartbeat compose tests; confirm + height-ack + finish floor-lift empty-map tests (`TestFinish_FloorLiftEmptyMapUsesFloorTime` under `StampRequiresTime` / v7). Lagging-ack asserts `ObservedTimeMs`. Host package fixtures remain v6 by default; finish compose opts into v7 via `newAckTestHostVersion`.

---

## Issue 3

[↑ Summary](#summary)

**StampRequiresTime rollout assumed compose always fills times.**

**Severity:** High · **Status:** Fixed · Depends on [1](#issue-1), [2](#issue-2) (both fixed)

Plan: ship compose fill on all tags, then make zero invalid. Compose now fills from floor `TimeMs` on map miss. There is **no v8 bump** — `StampRequiresTimeProtocolVersion` is `v7` alongside `StartRequiresFloor`.

### Proposed fix

1. Land [1](#issue-1) and [2](#issue-2) before enforcing reject-zero. *(done)*
2. Keep protocol tag at `v7` (rename off the mistaken v8 constant). *(done)*
3. Align [upgrade.md](../upgrade.md) / plan rollout wording with v7. *(done)*

---

## Issue 4

[↑ Summary](#summary)

**Zero floor time aborts settlement drain.**

**Severity:** High · **Status:** Fixed

**Policy (updated):** seal and drain no longer read the map.

1. **Seal and drain** use the carried time of the floor point at least 4 blocks below the current floor (`SealDrainFloorLagBlocks`). The latest floor is one host stamp. Disputes land later; the lag is the protection until they do.
2. **`TimeoutDue`** uses the carried time of the current floor. A map row does not change it.
3. **Later map disagree** is a warning. A dispute rolls back a timeout that was decided on the claimed `time(F)` when the polled header disagrees.
4. A zero carried time on the point the clock needs fails with `ErrFloorTimeMissing` on every replica. Settlement does not wait for the map.

Prevention: v7 compose fills floor times ([1](#issue-1)). Tests: `state/floor_drain_map_test.go`.

Two later stamps can still carry a fabricated time onto the lagged point. The follow-up is [stamp-time-raise-bound-plan.md](stamp-time-raise-bound-plan.md): a raise of more than 45 s is logged and the carried time is kept; the gateway and verifiers drop a stamp more than 30 s ahead of their wall clock.

---

## Issue 5

[↑ Summary](#summary)

**TimeoutDue may still fetch under lock.**

**Severity:** Medium · **Status:** Fixed · Related: [async-header-time-revalidation.md](async-header-time-revalidation.md) issue 9

Prefer carried stamp/floor times; else `StoredAt` only under `sm.mu`. A miss is `ErrHeaderPending` — no `HeaderTimeMs` fetch while the lock is held. Gateway/verifier retry outside the lock.

**Landed:** `timeoutRemainingChooseLocked` and `stampTimeMsLocked` are StoredAt-only. Tests in `state/timeout_due_nostall_test.go`.

---

## Issue 6

[↑ Summary](#summary)

**Deferred map-disagree warn incomplete.**

**Severity:** Medium · **Status:** Fixed

`warnDeferredStampTimeMismatches` compares the tracked ids' carried start/confirm stamps plus the tip floor `(Height, Hash, TimeMs)` to the map and warns on disagreement without rewriting the floor. Amended 2027-01-02: the scan re-checks only the ids deferred on a map miss (`deferredStampIDs`, not every live record), one physical mismatch warns once per dedup key, and the floor warns through the scanner's shared emit. Confirm deferred warn passes `ConfirmedAtBlockHash` (field landed with async revalidation issue 8). Warn-only; disputes out of scope.

**Landed:** the deferred scanner in `stamp_mismatch_scan.go` — the floor warn is the scanner's `floor` leg inside the deduped emit, and `warnFloorStampLocked` is gone; tests `TestDeferredMapDisagree_WarnsFloorTime`, `TestDeferredMapDisagree_WarnsConfirmHeightHashTime`.

---

## Issue 7

[↑ Summary](#summary)

**DiffRecord.HeaderTimes dead schema.**

**Severity:** Medium · **Status:** Fixed

Apply ignores legacy seed; host/user stopped writing. Storage still encode/decode (`storage/diff_read.go`, sqlite/postgres). Easy to misread as required.

### Fix

1. Removed sqlite/postgres write helpers (`writeSQLiteHeaderTimes`, `writePostgresHeaderTimes`, `encodeHeaderTimes`); new persists leave `header_times_json` NULL.
2. Kept `decodeHeaderTimes` + `DiffRecord` fields marked Deprecated for old journals; apply still ignores them (`ApplyLocalPersistedRecord`).
3. Dropped unused HeaderTimes seed arg from `withResolvedDecision`.

---

## Issue 8

[↑ Summary](#summary)

**finishRefusedChallenge yes-votes any error.**

**Severity:** Medium · **Status:** Fixed

Progress path is fixed (`classifyChallenge` + `executorUnreachable`). Legacy `VerifyRefusedTimeout` → `finishRefusedChallenge` still accepts every `callErr` (`host/timeout.go`). Related fixed path: [async-header-time-revalidation.md](async-header-time-revalidation.md) issue 5.

### Fix

1. `finishRefusedChallenge` accepts only when `unreachable(callErr)`; `VerifyRefusedProgress` threads its classifier through.
2. `VerifyRefusedTimeout` defaults to net/context unreachable (plain `ErrHeaderPending` is not a yes).
3. Tests cover `net.ErrClosed` / deadline yes and plain pending / generic answered error no.

---

## Issue 9

[↑ Summary](#summary)

**TagHeaderPending / server mapping residual.**

**Severity:** Medium · **Status:** Fixed

Challenge clients still wrap peer `header_pending` (`transport/retry.go`, rpc/HTTP clients); server maps `ErrHeaderPending`. Not apply-path; plain pending is not `executorUnreachable`.

### Fix

1. Removed `TagHeaderPending` from challenge HTTP/RPC clients; deleted the helper.
2. Server/`HandleInference` map residual `ErrHeaderPending` to ordinary unavailable (no `header_pending` tag).
3. `IsHeaderPending` kept Deprecated for old-peer detection; `executorUnreachable` explicitly rejects plain `ErrHeaderPending`.

---

## Issue 10

[↑ Summary](#summary)

**Dead headerWait / deferred apply surface.**

**Severity:** Low · **Status:** Fixed

`headerWait` / `WithHeaderWait` unused; `dropOrDeferLocked` only logs; `sm.deferred` never appended. `RetryWhileHeaderPending` already removed.

### Fix

1. Removed `sm.deferred`, `takeDeferredLocked`, `dropOrDeferLocked`, `ApplyLocalBestEffortDeferred`, and `ValidatedDiff.Deferred`. Best-effort failures only `logDroppedTx` and drop.
2. Kept `headerWait` / `WithHeaderWait` for settlement `waitFloorTimeIfMissing` ([4](#issue-4)); TimeoutDue does not use them.
3. Gateway compose / header-time tests call `ApplyLocalBestEffort` only.

---

## Issue 11

[↑ Summary](#summary)

**v7 omits stamp times from state-root entry.**

**Severity:** Low · **Status:** By design (plan step 8 choice)

`marshalInferenceEntry` omits `StartedAtTimeMs` / `ConfirmedAtTimeMs`. Root commits to heights/hashes; seal/drain read carried fields from live record / floor. Replicas with the same log stay identical if local maps differ.

### Proposed fix

None for ship. Future tag: include times behind an explicit gate + equal-root / omit-changes-root tests.

---

## Issue 12

[↑ Summary](#summary)

**Host floor-carry tests omit ObservedTimeMs.**

**Severity:** Low · **Status:** Fixed · Folded into [2](#issue-2)

Lagging-host / heartbeat-ack floor tests do not assert composed stamp time.

### Proposed fix

Under StampRequiresTime + empty map, require `ObservedTimeMs` equal to floor/tip source; fails until [1](#issue-1) lands. Implement as part of [2](#issue-2).

**Landed:** `TestHost_HeartbeatAck_LagsButClearsHostFloor`, `TestHeightAck_FloorLiftEmptyMapUsesFloorTime`, and `TestFinish_FloorLiftEmptyMapUsesFloorTime` assert carried `ObservedTimeMs`.

---

## Code references

| Area | Paths |
|---|---|
| Compose resolve | `heightsync/stamp_time.go`, `user/session.go`, `user/heartbeat.go`, `host/heightsync.go`, `host/host.go` |
| Apply / warn | `state/stamp_time_apply.go`, `state/machine.go` |
| Floor | `heightsync/floor.go`, `state/anchor.go` |
| Seal / drain | `state/seal.go`, `state/carried_clock_test.go` |
| Decision wait removed | `state/decision_headers.go` |
| Refusal | `host/refusal_progress.go`, `host/timeout.go`, `transport/refusal.go` |
| Protocol | `types/domain.go` (`StampRequiresTime`, `v7`), `types/errors.go` (`ErrStampTimeMissing`) |
