# Stamped block time: carry timestamp with every height stamp

**Status:** Done (steps 1–8) — see [stamped-block-time-revalidation.md](stamped-block-time-revalidation.md) for post-land gaps (step 2 compose overstated)  
**Depends on:** [async-header-time-timeout.md](async-header-time-timeout.md), vote-only timeout apply (done)  
**Related:** [stamped-block-time-revalidation.md](stamped-block-time-revalidation.md), [async-header-time-revalidation.md](async-header-time-revalidation.md) issues 5 and 9  

## Goal

Every message that already carries a height stamp also carries the block header time for that `(height, hash)`. Seal, drain, and replay then decide from **carried** times, not from a local header map wait. Apply-path `header_pending` becomes obsolete and is removed.

Timeout apply already counts votes only (no map). This plan covers seal, drain, compose/apply of stamps, and the residual `header_pending` surface.

Do the steps in order. Each step’s test plan gates the next. Update the status column as a step lands.

## Steps

| Step | Delivers | Status |
|---|---|---|
| [1. Wire: `observed_time_ms` on every height stamp](#step-1-wire-observed_time_ms-on-every-height-stamp) | Proto + generated types; default 0; old sessions still apply | Done |
| [2. Compose fills stamp time; map miss is non-blocking](#step-2-compose-fills-stamp-time-map-miss-is-non-blocking) | Fill from map when present; map miss does not block; map hit + disagree rejects | Done |
| [3. Apply copies carried time; optimistic map check](#step-3-apply-copies-carried-time-optimistic-map-check) | Copy carried ms; map miss autotrusts; map hit + disagree rejects; later poll disagree warns | Done |
| [4. Floor index stores `time(F)` from the stamp that set it](#step-4-floor-index-stores-timef-from-the-stamp-that-set-it) | `now` for seal/drain is on the floor point, not the map | Done |
| [5. Seal and drain read carried / floor times only](#step-5-seal-and-drain-read-carried--floor-times-only) | Auto-seal and drain no longer call `HeaderTimeMs` / `StoredAt` | Done |
| [6. Drop pre-apply map wait and `DiffRecord.HeaderTimes`](#step-6-drop-pre-apply-map-wait-and-diffrecordheadertimes) | `withResolvedDecision` does not wait; replay needs no seed rows | Done |
| [7. Remove apply-path `header_pending`](#step-7-remove-apply-path-header_pending) | Challenge catch-up / classifyChallenge no longer treat map lag as refusal | Done |
| [8. Protocol bump for new escrows](#step-8-protocol-bump-for-new-escrows) | New sessions require non-zero stamp times; old tags keep prior rules until settle | Done |

## Key decisions

- **Stamp = `(height, hash, time_ms)`.** Time is the Comet header time the signer saw for that height/hash, in milliseconds.
- **Optimistic map (compose and apply).** Same rule everywhere the local map is consulted against a stamp:
  1. **Map miss** for `(height, hash)` → **do not block.** Autoretrust the stamp’s height/hash/time (same spirit as height-sync optimistic trust). No wait, no `header_pending`.
  2. **Map already has** `(height, hash)` and `map.time != stamp.time` → **reject** that compose or apply (known disagreement).
  3. **Map fills later** (poller) and then disagrees with an already-accepted stamp / floor time → **warn only** (stand-in for a future dispute). Do not rewind the log.
- **Who fills at compose.** Prefer the local map when it has the row. On map miss, still compose: take `observed_time_ms` from the same optimistic source already used for the height (e.g. carried floor stamp time, or the block event that raised the tip)—never wait for the map.
- **Record fields.** On start/confirm apply, copy `observed_time_ms` into `InferenceRecord.StartedAtTimeMs` / `ConfirmedAtTimeMs`. For the new protocol these slots are **carried chain times**, not wall clock. Wire wall-clock `started_at` / `confirmed_at` stay reserved/absent as today. A start is not dated before the floor it copies: when `observed_time_ms` is earlier than the carried time of that floor point, the record takes the floor's time. The refusal deadline and the refusal proof window count from this anchor, so an earlier date would let verifiers vote without asking the executor. Apply warns `start is not dated at the floor it copies` for a date on either side of the floor time, with both signed times and the nonces that carry them, as evidence for a later dispute. A later date is warned and kept.
- **`time(F)`.** Taken from the stamp that raised the floor to that `(height, hash)`, stored beside the floor point. No map lookup at seal/drain.
- **Timeout apply stays votes-only.** Unchanged by this plan.
- **Verifier `AnswerWait` stays.** Local policy for answering challenges; not apply.
- **New escrows only.** Step 8 bumps `StateRootAndProtocolVersion`. In-flight old journals are not migrated.

## Design summary

### Messages that gain `observed_time_ms`

| Message | Existing | Add |
|---------|----------|-----|
| `MsgStartInference` | `observed_height`, `observed_block_hash` | `observed_time_ms` |
| `MsgConfirmStart` / `ExecutorReceiptContent` | same | `observed_time_ms` |
| `MsgFinishInference` | same | `observed_time_ms` |
| `MsgHeartbeat` | same | `observed_time_ms` |
| `MsgHeightAck` | same | `observed_time_ms` |

### Seal / drain after this plan

- `now` = floor point’s stored `TimeMs` at the seal/drain nonce  
- Drain due / Finished clock gate = `now - StartedAtTimeMs` / `now - ConfirmedAtTimeMs` (carried)  
- No `withResolvedDecision` wait, no `DiffRecord.HeaderTimes`, no apply `ErrHeaderPending` for missing map rows  

### Out of scope

- Real disputes (later map disagree is warn-only for now; live map hit + disagree already rejects)  
- Removing legacy wall-clock semantics from old protocol tags in one change  
- Changing verifier challenge timing (`AnswerWait`)  
- Block-height distance as a clock  

---

## Step 1. Wire: `observed_time_ms` on every height stamp

[↑ Steps](#steps)

### Description

Add `int64 observed_time_ms` to:

- `devshard/proto/devshard/v1/tx.proto`: `MsgStartInference`, `MsgConfirmStart`, `MsgFinishInference`
- `devshard/proto/devshard/v1/diff.proto`: `MsgHeartbeat`, `MsgHeightAck`, `ExecutorReceiptContent`

Regenerate Go types. Add thin helpers if useful (`StampTimeMs(msg) int64`, setters used by compose tests).

**Do not** change apply, compose, seal, or drain behavior yet. Zero remains valid on all protocol tags so existing tests and old journals keep working.

Ack / receipt sign domains that hash stamp fields must include the new field once compose starts filling it (step 2); in this step only confirm the generated getters exist and zero-value round-trips.

### Test plan

Gate for [step 2](#step-2-compose-fills-stamp-time-map-miss-is-non-blocking).

- [x] Proto codegen exposes `GetObservedTimeMs()` / field on each message above; default is `0`.
- [x] A start / confirm / heartbeat / height-ack / finish with `observed_time_ms = 0` still applies on the current protocol tag (no new reject).
- [x] Marshal/unmarshal of a message with a non-zero `observed_time_ms` round-trips the value (unit or existing codec test).

---

## Step 2. Compose fills stamp time; map miss is non-blocking

[↑ Steps](#steps)

### Description

When the gateway or executor writes a height stamp, it sets `observed_time_ms` using the **optimistic map rule** ([Key decisions](#key-decisions)):

| Composer | Messages |
|----------|----------|
| Gateway / user session | `MsgStartInference`, `MsgHeartbeat` (and any other user tx that stamps F) |
| Host / executor | `MsgConfirmStart` (receipt content + tx), `MsgFinishInference`, `MsgHeightAck` |

Rules at compose (before sign):

1. **Map has** `(height, hash)` with `time_ms > 0` → set `observed_time_ms` from that row.
2. **Map has** `(height, hash)` and the time about to be signed would disagree with that row → **reject** compose (do not sign).
3. **Map miss** → **do not block.** Still compose. Take `observed_time_ms` from the same optimistic path already used for the height (carried floor stamp’s time, trusted upstream stamp within `DeltaBlocks`, or the block event that supplied the height)—never wait for the map and never fail compose solely because the map lacks the key.
4. Map hit with `time_ms <= 0` is treated like a miss for fill purposes only if another optimistic time source exists; otherwise leave behavior to [step 8](#step-8-protocol-bump-for-new-escrows) zero-rejection on the new tag.

Height-sync / `DeltaBlocks` trust for **height** is unchanged; time follows the same non-blocking optimism.

Test helpers and fixtures that build stamps should set `observed_time_ms` whenever they set height/hash, or go through the same compose helper.

### Test plan

Gate for [step 3](#step-3-apply-copies-carried-time-optimistic-map-check).

- [x] Gateway start: map has `(H, hash) → T`; composed `MsgStartInference` has `observed_time_ms == T`.
- [x] Gateway start: map misses `H`, but floor/event supplies height+hash+time `T` → compose **succeeds**; stamp carries `T` (no wait, no compose error for map miss).
- [x] Gateway/host compose: map already has `(H, hash) → T1` and compose would write `T2 ≠ T1` → compose **rejects**; no signed diff.
- [x] Executor ConfirmStart / Finish within delta: map miss → still signs using carried floor time (or equivalent optimistic source); map hit agreeing → uses map time.
- [x] Height ack / heartbeat: same optimistic fill rules.
- [x] Existing floor / bootstrap tests updated so composed stamps include non-zero times when a time source is available (map or floor event).

---

## Step 3. Apply copies carried time; optimistic map check

[↑ Steps](#steps)

### Description

On apply of stamped messages (all current protocol tags that carry the field), use the same optimistic map rule:

1. Existing height/hash height-sync checks unchanged.
2. If `observed_time_ms > 0`:
   - **Start:** set `rec.StartedAtTimeMs` to the later of `msg.ObservedTimeMs` and the carried time of the floor point the start copies. Both are journaled, so replicas agree. A zero `msg.ObservedTimeMs` stays zero.
   - **Confirm:** set `rec.ConfirmedAtTimeMs = msg.ObservedTimeMs`.
   - Heartbeat / ack / finish: do not need inference record fields; their times feed the floor index in [step 4](#step-4-floor-index-stores-timef-from-the-stamp-that-set-it).
3. **Map miss** for `(height, hash)` → **autotrust** the carried time; apply continues. No wait, no `ErrHeaderPending`, no warn required for the miss itself.
4. **Map already has** `(height, hash)` and `map.TimeMs != observed_time_ms` → **reject** apply (known disagreement). Log enough context (height, hash, carried, map, signer/slot) for the reject path.
5. **Deferred check (poller):** when the map later gains `(height, hash)` and it disagrees with an already-applied stamp or stored floor `TimeMs` → **warn only** (simulates dispute). Do not roll back state.
6. Still allow `observed_time_ms == 0` until [step 8](#step-8-protocol-bump-for-new-escrows) so old fixtures and old tags work. Seal/drain in steps 5–6 must treat `0` as “no carried clock” only until the bump forces non-zero.

Do **not** call `HeaderTimeMs` under the apply lock to fill missing times. Do not wait.

Canonical inference entry / state-root policy for `StartedAtTimeMs` / `ConfirmedAtTimeMs`: follow existing omit-or-include rules for the active tag. If step 8 puts carried times in the root, call that out there; this step may keep them omitted from the hash until then if that matches current v7 behavior—**document the choice in the PR** and keep replicas identical.

### Test plan

Gate for [step 4](#step-4-floor-index-stores-timef-from-the-stamp-that-set-it).

- [x] Start with `observed_time_ms = T` → `GetInference` shows `StartedAtTimeMs == T` even when the map is empty (autotrust).
- [x] Confirm with `observed_time_ms = T` → `ConfirmedAtTimeMs == T` with empty map.
- [x] Map miss → apply succeeds; no `ErrHeaderPending`.
- [x] Map already has same height/hash but different time → apply **rejects**.
- [x] Apply succeeds on map miss with carried `T`; later map insert `(H, hash) → T2 ≠ T` → warn fires; state unchanged.
- [x] Timeout apply still ignores the map (regression).

**Root policy (this step):** `StartedAtTimeMs` / `ConfirmedAtTimeMs` stay omitted from `marshalInferenceEntry` until step 8 so replicas with different local maps stay identical while still copying carried times into the live record.

---

## Step 4. Floor index stores `time(F)` from the stamp that set it

[↑ Steps](#steps)

### Description

Extend the height-sync floor point (or a parallel structure keyed the same way) so each floor observation can carry `TimeMs`:

- When apply observes a stamp that sets or confirms floor `(H, hash)` (heartbeat, height ack, start, confirm, finish—same paths that already call `Observe` / raise F), also store that stamp’s `observed_time_ms` as the floor time for that point.
- If a later stamp repeats the same `(H, hash)` with the same time: no-op.
- If a later stamp repeats `(H, hash)` with a **different** time: warn (same mismatch policy); keep the first committed time for determinism (or document “last wins” and test both replicas the same—prefer **first wins** so roots cannot flip).
- `floorPointLocked` / readers used by seal return `(Height, Hash, TimeMs)`.

Until step 5, seal/drain may still use the map; this step only makes floor time available and tested.

### Test plan

Gate for [step 5](#step-5-seal-and-drain-read-carried--floor-times-only).

- [x] After a heartbeat/ack (or start) that raises F to `(H, hash)` with time `T`, `floorPoint` / new accessor returns `TimeMs == T` with the map cleared afterward.
- [x] Two stamps same `(H, hash)` same `T` → stable `TimeMs`.
- [x] Second stamp same `(H, hash)` different `T` → warn; floor `TimeMs` unchanged (first wins); both replicas agree.
- [x] Existing height-only floor tests still pass (time 0 on old stamps until compose always fills).

**Policy:** first **non-zero** `TimeMs` wins for a floor `(H, hash)`. A legacy raise with `0` may be filled by a later confirm; a later disagree warns and keeps the first non-zero.

---

## Step 5. Seal and drain read carried / floor times only

[↑ Steps](#steps)

### Description

Switch decision clocks off the header map:

| Call site | New source |
|-----------|------------|
| `stateClockLocked` / `floorTimeMsLocked` for seal `now` | Floor point `TimeMs` at seal nonce |
| `confirmHeaderMsLocked` | `rec.ConfirmedAtTimeMs` (carried) |
| `timeoutWindowLocked` (drain / `TimeoutDue` anchor) | `rec.StartedAtTimeMs` / `ConfirmedAtTimeMs` for the reason |
| `liveTimeoutDueAtDrainLocked` | `now` from floor `TimeMs`, anchors from record |

Rules:

- If floor `TimeMs == 0` or required record time is `0`, fail closed with a **non-pending** error (e.g. not armed / not ready), or skip seal candidate—**not** `ErrHeaderPending`. Prefer the same deterministic skip/fail both replicas get from the log alone.
- Remove use of `stampTimeMsLocked` → map/`StoredAt` from these paths.
- Pre-apply `withResolvedDecision` wait may still run until step 6; seal/drain themselves must not read the map.

Gateway `TimeoutDue` / verifier answer may keep using the map for **trigger/answer** policy in this step (out of apply). Optionally point anchors at carried record times when non-zero; not required to gate step 6.

### Test plan

Gate for [step 6](#step-6-drop-pre-apply-map-wait-and-diffrecordheadertimes).

- [x] Auto-seal Finished clock gate: equal roots on two machines with **empty maps**, identical carried start/confirm/floor times in the log.
- [x] Drain credit vs refund flips with carried times only (map empty); matches previous map-based outcome when times agree.
- [x] Missing carried floor time → no `ErrHeaderPending`; deterministic error or no-op seal documented by test.
- [x] Prior header-time seal/drain tests updated to seed stamps’ `observed_time_ms` instead of (or in addition to) the map.

**Seal / drain lag.** Seal and drain read the carried `TimeMs` of the newest floor point whose height is at least `SealDrainFloorLagBlocks` (4) below the current floor. The latest floor is one host stamp, and the strong proof is not in the protocol yet. Dispute handling lands later. Until then, four blocks (2×`D`) of later floor movement sit in the log before that height's time can move money, which is long enough for a mismatch to have been marked. A fresh raise does not become the settlement clock. A header-map row does not supply this time, so two replicas settle the same way. Two stamps can still put a fabricated time on the lagged point; the follow-up is [stamp-time-raise-bound-plan.md](stamp-time-raise-bound-plan.md): log a raise of more than 45 s and keep the carried time, and have the gateway and verifiers drop a stamp more than 30 s ahead of their wall clock.

**Timeouts.** `TimeoutDue` reads the carried `TimeMs` of the current floor, not the map. When a header polled later disagrees with that claimed time, the node logs it. The dispute that lands later rolls back a timeout that was decided on the claimed time.

---

## Step 6. Drop pre-apply map wait and `DiffRecord.HeaderTimes`

[↑ Steps](#steps)

### Description

Remove the seal/drain dependency on map snapshots:

1. `decisionKindsLocked` / `collectDecisionStampsLocked` / `withResolvedDecision` wait / `waitHeights` for seal and drain: delete or make no-ops.
2. Remove `DiffRecord.HeaderTimes` / `HeaderTimesKnown` write and replay seed path (or leave fields unused and stop setting them—prefer delete to avoid dead code).
3. `ApplyLocalPersisted` / `ApplyLocalPersistedRecord` apply seal/drain from carried + floor times only.
4. Delete tests that required `HeaderTimes` rows for timeout (already obsolete) and for drain/seal replay.

Apply of any diff must not return `ErrHeaderPending` because the map lacks a row.

### Test plan

Gate for [step 7](#step-7-remove-apply-path-header_pending).

- [x] Seal-nonce apply with empty map and no `HeaderTimes` on the record succeeds when stamps carried times.
- [x] Drain apply / replay with empty map succeeds; root matches a replica that never had a map.
- [x] `waitHeights` / `EnsureHeights` are not called from apply (spy or remove symbols and fix compile).
- [x] Challenge catch-up applying a seal/drain page does not fail with `ErrHeaderPending` for map miss (host-level or state-level test).

---

## Step 7. Remove apply-path `header_pending`

[↑ Steps](#steps)

### Description

Clean surfaces that treated map lag as “cannot serve” / refusal yes:

1. State apply: no remaining `ErrHeaderPending` returns for seal/drain/timeout (timeout already done).
2. Transport: stop tagging challenge/catch-up failures as `header_pending` when the cause was map miss (delete dead branches if none remain).
3. `classifyChallenge` / `executorUnreachable` / `finishRefusedChallenge`: do **not** treat `ErrHeaderPending` as accept-refusal for map lag. If the error can no longer appear from apply, simplify to generic unreachable rules only.
4. Remove `RetryWhileHeaderPending` / diff_writer retries if unused.
5. Keep verifier-local miss wait (`AnswerWait`) for answering challenges from the map.
6. Update [async-header-time-revalidation.md](async-header-time-revalidation.md) Issue 5 to **fixed**.

### Test plan

Gate for [step 8](#step-8-protocol-bump-for-new-escrows).

- [x] `classifyChallenge` with `ErrHeaderPending` is not a yes vote **or** the error is unreachability from apply in tests (assert production path cannot return it on catch-up with empty map).
- [x] Refusal progress / challenge test: executor with empty map behind on feed still returns a receipt after catch-up of stamped diffs (or fails for a non-map reason).
- [x] No test in `state` / `host` expects apply `ErrHeaderPending` for missing header time.
- [x] Issue 5 marked fixed in the revalidation doc.

---

## Step 8. Protocol bump for new escrows

[↑ Steps](#steps)

### Description

Keep `DevshardStateRootAndProtocolVersion` at **v7** (no separate v8 tag). On v7, apply **rejects** stamped messages with `observed_time_ms <= 0` (start, confirm, finish, heartbeat, height ack) after height-sync checks — same gate as `StartRequiresFloor`.

1. `StampRequiresTimeProtocolVersion` = `v7` (with `StartRequiresFloorProtocolVersion`).
2. Old tags (`v6` and non-numeric): keep accepting `0` until those sessions settle. **Practical rule:** ship steps 1–7 with compose filling times on all tags; step 8 only makes zero invalid on v7+. In-flight journals created after compose fill already have times.
3. Document rollout: no migrate of journals that lack times; those escrows must finish on a pre-reject binary or be abandoned.
4. State-root / canonical bytes: carried times stay **omitted** from the hashed inference entry on v7 (heights/hashes only).

### Test plan

Final gate; plan complete when every box is checked.

- [x] v7: start with `observed_time_ms == 0` → apply error (not pending).
- [x] v7: full start → confirm → finish → auto-seal path with empty map; roots equal across replicas.
- [x] Old protocol tag fixture (`v6`) with zero times still loads/replays per documented legacy rule.
- [x] Version constant and approved_versions / upgrade notes mention `StampRequiresTime` on v7 (no v8 bump).
- [x] Revalidation + this plan status: all steps Done.

**v7 choices:** `DevshardStateRootAndProtocolVersion` / `StampRequiresTimeProtocolVersion` = `v7`. A stamped message (`observed_height > 0`) with `observed_time_ms <= 0` is `ErrStampTimeMissing`. Carried `StartedAtTimeMs` / `ConfirmedAtTimeMs` stay **omitted** from the canonical inference entry (root still commits to heights/hashes only). Journals that lack times are not migrated—finish on the old binary or abandon.

## Rollout

New escrows on v7 (`approved_versions.name` / `DEVSHARD_VERSION=v7`). Compose fills times on all tags so journals gain times; v7 rejects zeros. Old `v6` sessions without times are not migrated.
