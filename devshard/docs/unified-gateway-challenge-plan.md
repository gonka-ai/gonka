# Implementation plan: unified gateway challenge path

**Status:** not started  
**Branch:** `feat/devshard-unified-gateway-challenge`  
**Design:** [proposals/unified-gateway-challenge.md](./proposals/unified-gateway-challenge.md)  
**Depends on:** [signature-verification.md](./signature-verification.md), [chat-frame-sparse-signature-plan.md](./chat-frame-sparse-signature-plan.md) (esp. `ChatFrameEvidence`), [public-validation-assignment-plan.md](./public-validation-assignment-plan.md) (§ Chat-frame mismatch votes)

**Open concerns:** [unified-gateway-challenge-open-concerns.md](./unified-gateway-challenge-open-concerns.md) lists C1–C16; **C1 and C2 are resolved in this plan** (Step 8); **C3 is resolved in Step 12** by landing the MLNode tokenize client from [#2093](https://github.com/gonka-ai/gonka/pull/2093); **C4 is resolved in Step 15** (Branch A rollout gate); **C5 is resolved by referring to [speculative-proxy.md](./speculative-proxy.md)** (no new reconnect path); **C6 is log-only for now** ([Step 2b](#step-2b-protocol-gate-and-structural-strike-logging)), chain penalty in [Step 16](#step-16-chain-side-structural-strike-penalty); **C7: observe-mode challenges are deferred** (WARN/metric only; no vote collection); **C8–C9: durable evidence bound to the winning attempt** ([Step 6](#step-6-gateway-evidence-capture)); **C10: withhold Finish when strike-eligible** ([Step 2](#step-2-applychallenge-skeleton) / gateway compose); **C11: span evidence cap derived from Join/SignEvery** (never overflow); **C12: challenge/collection immediate; sealed → votes refused** ([Step 4](#step-4-gateway-collection-skeleton)); **C13: final signed count = `completion_tokens` via tail-frame bump** ([Step 7](#step-7-align-the-signed-token-count-with-completion-tokens)); **C14: `ValidationFee` + owed store (not InferenceRecord)** ([Step 14](#step-14-case-3-gateway-paid-trigger)); **C15: Case 2 uses record / signed `max_tokens`** ([Step 12](#step-12-case-2-context-limit)); **C16: public-validation chat-frame section aligned** ([public-validation-assignment-plan.md](./public-validation-assignment-plan.md)). Read the rest before starting Steps 2b, 6, 7, 8, 12 and 14.

**Not in this tree (checked):** #2088 (`MsgChallenge`, `VerifyChallenge`, `emptyBodyVerdict`) and #2093 (`ContextLimitCheck`, MLNode `/tokenize`, `MaxModelLen`) are absent from the branch. Nothing here may assume they landed as whole PRs. Step 11 re-implements `MaxModelLen` parsing itself. **Step 12 does port the MLNode tokenize piece from #2093** (`common/validation.ContextLimitCheck` → vLLM `/tokenize`, no prefill / no generation) into Branch A — do not invent a second tokenizer client.

Each step lands alone. **Do not start the next step until that step’s tests are green.** The summary table is the source of truth for progress.

## Decisions fixed by this plan

| Topic | Decision |
| --- | --- |
| Empty chunk | In a **signed** stream: Rule 1 empty-content `data:` (spill-exempt when oversized), or Rule 2 zero-content only-`[DONE]` span. Not `DoneWithoutFinish` with content. See [Step 8](#step-8-case-1-empty-chunk). |
| Evidence is a *span*, not a whole body | Proof of a bad chunk or a wrong signed count is the bytes between two signatures plus the SHA-256 midstate at the earlier one (see [Span evidence](#span-evidence)). No full body, no prompt. |
| Fault grades | **Strike** only for this plan: challenge runs, votes collected, applied when weight clears the threshold. Soft / below-threshold suspicions are **WARN + metric only** — **no observe-mode challenge** ([C7](./unified-gateway-challenge-open-concerns.md#c7); deferred). |
| Finish vs signed count | Signed count must equal `Finish.OutputTokens`. Any difference on a complete stream → WARN + metric. A **strike challenge** only when `Finish.OutputTokens * 10 >= signed_count * 12` (×1.2) **and** the stream was complete. Below ×1.2: no `RunChallenge`. |
| Span proofs are strikes | Empty chunk, and "signed count N but span holds fewer content tokens", are exact proofs under the shared classifier. They are strikes with no ratio. |
| Below-strike result | **Not applied on chain.** `applyChallenge` refuses the tx unless fault weight > `VoteThreshold` (same as `applyErrorMiss`). So there is no mark flag, no lock-out, and a gateway can retry. `InferenceRecord` gets no new field. Applied strikes bump `Invalid` and are **logged** now ([Step 2b](#step-2b-protocol-gate-and-structural-strike-logging)); settlement structural counters + chain penalty come in [Step 16](#step-16-chain-side-structural-strike-penalty). |
| Strike gating | Strikes reach the chain only on sessions at or after `ChallengeProtocolVersion`; before it the gateway starts **no** structural challenge (WARN only if a detector would have fired). |
| Empty | Rule 1: empty-content `data:` (spill-exempt when oversized). Rule 2: signed span with **zero content tokens** that is only `[DONE]` — same as the sparse sink (`DoneWithoutContentSendsNothing`). Content then `[DONE]` without `finish_reason` stays the existing `DoneWithoutFinish` **WARN**, not an empty-chunk strike. See [Step 8](#step-8-case-1-empty-chunk). |
| Tokenizer | Case 2 branch A uses the **MLNode tokenize endpoint**, landed from [#2093](https://github.com/gonka-ai/gonka/pull/2093) (`ContextLimitCheck` / vLLM `/tokenize`). A host whose MLNode lacks it votes `NONE` (against punishing), never a strike. |
| Cut stream | Never evidence for a Finish-vs-count challenge. Only a complete signed stream qualifies. |
| Case 2 payload | Branch A (claimed sum > limit) re-verifies `InputTokens`: the request goes to voters for tokenizing only. Branch B (sum fits, signed context error) carries no prompt. Case 1 never carries a prompt. |
| Signed vs unsigned path | See [Signed vs unsigned streams](#signed-vs-unsigned-streams). A chunk-signed inference uses Case 1 evidence. With chat-frame signing disabled, empty streams are not detected structurally, and token-count mismatch goes through Case 3 (full validation). |
| Gateway evidence durability | Tail / complete flag / span violations live in a **`ChallengeEvidenceStore`** (memory / SQLite / Postgres, same as the vote store) so HA failover does not drop the challenge ([Step 6](#step-6-gateway-evidence-capture), [C8](./unified-gateway-challenge-open-concerns.md#c8)). |
| Hedge / winner binding | Evidence is keyed by `(escrow, inference, executor)`; challenges use only the **winning** attempt’s row. Loser rows are never attached to the applied Finish ([C9](./unified-gateway-challenge-open-concerns.md#c9)). |
| Finish vs structural strike ([C10](./unified-gateway-challenge-open-concerns.md#c10)) | If the gateway has **strike-eligible** evidence, it **does not put `MsgFinishInference` in the diff**. Structural challenge runs first. Finish is composed only after the strike path clears (no invalidate). Validation never sees a `Finished` record that should have been struck. Structural and validation stay separate kinds. |
| Span evidence cap ([C11](./unified-gateway-challenge-open-concerns.md#c11)) | **Derive** the per-span retention / wire budget from `Join` and `SignEvery`. An allowed schedule must never produce a span that overflows evidence. Reject schedules whose derived need exceeds the absolute RPC/message ceiling. Do **not** silently drop oversized spans for a legal schedule. Covered by the Step 6 C11 test block (formula, admission, near-budget retain+strike, no silent drop, voter over-budget reject). |
| Challenge timing ([C12](./unified-gateway-challenge-open-concerns.md#c12)) | Start strike challenge and vote collection **immediately** on detection (withhold Finish). Do not wait on seal. If the inference **seals** before apply, further votes / `MsgChallenge` are **refused** — no long retry loop past seal. |
| Final signed count ([C13](./unified-gateway-challenge-open-concerns.md#c13)) | Intermediate frames: event-based. **Final / tail frame:** executor sets signed `token_count` = `completion_tokens` (bump if event count lags). Shared helpers for signer / gateway / voter. |
| Paid validation fee ([C14](./unified-gateway-challenge-open-concerns.md#c14)) | `ValidationFee` on config; owed marker in durable store (not `InferenceRecord`); Diff debit under settle barrier. |
| Effective `max_tokens` ([C15](./unified-gateway-challenge-open-concerns.md#c15)) | Case 2 uses record / signed start value (post-gateway default and cap), never the client’s omitted raw field. |
| Public-validation wording ([C16](./unified-gateway-challenge-open-concerns.md#c16)) | [Chat-frame mismatch votes](./public-validation-assignment-plan.md#chat-frame-mismatch-votes) names the same kinds as this plan (`EMPTY_CHUNK`, `SIGNED_COUNT_MISMATCH`, `TOKEN_COUNT`). |

---

## Signed vs unsigned streams

Chat-frame join/sign is optional per inference (gateway enable + session `ChatFrameJoin` / `ChatFrameSignEvery`). The challenge path splits on whether that inference actually produced a signed Chat stream.

| Inference | What the gateway has | Empty stream | Token-count / output mismatch | What revalidation needs |
| --- | --- | --- | --- | --- |
| **Chunk-signed** (`ChatFrames` non-nil and at least one verified frame) | One retained evidence set: tail `ChatFrameEvidence` and any span-violation snapshots from that stream | Case 1 `EMPTY_CHUNK` (span evidence) when a signed span proves it | Case 1 `SIGNED_COUNT_MISMATCH` / `TOKEN_COUNT` from frame evidence (no body fetch) | Structural kinds: evidence only. No executor payload. |
| **Unsigned** (signing disabled for the inference, or no signed frame) | No Chat-frame evidence (`ok == false`) | **Not detected** structurally. No empty-chunk challenge. Left to ordinary sampling / nothing. | Goes through **Case 3 full validation** on the same bus (`VALIDATION`), not Case 1 | The record’s **response hash** (full response hash already on the inference) is enough for validators to re-check the body once they have the payload. |

**Known gap (unsigned Case 3):** if the executor does not return the payload when validation / a paid challenge asks for it, that silence is **not** counted as cheating under this plan. Validators cannot re-hash what they never receive, and withholding is not a structural strike. Treat as a known gap (same class as today’s payload-unavailable validation outcomes); do not invent a new “silent executor = invalid” rule here.

---

## Delivery order

| Phase | What lands | Cases covered |
| --- | --- | --- |
| **A. Structure** | Proto, strike-only apply, RPC, gateway collection (**strike only**), identity, vote store | Scaffold for all |
| **B. Case 1** | Evidence-only kinds: empty chunk, signed-count-vs-span, Finish-vs-signed-count | No ML node, no executor fetch |
| **C. Case 2** | Context length: recount input tokens (A) / signed-error contradiction (B) | Tokenize only, no generation |
| **D. Case 3** | Full validation reached from the same RPC; gateway-paid trigger | Same as full validation |
| **E. Rollout** | Operator / gateway enablement for Branch A tokenize strikes ([C4](./unified-gateway-challenge-open-concerns.md#c4)) | Docs + gateway gate |
| **F. Chain strike** | Inference-chain penalty for structural strikes ([C6](./unified-gateway-challenge-open-concerns.md#c6)) | Later; log-only until then |

---

## Implementation status

| Step | Work | Status |
| --- | --- | --- |
| [1](#step-1-challenge-protos-and-domain-tags) | Challenge protos, kinds, evidence oneof, domain tags | Not started |
| [2](#step-2-applychallenge-skeleton) | `applyChallenge` (strike-only); gateway **withholds Finish** when strike-eligible ([C10](./unified-gateway-challenge-open-concerns.md#c10)) | Not started |
| [2b](#step-2b-protocol-gate-and-structural-strike-logging) | Protocol gate for strikes; structural strikes **logged** (chain penalty later in [Step 16](#step-16-chain-side-structural-strike-penalty)) | Not started |
| [3](#step-3-verifychallenge-rpc-skeleton) | `VerifyChallenge` RPC + host dispatch by kind | Not started |
| [4](#step-4-gateway-collection-skeleton) | Gateway collect / filter / send; **immediate** strike collection; sealed refuses votes ([C12](./unified-gateway-challenge-open-concerns.md#c12)) | Not started |
| [5](#step-5-durable-vote-store) | One kept vote per inference (memory / SQLite / Postgres) | Not started |
| [6](#step-6-gateway-evidence-capture) | Durable evidence; winner bind; **span budget from Join/SignEvery** ([C8](./unified-gateway-challenge-open-concerns.md#c8)–[C11](./unified-gateway-challenge-open-concerns.md#c11)) | Not started |
| [7](#step-7-align-the-signed-token-count-with-completion-tokens) | Executor signs a count equal to `completion_tokens` | Not started |
| [8](#step-8-case-1-empty-chunk) | Case 1: empty chunk (span evidence) | Not started |
| [9](#step-9-case-1-signed-count-vs-span-content) | Case 1: signed count N, span holds fewer tokens | Not started |
| [10](#step-10-case-1-finish-vs-signed-count) | Case 1: Finish vs signed count (WARN below ×1.2; strike at ×1.2) | Not started |
| [11](#step-11-case-1-integration-and-abuse) | Case 1: offline executor, forged / replayed evidence, metrics | Not started |
| [12](#step-12-case-2-context-limit) | Case 2: governance `--max-model-len`, input recount, signed-error contradiction | Not started |
| [13](#step-13-case-3-validation-kind-on-the-bus) | Case 3: validation kind reuses full-validation pipeline | Not started |
| [14](#step-14-case-3-gateway-paid-trigger) | Case 3: gateway-initiated paid validation | Not started |
| [15](#step-15-rollout-guide-branch-a-tokenize) | Rollout guide: Branch A tokenize capability gate ([C4](./unified-gateway-challenge-open-concerns.md#c4)) | Not started |
| [16](#step-16-chain-side-structural-strike-penalty) | Chain-side structural strike penalty ([C6](./unified-gateway-challenge-open-concerns.md#c6)) | Not started (after Steps 1–15) |

---

## Span evidence

The sparse signature covers a **running hash of the whole uncompressed prefix** plus a cumulative token count. A chunk cannot be checked alone against it, and one signature may cover up to `SignEvery` chunks (default 13, max 4096). So a proof of "this chunk is bad" is:

| Part | Why |
| --- | --- |
| `prev`: previous verified `ChatFrameEvidence` (or "stream start": count 0, hash = `newChatStreamHash(escrow, inference, promptHash)` digest) | Anchors the span start. Verified like any frame. |
| `prev_midstate`: `encoding.BinaryMarshaler` state of the SHA-256 at `prev` | Lets the voter continue hashing without the earlier bytes. Voter checks `midstate.Sum() == prev.content_hash`; it cannot be forged without breaking SHA-256. |
| `span_bytes`: uncompressed bytes from `prev` to `cur` | The only content sent. Budget is **derived from `Join` / `SignEvery`** ([C11](./unified-gateway-challenge-open-concerns.md#c11)); a legal schedule never overflows. |
| `cur`: the signed `ChatFrameEvidence` that ends the span | The executor’s signed claim about the span. |

**Span budget (C11 — never overflow)**

Worst case between two signatures is `SignEvery` chunks. Each chunk’s uncompressed wire size is bounded by the sink: content tokens are joined (`Join`), and a single unfinished SSE event spills at `chatGzipCoalesceMax` (16 KiB). Use one shared helper, e.g.:

```text
MaxBytesPerChunk(Join) = Join * chatGzipCoalesceMax   // conservative upper bound
SpanEvidenceBudget(Join, SignEvery) = SignEvery * MaxBytesPerChunk(Join) + SpanEvidenceSlack
```

(`SpanEvidenceSlack` covers finish/usage/`[DONE]` tails on the last chunk — small fixed constant.)

Rules:

1. **`SpanEvidenceBudget(Join, SignEvery)` is the retention and challenge wire cap** for that inference’s schedule — not a fixed global 256 KiB that silently drops.
2. **Schedule admission:** when setting session / per-inference `ChatFrameJoin` / `ChatFrameSignEvery`, compute the budget. If it exceeds `MaxSpanEvidenceAbsolute` (hard RPC / store ceiling; name and set in Step 6), **reject the schedule** (config / create / enable path). Do not run chat-frame signing with a schedule that cannot fit evidence.
3. **Capture path:** for an admitted schedule, retain the full span. **Never** mark “oversized / drop / no challenge” because the buffer grew — that would be a bug (budget miscalc or executor violating coalesce). Log ERROR and treat as infra failure, not as “skip strike”.
4. Defaults (`Join=5`, `SignEvery=13`) must satisfy the absolute ceiling; assert in a unit test.
5. **Required tests (C11)** — Step 6 is not done until these are green (see Step 6 test table). Cover: formula, default fit, admission reject, admitted schedule retains a near-budget span and can still strike, no silent drop path, voter rejects over-budget evidence.

Voter: verify both signatures via `SlotActors`; restore midstate, check its digest equals `prev.content_hash`; hash `span_bytes`, check equals `cur.content_hash`; then run the **shared** classifier (`scanSSE`, same code the signer and gateway use) on the span. Reject evidence whose `span_bytes` length exceeds the budget for the record’s schedule. No executor dial, no prompt (the prompt hash is already on the record).

Finish-vs-count (Step 10) needs no span: tail `ChatFrameEvidence` only.

---

## Phase A — Structure

Land the bus with stub kind handlers. No production trigger opens a challenge yet.

### Step 1. Challenge protos and domain tags

[Status](#implementation-status).

**Proto / types** (new field numbers on the active `devshard/v*`)

- `ChallengeKind`: `EMPTY_CHUNK`, `SIGNED_COUNT_MISMATCH`, `TOKEN_COUNT`, `CONTEXT_LIMIT`, `VALIDATION` (plus `UNSPECIFIED`).
- `ChallengeFault`: `NONE`, `STRIKE`. Reserve `OBSERVED` in the enum if useful for a **future** observe-mode challenge ([C7](./unified-gateway-challenge-open-concerns.md#c7)), but **do not emit or collect it in this plan** — soft suspicions stay gateway WARN/metric only. A vote carries the grade it computed so apply stays deterministic.
- Evidence oneof on the verify request:
  - `ChatFrameEvidence` wire form (`escrow_id`, `inference_id`, `content_hash`, `token_count`, `sig`) — tail evidence.
  - `ChatFrameSpanEvidence` (`prev`, `prev_midstate`, `span_bytes`, `cur`) — see [Span evidence](#span-evidence).
  - `ValidationEvidence`: inference id + paid/owed flag only.
  - `RequestEvidence` (Case 2 branch A only): request bytes, `model`, epoch; size-capped.
  - `ContextErrorEvidence` (Case 2 branch B): `ChatFrameSpanEvidence` containing the error event, plus `input_tokens`, `max_tokens`, `model` (all re-checked against the log).
- `ChallengeVote` / `ChallengeVoteContent` / `MsgChallenge`. `MsgChallenge` carries only strike votes.
- **No** `InferenceRecord` field. A successful strike invalidates without relying on a prior `Finished` apply when the gateway withheld Finish ([C10](./unified-gateway-challenge-open-concerns.md#c10)).

**Signing** ([signature-verification.md](./signature-verification.md))

- One `CanonicalSignedBytes` helper for `ChallengeVoteContent`, unique domain (e.g. `devshard.challengevote.v1`). The vote content binds `kind`, `fault`, `inference_id`, `ResponseHash`.
- Classify in `signed_preimage_test.go`. Chat-frame evidence keeps `devshard.chatframe.v1`; do not re-encode it.
- Host vote identity via `SlotActors.Allows` (apply path: `hostSignerAllowedLocked`); executor self-vote refused at apply.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestSignedProtoPreimagesAreNotInterchangeable` (extended) | Challenge vote preimage does not verify as validation / timeout / error-miss / chat-frame |
| `TestChallengeVoteContent_DomainAndFields` | Expected fields; domain prefix present |
| `TestChallengeKind_WireRoundTrip` | Kind + evidence oneof round-trip |
| `TestSpanEvidence_WireRoundTrip` | Midstate and span survive pb round-trip |

**Done when:** types compile; preimage CI green; no behaviour change.

---

### Step 2. `applyChallenge` skeleton

[Status](#implementation-status).

State machine applies `MsgChallenge`, **strike-only**. Structural strikes and ML validation stay **separate** (different txs / tallies). [C10](./unified-gateway-challenge-open-concerns.md#c10) is fixed on the **gateway compose path**, not by merging kinds.

**Gateway rule (C10 — required):** if the gateway has **strike-eligible** evidence for an inference (empty chunk, signed-count-vs-span, token ×1.2, context Branch B, …), it **must not put `MsgFinishInference` in the session diff**. Hold the executor-signed Finish locally if needed for comparisons (e.g. Step 10), but do not apply it on chain until the structural path clears.

1. Detect strike-eligible evidence → persist evidence (Step 6) → **withhold Finish** → `RunChallenge` (strike).
2. Strike weight `> VoteThreshold` → `MsgChallenge` invalidates; **Finish is never composed** for that inference.
3. Challenge clears (below threshold after retries, or voters all `NONE`, or collection ends with no invalidate) → gateway **then** may compose Finish as today (honest / not struck).
4. Soft WARN-only cases (below ×1.2, etc.) do **not** withhold Finish.

This way a record never becomes `Finished` / `Validated` / `Challenged` while a structural strike is still owed, so sampled validation cannot race ahead of a signed-count lie.

**`applyChallenge` (state machine)**

- Verify each vote: slot in group, one per address, signature recovered then `hostSignerAllowedLocked`, binds the record identity / hashes the kind requires, voter is not the executor, `fault == STRIKE`. Any bad vote → refuse the whole tx (like `applyErrorMiss`).
- Sum strike weight (`addressToSlotCount`). `<= VoteThreshold` → refuse (`ErrInsufficientVotes`). **Nothing is recorded**, so the gateway may retry with more votes.
- `> VoteThreshold` → **Invalidated**, with accounting aligned to today’s invalidate path (`resolveChallengeTalliesLocked` / `applyErrorMiss` unwind):
  - Refund / restore escrow cost for that inference (`Balance += ActualCost` or the Started equivalent when Finish was withheld — pick the same clamp rules the unfinished-timeout path uses when there is no `Finished` yet; document the chosen branch in the commit);
  - `hs.Invalid++`;
  - `hs.Validated -= …` only if passes were credited (normally 0 when Finish was withheld);
  - Do not require status `Finished`. Accept **Started** (receipt present, Finish withheld) **or** `Finished` (legacy / Finish already applied before this binary). Refuse `Validated` / `Challenged` / `Invalidated` / **sealed** (sealed → votes / apply no longer accepted — [C12](./unified-gateway-challenge-open-concerns.md#c12)). With C10, the gateway should not reach Validated/Challenged while a strike is pending.
- Kind is recorded in the log line only.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestApplyChallenge_AboveThresholdInvalidates` | Strike weight > threshold → Invalidated, balance restored |
| `TestApplyChallenge_FromStartedWhenFinishWithheld` | Started + withheld Finish → Invalidated; no Finish in log |
| `TestApplyChallenge_AccountingMatchesRule` | Cost / Invalid / Validated deltas for Started and Finished cases |
| `TestApplyChallenge_BelowThresholdRefusedAndRetriable` | Refused, record unchanged, a later tx with more votes applies |
| `TestApplyChallenge_NoneVoteRejected` | `NONE` (and any reserved `OBSERVED`) votes in a tx → refused |
| `TestApplyChallenge_RejectsExecutorVote` | Executor address vote fails the tx |
| `TestApplyChallenge_RejectsBadSigOrDuplicate` | Whole tx refused |
| `TestApplyChallenge_ValidatedChallengedRefused` | Validated / Challenged → refuse (gateway must not rely on striking after validation) |
| `TestApplyChallenge_SealedRefused` | Sealed record → error |
| `TestApplyChallenge_StateRootUnchangedOnRefuse` | Refused tx leaves root identical |
| `TestGateway_WithholdsFinishWhenStrikeEligible` | Strike evidence → no `MsgFinishInference` in diff until challenge clears |
| `TestGateway_EmitsFinishAfterStrikeClears` | Below-threshold / NONE → Finish composed afterward |
| `TestGateway_DoesNotWithholdFinishOnWarnOnly` | Soft mismatch → Finish still composed |

**Done when:** `go test ./state/` (+ gateway compose tests for withhold) green; no RPC yet. Document the protocol version name in the commit (new tx type needs an approved bump). Resolves [C10](./unified-gateway-challenge-open-concerns.md#c10).

---

### Step 2b. Protocol gate and structural-strike logging

[Status](#implementation-status).

The protocol gate lands here. **Chain-side penalty for structural strikes does not** ([C6](./unified-gateway-challenge-open-concerns.md#c6)): for now we only **log** (and metric) them. A dedicated chain strike lands later in [Step 16](#step-16-chain-side-structural-strike-penalty).

**Protocol gate**

- A new named constant `ChallengeProtocolVersion`. `MsgChallenge` is refused (`ErrUnsupportedProtocol`) on any session whose stamped protocol version is older. Hosts on an older session answer `unsupported_protocol`; the gateway never builds a strike for it.
- **Before the gate:** the gateway starts **no** structural challenge (no strike collection, no observe collection). Detectors may still WARN; Finish compose stays as today. **From the gate:** `STRIKE` challenges apply (Invalidated via `applyChallenge`); Finish withheld while strike-eligible ([C10](./unified-gateway-challenge-open-concerns.md#c10)).
- Step 7’s aligned signed count becomes mandatory at the same version. Steps 8–12 strikes are gated by it.
- The version name is documented in this step’s commit (a new tx type needs an approved bump).

**Logging only (this step — no new chain penalty)**

- On an applied structural strike: bump the existing host `Invalid` (same as today’s ML-validation invalid, so an old chain is not worse off) **and** emit a structured **WARN** / metric with `kind` (`empty_chunk`, `signed_count`, `token_count`, `context_limit`), escrow, inference id, executor address / slot.
- Do **not** yet add `invalid_structural` / per-kind fields to settlement or require the inference-chain module to interpret them. Settlement bytes stay as today for this step.
- `InferenceRecord` still gets no new field.
- Operators / alerts can act on the log and metric; there is no separate structural slash / reputation effect until Step 16.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestApplyChallenge_RefusedBeforeProtocolGate` | Old session → `ErrUnsupportedProtocol` |
| `TestVerifyChallenge_UnsupportedProtocolOnOldSession` | Host answers `unsupported_protocol` |
| `TestGateway_NoStrikeOnOldSession` | Gateway never builds a `MsgChallenge` |
| `TestGateway_NoChallengeBeforeProtocolGate` | Pre-gate session → no `RunChallenge` / no MsgChallenge (WARN ok) |
| `TestApplyChallenge_StructuralStrikeLogsAndBumpsInvalid` | Applied strike → `Invalid++`, WARN + metric with kind; no new settlement fields |
| `TestStateRoot_UnchangedForPreGateSessions` | Pre-gate roots and snapshots byte-identical |

**Done when:** gate + log/metric path green. Resolves the “what does the chain do now?” part of [C6](./unified-gateway-challenge-open-concerns.md#c6) as **log only**; chain penalty deferred to Step 16.

---

### Step 3. `VerifyChallenge` RPC skeleton

[Status](#implementation-status).

- `SessionService.VerifyChallenge`: owner-only (SeedHeightSync style), `RPCWeightVerify`, large-message mux, proxy heavy ACL. Evidence size caps enforced at admission (span cap, request cap). Request bytes are accepted only for `CONTEXT_LIMIT` branch A.
- Request: `inference_id`, `ChallengeKind`, evidence, catch-up diffs.
- Host: bind session, ensure Finish visible, dispatch per kind. Each kind has a registered stub that returns `kind_not_ready` until its own step lands; unknown kind → `unsupported_kind`.
- Response: pending \| reject(cause) \| vote (signed; fault = `NONE` \| `STRIKE`). `NONE` votes are signed so the gateway can verify them before deciding the outcome.
- Follow [signature-verification.md](./signature-verification.md) §5.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestVerifyChallenge_OwnerOnly` | Group member / warm key of member cannot open |
| `TestVerifyChallenge_UnsupportedKind` | Reject cause; no vote stored |
| `TestVerifyChallenge_KindNotReady_PerKind` | Each unimplemented kind → `kind_not_ready`; implemented kinds are not |
| `TestVerifyChallenge_CatchUpAppliesFinish` | Cold host applies catch-up then answers |
| `TestVerifyChallenge_OversizeEvidenceRejected` | Span over cap → reject |
| `TestRPC_VerifyChallenge_WeightAndEndpoint` | In endpoint set / weight table / traffic |

**Done when:** `go test ./transport/... ./host/` green.

---

### Step 4. Gateway collection skeleton

[Status](#implementation-status).

Mirror timeout / error-miss collection. **Strike mode only** for this plan ([C7](./unified-gateway-challenge-open-concerns.md#c7): no observe-mode challenge).

**Immediate challenge ([C12](./unified-gateway-challenge-open-concerns.md#c12) — required)**

- On strike-eligible detection: withhold Finish (C10) and **start `RunChallenge` at once** — do not defer until Finish bind, seal proximity, or a later sweep.
- Collection is a short, prompt round: ask every host except executor; brief retry for pending / 429 / 503; early-exit when the outcome is settled **on slot weight** (stop when strike weight > `VoteThreshold`, or when remaining unasked weight cannot reach it). Verify each vote before counting (#2056 pattern). Send `MsgChallenge` under settle barrier; `FeePerNonce`.
- **Sealed = hard stop.** If the inference seals while collection is in flight (or before apply): stop asking; do not count late votes; `MsgChallenge` / apply **refused** (same as Step 2 sealed refuse). Outcome `incomplete` or `sealed` — **not** an accusation, and **not** a cue to keep retrying past seal. Votes are simply not accepted anymore.
- Soft suspicions (below ×1.2 token gap, underbill, unsigned error, …) **do not** call `RunChallenge` — gateway WARN + metric only.
- Outcomes: `invalidated`, `none`, `incomplete`, `sealed`, `no_votes`, `nonce_cap`, `failed`, `unsupported_protocol`.
- **No production detector calls this yet.**

**Tests**

| Test | Asserts |
| --- | --- |
| `TestCollectChallengeVotes_EarlyExitByWeight` | Stops once strike weight cannot change outcome; multi-slot hosts weighted correctly |
| `TestCollectChallengeVotes_DropsBadSig` | Forged vote not counted |
| `TestRunChallenge_StrikeSendsMsgChallenge` | Diff contains MsgChallenge when strike weight > threshold |
| `TestRunChallenge_NoObserveMode` | Soft path never starts collection / never emits a diff |
| `TestRunChallenge_StartsImmediatelyOnDetection` | Strike evidence → `RunChallenge` without waiting for Finish compose / seal |
| `TestRunChallenge_SealedStopsCollection` | Seal mid-collection → no further asks; outcome sealed/incomplete; no apply |
| `TestApplyChallenge_SealedRefusesVotes` | Sealed record → `MsgChallenge` refused (votes not accepted) |
| `TestRunChallenge_SettleBarrier` | Escrow not settled while collection runs |
| `TestRunChallenge_NonceCap` | Cap → `nonce_cap`, no partial apply |

**Done when:** `go test ./user/` collection tests green (including immediate start + sealed stop). Resolves [C12](./unified-gateway-challenge-open-concerns.md#c12).

---

### Step 5. Durable vote store

[Status](#implementation-status).

One signed verdict per `(escrow, inference, kind)` in memory / SQLite / Postgres; first settle wins (HA). Repeated `VerifyChallenge` returns the kept vote. Keying by kind lets a later, different kind get its own verdict.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestChallengeVoteStore_RoundTrip` | Put / get on memory, sqlite, postgres |
| `TestChallengeVoteStore_FirstSettleWins` | Concurrent put: one winner |
| `TestChallengeVoteStore_KeyedByKind` | Two kinds on one inference coexist |
| `TestVerifyChallenge_ReturnsKeptVote` | Second RPC returns same bytes without re-verifying |

**Done when:** store tests green. **Phase A complete.**

---

## Phase B — Case 1 (evidence only, no ML, no payload)

### Step 6. Gateway evidence capture

[Status](#implementation-status).

Fix [chat-frame-sparse-signature-review.md §7](./chat-frame-sparse-signature-review.md#7-the-gateway-discards-the-evidence-fields). Also fix [C8](./unified-gateway-challenge-open-concerns.md#c8) (HA durability) and [C9](./unified-gateway-challenge-open-concerns.md#c9) (hedge / winner binding).

**What to capture (in memory while each attempt’s stream runs)**

- Tail: keep `content_hash`, `token_count`, `sig`, ids of the last verified frame on **that attempt**.
- **Stream-complete flag:** set only when `finish_reason`, `[DONE]` and a signed tail covering the end were all read, and the stream was not cut by the gateway, the client or a transport error.
- **Span capture:** `ChatFrameVerifier` keeps, since the last verified signature, the SHA-256 midstate (`MarshalBinary`) and the uncompressed bytes. Buffer capacity = `SpanEvidenceBudget(Join, SignEvery)` for this inference ([Span evidence](#span-evidence), [C11](./unified-gateway-challenge-open-concerns.md#c11)). An admitted schedule **must not overflow**; if the buffer would exceed the budget, that is an ERROR (misconfig or sink bug), not a silent drop. On each verified signature it rolls `prev` forward.
- **Schedule vs budget:** compute / check `SpanEvidenceBudget` wherever `Join` / `SignEvery` are set (session params, gateway enable). Reject schedules over `MaxSpanEvidenceAbsolute`. Defaults must pass.
- **Violation snapshot:** the moment a span fails a check (strike-eligible empty-content `data:` event, zero-content only-`[DONE]` span, count mismatch), snapshot `{prev, midstate, span_bytes, cur}`. Do **not** wait for the tail: the offending span is usually not the last one.
- Unsigned streams: no evidence record (`ok == false`). Case 1 does not challenge them structurally ([Signed vs unsigned streams](#signed-vs-unsigned-streams)).

**Bind to the winning attempt (C9 — required)**

[speculative-proxy.md](./speculative-proxy.md) / `redundancy.go` race several hosts. Each attempt has its own nonce and executor. The Finish that applies belongs to **one** executor. Mixing a loser’s frames into that Finish’s challenge is a false strike (or a missed one).

1. **Key every evidence row by `(escrow_id, inference_id, executor)`** where `executor` is the attempt’s host address / slot (the same identity Finish / `SlotActors` use). Never key by inference alone.
2. **Per-attempt capture:** while attempt A streams, all writes go to A’s row only. Attempt B never appends to A’s `span_violations` or overwrites A’s `tail`.
3. **Winner selection:** when the race picks a winner (first content / successful finish — existing speculative rules), record `winning_executor` on the gateway’s inference bookkeeping (served-binding / challenge trigger path).
4. **Challenge read path:** helpers take the **applied Finish’s executor** (or the recorded winner — they must match) and load **only that row**:
   - `TailChatFrameEvidence(escrow, inference, executor) (ChatFrameEvidence, complete bool, ok bool)`
   - `SpanViolations(escrow, inference, executor) []ChatFrameSpanEvidence`
   - Convenience `…ForWinner(escrow, inference)` looks up `winning_executor` then calls the above; if winner unset or row missing → `ok == false` (no challenge).
5. **Losers:** do **not** start a structural challenge from a loser’s evidence against the winner’s Finish. After the winner is fixed (or on race teardown), **delete / prune** loser rows for that inference (or mark `discarded`) so a failover replica cannot load them by mistake. Loser nonces still follow today’s timeout / `gateway_cancelled` cleanup — unrelated to evidence binding.
6. **Survive teardown:** the winner’s row must remain after loser attempts are cancelled (`SecondaryWaitAfterWinner`, drain, etc.). Do not clear “all evidence for inference” on race end — clear losers only.
7. **No mid-race challenge from a non-winner:** violation snapshots on a still-racing attempt may flush to that attempt’s row, but `RunChallenge` for Case 1 / Branch B waits until the winner is known (or uses only the winner’s row if a violation fired on the attempt that already won). Never attach attempt B’s span to executor A’s Finish.

**Durable store (C8 — required, not optional)**

In-memory-only retention loses the challenge when an HA gateway replica dies between stream end and `RunChallenge`. Persist the same artifacts the detectors need:

1. **`ChallengeEvidenceStore`** next to the Step 5 vote store: same backend trio (**memory / SQLite / Postgres**), same config / DSN path the gateway already uses for votes (and session / payload HA where Postgres is on).
2. **Record shape** (one row / blob per **attempt** key — see C9):
   - `escrow_id`, `inference_id`, `executor` (slot / address),
   - `tail` (`ChatFrameEvidence` wire fields),
   - `stream_complete` bool,
   - `span_violations` (`[]ChatFrameSpanEvidence`, append-only while that attempt’s stream runs),
   - `updated_at` (for TTL / prune).
3. **When to write:**
   - on each **violation snapshot** (flush that span immediately — must not wait for Close),
   - when the **tail** advances (each verified signed frame may update tail),
   - when **stream-complete** is decided (Close / bind path).
   - Writes are best-effort sync before the gateway returns control that would allow failover to drop the only copy; if the durable write fails, log ERROR and treat as no evidence for challenge (do not invent a strike from a half-written row).
4. **HA read path:** helpers load from the store by `(escrow, inference, executor)` as above. After failover, a replica that did not see the stream must still start `RunChallenge` from the **winner’s** stored row when Finish / settlement triggers fire.
5. **Concurrency:** first durable put of a new attempt key wins for creating the row; later updates replace `tail` / `stream_complete` and append violations (dedupe by `cur.content_hash` or span digest). Same “shared store, any replica” model as the vote store’s first-settle. Concurrent hedged attempts = concurrent rows under different `executor` keys — no cross-write.
6. **Retention:** same named constant as the live-state / seal horizon (and aligned with vote-store TTL). Assert in a test that evidence retention ≥ seal horizon. Prune when the inference is sealed / past the horizon; prune loser rows at winner-fix (C9). Evidence that outlives the live record is useless; evidence that dies earlier is lost.
7. **What is not stored here:** Case 2 Branch A request bytes stay on the challenge request path (size-capped, not a long-lived store of prompts). Host vote store remains Step 5 only.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestGateway_RetainsTailChatFrameEvidence` | Fields present after Close + Finish bind |
| `TestGateway_EvidenceMatchesTransportHelper` | Retained fields verify with `ChatFrameEvidence.Verify` |
| `TestGateway_StreamCompleteFlag` | Set on full stream; **unset** on gateway cut, client cut, missing `[DONE]`, unsigned tail |
| `TestGateway_SpanCapturedAtViolation` | Mid-stream bad span retained, not lost by later frames |
| `TestGateway_SpanMidstateVerifies` | `midstate.Sum() == prev.content_hash`; hashing span reaches `cur.content_hash` |
| **C11 — span budget (required)** | |
| `TestSpanEvidenceBudget_DerivedFromJoinSignEvery` | `SpanEvidenceBudget(J,S) == S*J*chatGzipCoalesceMax + slack` for several `(J,S)` pairs |
| `TestSpanEvidenceBudget_DefaultsFitAbsolute` | Default Join=5, SignEvery=13 budget ≤ `MaxSpanEvidenceAbsolute` |
| `TestSpanEvidenceBudget_RejectsScheduleOverAbsolute` | Session / gateway admission refuses `(Join, SignEvery)` when budget > absolute |
| `TestSpanEvidenceBudget_RejectsAtSessionParamSet` | Escrow / session `ChatFrameJoin` / `ChatFrameSignEvery` update that overflows is rejected |
| `TestGateway_AdmittedScheduleNeverDropsSpan` | Legal schedule: no “oversized / skip challenge” branch; span fully retained |
| `TestGateway_NearBudgetSpanRetainedAndStrikeable` | Synthetic span just under budget retained; empty-chunk / count mismatch still starts strike |
| `TestGateway_BudgetOverflowIsErrorNotSilentDrop` | Forced over-budget append → ERROR path; not “drop and continue unsigned” |
| `TestVerifySpan_OverBudgetEvidenceRejected` | Voter / `Verify*` rejects `span_bytes` longer than schedule budget; no STRIKE from forged oversize |
| `TestGateway_UnsignedStreamHasNoEvidence` | ok false |
| `TestGateway_EvidenceRetentionCoversSealHorizon` | Retention ≥ seal horizon |
| `TestChallengeEvidenceStore_RoundTrip` | Put / get on memory, sqlite, postgres |
| `TestChallengeEvidenceStore_SurvivesReplicaRestart` | Write on replica A; read + `RunChallenge` inputs intact on replica B (or reopen) |
| `TestChallengeEvidenceStore_ViolationFlushedBeforeClose` | Kill / drop in-memory mid-stream after a violation write → span still loadable |
| `TestChallengeEvidenceStore_PrunedAfterSealHorizon` | Past TTL / seal → helpers return ok false |
| `TestGateway_DurableWriteFailure_NoChallengeFromPartial` | Failed persist → no strike from missing evidence; ERROR logged |
| `TestGateway_EvidenceBoundToWinningAttempt` | Two hedged attempts; only winner’s tail/spans used for challenge; Finish executor matches row |
| `TestGateway_LoserEvidenceNeverAttachedToWinnerFinish` | Loser empty-chunk / count mismatch does not trigger strike on winner’s Finish |
| `TestGateway_LoserEvidencePrunedAfterWinner` | After winner fixed, loser keys gone / discarded; `ForWinner` still returns winner |
| `TestGateway_WinnerEvidenceSurvivesRaceTeardown` | Cancelling losers does not delete winner’s row |

**Done when:** capture + durable store + winner-binding tests green (including HA / reopen and hedge); **all C11 span-budget tests above green**; existing log lines unchanged. Resolves [C8](./unified-gateway-challenge-open-concerns.md#c8), [C9](./unified-gateway-challenge-open-concerns.md#c9), and [C11](./unified-gateway-challenge-open-concerns.md#c11).

---

### Step 7. Align the signed token count with completion tokens

[Status](#implementation-status).

Today the signed count is the number of SSE events classified `sseContent`, while `Finish.OutputTokens` is the engine’s `usage.CompletionTokens` (`cmd/devshardd/inference/recover.go`). They can differ (stop token, multi-token events, tool-call / reasoning deltas, non-JSON data lines). The comparison in Step 10 is meaningless until they agree.

**Mechanism (C13 — fixed here):**

1. **Intermediate frames (Step 9):** stay **event-based** — `token_count` advances only with shared-classifier content tokens (`sseContent`). One shared function (`CountContentTokens` / `scanSSE` family) used by signer, gateway, and voter.
2. **Final / tail frame:** the executor **sets the signed `token_count` on the last signed frame equal to `completion_tokens`** (the same value Finish will report). Any engine-only tokens not already in the event count (stop token, etc.) are included by **bumping the final frame’s count** to match, not by inventing a second per-engine-token classifier for intermediate spans.
3. Signer, gateway verifier, and voter share: event-based delta for spans; **equality of final `token_count` and `completion_tokens`** for the tail / Step 10. Document both in one place next to the sink.
4. Residual mismatch after this align → WARN below ×1.2; strike only at ×1.2 on a complete stream (Step 10).

**Tests**

| Test | Asserts |
| --- | --- |
| `TestSignedCount_FinalEqualsCompletionTokens` | Stop token, multi-token event, tool-call delta, reasoning delta, non-JSON data line: final signed count == completion_tokens |
| `TestSignedCount_FinalFrameBumpsToCompletionTokens` | Event count behind engine → tail frame count raised to match; hash still covers bytes |
| `TestSignedCount_SignerGatewayVoterAgree` | Same helpers; same result on the same bytes |
| `TestSignedCount_IntermediateFramesStayEventBased` | Span rule from Step 9 still exact (no engine bump mid-stream) |

**Done when:** tests green; Step 6 still green. Resolves [C13](./unified-gateway-challenge-open-concerns.md#c13).

---

### Step 8. Case 1: empty chunk

[Status](#implementation-status).

**What the executor actually hashes (rechecked in `transport/chat_gzip.go`, `scheduleSignedEvent`).** An honest executor drops events the classifier calls `sseIgnore` (empty `data:`, empty `content`, role-only / empty delta, comment) when nothing was spilled yet (`default` → return nil). A `[DONE]` with nothing pending, no held finish and nothing sent is also dropped, and `flushChunk` sends nothing when `pending == 0`. So a normal empty stream yields **no bytes and no signature**.

**C1 spill exception (code-checked, fixed here).** If an unfinished event grows past `chatGzipCoalesceMax` (16 KiB), `spillUnfinished` hashes a prefix before the blank line arrives (`already > 0` / `folded`). When the event is later classified as ignorable, `sent` is true and `scheduleSignedEvent` **commits the rest** into the hash — an honest executor can therefore sign a span that contains an empty-content `data:` event. Rule 1 must not strike that path.

**Definition of empty (fixed; matches [chat-frame-sparse-signature-plan.md](./chat-frame-sparse-signature-plan.md) §2 and the sink):**

1. **Empty content in data (Rule 1):** an SSE event with a `data:` line that the shared classifier classes as `sseIgnore`: empty payload, `content` / `reasoning` / `tool_calls` all empty, role-only delta, empty delta. A bare comment line (no `data:`) is **not** a strike (logged at DEBUG).
2. **Only-`[DONE]` span (Rule 2):** a signed span whose shared-classifier **content-token count is zero** and that contains `[DONE]` **without** a `finish_reason` or error event in that span. That is a message that is only `[DONE]` — the miss the sparse sink already refuses to emit (`[DONE]` with nothing held → no frame). Reuse the same classifier predicates as `scanSSE` / `NoteEvent`; do **not** invent a new DONE rule.

**Not Rule 2 (already implemented elsewhere):**

- **Legitimate empty completion:** zero content tokens but `finish_reason` (and usually usage) then `[DONE]` in the signed tail — honest path via `finishHeld` + `commitFinish`. **NONE** for empty-chunk.
- **`DoneWithoutFinish`:** content tokens were hashed, then `[DONE]` arrived with no `finish_reason` / error (`ChatFrameVerifier.NoteEvent` sets `DoneWithoutFinish`). Gateway already logs `done_without_finish` at WARN. **Not** an empty-chunk strike; WARN only (no challenge). Do not promote it to Case 1.

**Spill exemption for Rule 1:** a Rule 1 event is a **strike only when the whole event fits under `chatGzipCoalesceMax`** (wire size of that SSE event ≤ 16 KiB). Rationale: a sub-cap ignorable event is never spilled, so an honest sink drops it before hashing; if it appears in a signed span it was deliberately committed. An oversize Rule 1 event (≥ spill threshold) can enter the hash via the honest spill path → **NONE** (not a strike). Optionally log at DEBUG / metric `empty_chunk_spill_exempt`. Do **not** try to un-hash spilled bytes; the exemption is in the verifier only. A cheater who pads an empty event past the cap avoids Rule 1; accept that (bandwidth cost; not worth false-striking honest spills).

Rule 2 is unchanged by spill (`[DONE]` is short).

One Rule 1 (non-exempt) or Rule 2 span is enough. Evidence is a [span](#span-evidence).

**Verifier (pure):** given `ChatFrameSpanEvidence`:

1. Ids match; verify `prev` (unless stream start) and `cur` via `SlotActors`; midstate digest equals `prev.content_hash`; span hashes to `cur.content_hash`.
2. Classify every event in the span with the shared classifier; count content tokens across the span.
   - Content tokens == 0, span has `[DONE]`, and no `finish_reason` / error in the span → Rule 2 `STRIKE`.
   - Rule 1 present and event size ≤ `chatGzipCoalesceMax` → `STRIKE`.
   - Rule 1 present and event size > `chatGzipCoalesceMax` → `NONE` (spill exemption).
   - Content tokens > 0 with `[DONE]` and no finish (existing `DoneWithoutFinish` shape) → `NONE` for this kind.
   - Otherwise `NONE`.
3. Never opens a payload client or reads a prompt.

**Host:** implement `EMPTY_CHUNK` with the verifier (including the spill exemption and the Rule 2 narrowing above).

**Gateway trigger:** when the gateway sees a **strike-eligible** Rule 1 or Rule 2 span that a signature covers, it snapshots the span (Step 6), **withholds Finish from the diff** ([C10](./unified-gateway-challenge-open-concerns.md#c10)), and runs `RunChallenge(EMPTY_CHUNK, spanEvidence)` in strike mode. Independent of stream completeness. Oversized Rule 1 alone, and `DoneWithoutFinish` with content, do not start this kind.

**No-frame empty stream** (receipt applied, nothing signed, nothing forwarded) is exactly what an honest-looking executor produces for an empty output, and is also what the gateway sees when chat-frame signing is **disabled** for the inference. It has no evidence and is not a strike: with signing off, empty streams are **not detected at all** on the structural path. WARN / metric only when a signed path was expected; otherwise left to Case 3 sampling or nothing ([Signed vs unsigned streams](#signed-vs-unsigned-streams)).

**Tests**

| Test | Asserts |
| --- | --- |
| `TestChatFrameSink_DropsIgnoredEventsFromHash` | Characterization: sub-cap empty-data / role-only / comment events never enter the hashed stream; `[DONE]` alone sends no frame (existing sink behaviour) |
| `TestChatFrameSink_SpilledIgnorableEventEntersHash` | Characterization (C1): an ignorable `data:` event larger than `chatGzipCoalesceMax` is spilled then committed; hashed prefix contains those bytes (honest path) |
| `TestVerifyEmptyChunk_EmptyContentDataEventInSignedSpan` | Sub-cap empty-content `data:` in signed span → STRIKE |
| `TestVerifyEmptyChunk_SpilledIgnorableEventIsNotStrike` | Same class as C1, event size > `chatGzipCoalesceMax`, honest-shaped span → NONE (spill exemption); no MsgChallenge |
| `TestVerifyEmptyChunk_SpilledIgnorableDoesNotBlockOtherStrike` | Oversized ignorable plus a separate sub-cap Rule 1 or Rule 2 in the same span → still STRIKE on the eligible fault |
| `TestVerifyEmptyChunk_RoleOnlyAndEmptyDelta` | Sub-cap → STRIKE |
| `TestVerifyEmptyChunk_OnlyDoneSpanIsStrike` | Signed span with zero content tokens and only `[DONE]` → STRIKE (Rule 2; forged / non-honest sink) |
| `TestVerifyEmptyChunk_FinishThenDoneZeroContentIsNone` | Legitimate empty completion (`finish_reason` + `[DONE]`, zero content) → NONE |
| `TestVerifyEmptyChunk_ContentThenDoneWithoutFinishIsNone` | Content + `[DONE]` without `finish_reason` → NONE for empty-chunk (existing `DoneWithoutFinish` WARN path, not Case 1) |
| `TestVerifyEmptyChunk_CommentLineIsNotStrike` | NONE |
| `TestVerifyEmptyChunk_FinishAndUsageEventsAreNotEmpty` | Not flagged |
| `TestVerifyEmptyChunk_BadSigOrBrokenHashChain` | Reject, no fault vote |
| `TestVerifyEmptyChunk_ForgedMidstate` | Digest ≠ `prev.content_hash` → reject |
| `TestVerifyEmptyChunk_NoExecutorDial` | Fake dialer unused |
| `TestHostVerifyChallenge_EmptyChunk` | End-to-end host vote |
| `TestGateway_TriggersEmptyChunkChallenge` | Strike-eligible violation → MsgChallenge |
| `TestGateway_SpilledIgnorable_NoEmptyChunkChallenge` | C1-shaped stream → no EMPTY_CHUNK challenge |
| `TestGateway_DoneWithoutFinish_NoEmptyChunkChallenge` | Content then DONE without finish → WARN only; no EMPTY_CHUNK challenge |
| `TestGateway_NoFrameEmptyStream_NoStrike` | WARN logged; no challenge sent |
| `TestApplyChallenge_EmptyChunkInvalidates` | Threshold → Invalidated |

**Done when:** tests green (including C1 spill and C2 Rule 2 narrowing); Steps 6–7 still green. Resolves [C1](./unified-gateway-challenge-open-concerns.md#c1) and [C2](./unified-gateway-challenge-open-concerns.md#c2).

---

### Step 9. Case 1: signed count vs span content

[Status](#implementation-status).

**Fault:** a signature says token count `N` at `cur`, `prev` says `p`, but the span holds fewer than `N − p` content tokens by the shared classifier (and the reverse: more). The executor signed a false statement about bytes it also hashed — an exact proof, so `STRIKE`, no ratio.

**Verifier:** same checks as Step 8 (signatures, midstate, hash chain), then compare `cur.token_count − prev.token_count` to the classifier’s count over the span. Any difference → `STRIKE`; equal → `NONE`.

**Gateway trigger:** `ChatFrameVerifier` already detects `TokenCountMismatch`; it now snapshots the span (Step 6), **withholds Finish from the diff** ([C10](./unified-gateway-challenge-open-concerns.md#c10)), and runs `RunChallenge(SIGNED_COUNT_MISMATCH, spanEvidence)` in strike mode.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestVerifySignedCount_SpanHasFewerTokens` | STRIKE |
| `TestVerifySignedCount_SpanHasMoreTokens` | STRIKE |
| `TestVerifySignedCount_Exact` | NONE |
| `TestVerifySignedCount_FirstFrameAnchorsAtStreamStart` | prev = start (count 0) works |
| `TestVerifySignedCount_BadSigOrChain` | Reject |
| `TestHostVerifyChallenge_SignedCountMismatch` | Host vote |
| `TestGateway_TriggersSignedCountChallenge` | Mismatch → MsgChallenge |
| `TestApplyChallenge_SignedCountInvalidates` | Threshold → Invalidated |

**Done when:** tests green; Steps 6–8 still green.

---

### Step 10. Case 1: Finish vs signed count

[Status](#implementation-status).

**Verifier (pure):** given Finish and tail `ChatFrameEvidence` (no span, no content):

1. Evidence ids match; signature verifies via `SlotActors`.
2. Equal counts → `NONE`.
3. `Finish.OutputTokens * 10 >= signed_count * 12` → `STRIKE`. The constant is named and lives next to the proto.
4. Any other mismatch → `NONE` for the challenge path (gateway already WARNed; no observe vote).
5. Never opens a payload client.

**Gateway trigger — only on a complete signed stream** ([Step 6](#step-6-gateway-evidence-capture), [Signed vs unsigned streams](#signed-vs-unsigned-streams)): when the gateway holds the executor’s Finish (locally), `complete == true`, a tail frame exists, and `Finish.OutputTokens != signed_count`:

- always log at **WARN** (`token_count_mismatch`, with both numbers and the ratio);
- if ratio ≥ 1.2: **withhold Finish from the diff** ([C10](./unified-gateway-challenge-open-concerns.md#c10)) and run `RunChallenge(TOKEN_COUNT, tailEvidence)` in strike mode;
- below ×1.2: **no challenge**, Finish may be composed (WARN + metric only; observe-mode deferred, [C7](./unified-gateway-challenge-open-concerns.md#c7)).
- A cut stream (`complete == false`) never triggers this kind, even at ratio ≥ 1.2; log at DEBUG with the reason.
- An **unsigned** inference never uses this kind: a token-count concern there goes to Case 3 full validation.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestVerifyTokenCount_EqualIsNone` | NONE |
| `TestVerifyTokenCount_MismatchBelow12IsNone` | Below ×1.2 → NONE (no strike); gateway does not collect |
| `TestVerifyTokenCount_Ratio12IsStrike` | Boundary: exactly ×1.2 STRIKE, just below → no strike |
| `TestVerifyTokenCount_BadSig` / `_WrongInferenceId` | Reject |
| `TestVerifyTokenCount_NoExecutorDial` | Dialer unused |
| `TestHostVerifyChallenge_TokenCount` | End-to-end host vote (strike path) |
| `TestGateway_TokenCountMismatchWarnsNoChallenge` | Below ×1.2 → WARN; **no** `RunChallenge` / no MsgChallenge |
| `TestGateway_TokenCountStrikeAtRatio12` | Complete stream, ×1.2 → MsgChallenge |
| `TestGateway_CutStreamNeverChallenges` | Honest executor, cut at 80% (ratio ≥ 1.25) → no challenge of any kind |
| `TestApplyChallenge_TokenCountInvalidates` | Threshold → Invalidated |

**Done when:** tests green; Steps 6–9 still green.

---

### Step 11. Case 1: integration and abuse

[Status](#implementation-status).

- Executor offline during a Case 1 challenge → voters still vote from evidence; no `PAYLOAD_UNAVAILABLE` fault; outcome not `failed` solely due to silence.
- Forged evidence (bad sig) → rejected; no Invalid.
- **Replay:** a valid frame / span from the same escrow but a **different inference** (or the same inference’s earlier frame presented as `cur`) → rejected on id / chain binding.
- Metrics: `devshard_gateway_challenges_total{kind,outcome}`, host `devshard_challenge_votes_total{kind,fault}`; plus gateway soft-mismatch counters (WARN path, no challenge).

**Tests**

| Test | Asserts |
| --- | --- |
| `TestChallenge_OfflineExecutor_StillSettles` | Strike or none from evidence; dialer never required |
| `TestChallenge_ForgedChatFrameEvidence_NoInvalid` | No Invalidated |
| `TestChallenge_ReplayedFrameFromOtherInference_Rejected` | Same escrow, other inference id → reject |
| `TestChallenge_StaleFrameAsCur_Rejected` | Earlier frame presented as span end → reject |
| `TestChallenge_MetricsLabels` | kind × strike outcomes; soft-mismatch metric without challenge |

**Done when:** tests green. **Phase B / Case 1 complete.**

---

## Phase C — Case 2 (context length)

Two branches, split by the executor's own claimed numbers. The **input token count is always re-verified when the claimed sum exceeds the limit**; the prompt reaches voters for that branch only.

Chain-visible values (voters read them from their own copy of the log, never from the attachment alone):

- **Effective `max_tokens` (C15):** the value the gateway put on the inference / start path and the engine enforced — `InferenceRecord.MaxTokens` / start `signed_max_tokens` (after `GATEWAY_DEFAULT_MAX_TOKENS` / cap rewrite), **not** the client’s omitted or pre-default JSON field.
- `Finish.InputTokens` (executor-signed),
- `model` and epoch, hence governance `--max-model-len` for `(epoch, model)`.

| Branch | Condition | What the gateway proves | Prompt to voters? |
| --- | --- | --- | --- |
| **A. Recount** | `Finish.InputTokens + effective_max_tokens > limit` | The input count the executor charged is wrong | **Yes**, tokenize only, no generation |
| **B. Contradiction** | `Finish.InputTokens + effective_max_tokens <= limit` and the executor returned a context-window-exceeded error | The executor’s own signed error contradicts its own signed count | No |

### Step 12. Case 2: context limit

[Status](#implementation-status).

**Common**

- Resolve `--max-model-len` from epoch model args (implement `MaxModelLen` parsing and a per-`(epoch, model)` cache in this tree; do not wait for whole #2093 to merge). Limit unknown → abstain.
- Kind `CONTEXT_LIMIT` with two evidence variants. The gateway chooses the variant from the chain values; a voter recomputes the branch itself and rejects evidence of the wrong variant.
- **Effective `max_tokens` (C15):** both branches and attached evidence use the **record / signed start** value (post-gateway default and cap). If the user omitted `max_tokens`, use the filled default the engine saw. Voters re-read that same on-chain / log field — never re-parse the raw client body for a missing field.
- **State effect:** a `STRIKE` invalidates like any other. `NONE` has no state effect. A refund for provably-refused requests is a separate decision.

**Branch A — recount input tokens (`RequestEvidence`)**

- **MLNode tokenize (C3):** bring the existing client from [#2093](https://github.com/gonka-ai/gonka/pull/2093) into this tree — `common/validation.ContextLimitCheck` (and the host / `LeaseValidator` wiring that calls it). That path tokenizes on the voter’s MLNode via **vLLM `/tokenize`** (no prefill, no generation). Adapt it to this plan’s Branch A recount (compare `Finish.InputTokens` to the rendered count); do **not** invent a parallel HTTP client or a different endpoint contract. Keep a conformance test that the count matches the engine’s `prompt_tokens` for the same request (tolerance 0 is only sound once that holds).
- Gateway trigger: gateway holds Finish (compose withheld if Branch A will strike) and `Finish.InputTokens + effective_max_tokens > limit` (whether or not the executor produced output). Strike-eligible → withhold Finish from the diff ([C10](./unified-gateway-challenge-open-concerns.md#c10)).
- Evidence: the request bytes the gateway sent, capped (`MaxRequestEvidenceBytes`), plus model and epoch. Attached / compared `max_tokens` is **effective** ([C15](./unified-gateway-challenge-open-concerns.md#c15)).
- Voter: request hashes to the record’s `PromptHash`; count prompt tokens with the **ported #2093 MLNode tokenize path** (tokenize only, no generation, no executor dial); discard the request after voting. We expect the MLNode to work and be the same stack as the engine, so there is no separate local renderer pin.
  - **Endpoint missing or failing** (older MLNode): the host votes `NONE` with reason `tokenizer_unavailable`. It never strikes and never counts toward a strike; this is voting against punishing, not abstaining. Counted in a metric.
  - **Capability probe:** the host checks the endpoint at startup and periodically, exposes the result in its status (gateway-readable; see [Step 15](#step-15-rollout-guide-branch-a-tokenize)), and logs a WARN when it is missing. Validators are expected to upgrade their MLNodes; until they do, their votes can only protect the executor. Branch A **strikes** stay gated by Step 15 until capable weight is high enough.
  - `rendered == Finish.InputTokens` → `NONE` (claimed count is right; the refusal is honest if `rendered + effective_max_tokens > limit`).
  - `Finish.InputTokens > rendered` beyond tolerance (default 0, same MLNode stack) → `STRIKE` (input overbilled; this also covers a refusal justified by an inflated count).
  - `Finish.InputTokens < rendered` → `NONE` for the challenge (underbilled; no harm). Gateway **WARN + metric only**; no observe challenge ([C7](./unified-gateway-challenge-open-concerns.md#c7)).
- Privacy: this branch **does** fan the prompt out to hosts. It is started only by the escrow owner who owns the prompt, size-capped, never persisted or logged by voters (the vote store keeps the vote, not the request), and disabled for private / TEE sessions where plaintext fan-out is not allowed.

**Branch B — context-window error contradicts the signed count (`ContextErrorEvidence`)**

- Gateway trigger: sum fits the limit but the stream carried a context-window-exceeded error object.
- Evidence: span evidence ([Span evidence](#span-evidence)) whose span contains the error event and ends at a signed frame, plus attached `input_tokens`, **effective** `max_tokens`, `model` (each must equal the voter’s own on-chain / log value, otherwise reject).
- Voter: verify the span; classify the error with the shared classifier (extend it with a pinned `context_length_exceeded` match: error code, with message text as fallback). Then `Finish.InputTokens + effective_max_tokens <= limit` → `STRIKE` (executor signed both the error and a count that makes it impossible); otherwise `NONE`.
- An error outside any signed span is not provable: WARN + metric only, no challenge / no strike.
- **Scope:** only an error that arrives in-stream, with a held Finish whose counts fit the limit (compose withheld while striking — [C10](./unified-gateway-challenge-open-concerns.md#c10)). An executor that hides the error behind a pre-stream HTTP 400 leaves no signed evidence. A challenge on that path is **out of scope** here. Do **not** invent a new reconnect: follow the existing speculative race in [speculative-proxy.md](./speculative-proxy.md) (§ Immediate attempt failure — `isTrustedDeterministicRejection` / `contextRefusalIsFinal`). A trusted request-caused context-length 400 **stops escalation** for the request (return the error; other hosts would reject the same body). A host-caused 400 still escalates within `MaxSpeculativeAttempts`. Started nonces clean up via today’s timeout path. Never send a pre-stream 400 to challenge or error-miss as a strike. Resolves [C5](./unified-gateway-challenge-open-concerns.md#c5).

**Tests**

| Test | Asserts |
| --- | --- |
| `TestMaxModelLen_ParsesArgs` | Parses governance args |
| `TestChainContextLimits_CachesPerEpochModel` | Cache keyed by epoch and model |
| `TestContextLimit_BranchSelectedByChainValues` | Wrong-variant evidence rejected |
| `TestContextLimitRecount_MatchesFinishIsNone` | Rendered equals Finish → NONE |
| `TestContextLimitRecount_FinishInflatedIsStrike` | Finish above rendered → STRIKE |
| `TestContextLimitRecount_FinishLowWarnsNoChallenge` | Finish below rendered → WARN; no challenge |
| `TestContextLimitRecount_RequestMustMatchPromptHash` | Hash mismatch → reject |
| `TestContextLimitRecount_Uses2093TokenizeClient` | Branch A calls the ported `#2093` `ContextLimitCheck` / `/tokenize` path (no second client) |
| `TestContextLimitRecount_TokenizerMatchesEnginePromptTokens` | Conformance: rendered count equals engine `prompt_tokens` for the same request (C3) |
| `TestContextLimitRecount_TokenizerUnavailableVotesNone` | Endpoint missing / failing → NONE `tokenizer_unavailable`, never STRIKE |
| `TestHost_TokenizerCapabilityProbe` | Probe at startup and on interval; status and WARN reflect it |
| `TestContextLimitRecount_OldMLNodesCannotReachStrike` | If all hosts lack the endpoint, no strike weight reaches the threshold |
| `TestContextLimitRecount_NoExecutorDial_NoRetention` | Dialer unused; request not stored after vote |
| `TestContextLimitRecount_DisabledForPrivateSession` | Gateway refuses to send the request |
| `TestContextLimitRecount_RequestSizeCap` | Oversize → reject |
| `TestContextLimitError_SignedErrorContradictsFit` | Sum fits + signed error → STRIKE |
| `TestContextLimitError_SumExceedsLimitIsNone` | Sum over limit → NONE |
| `TestContextLimitError_AttachedValuesMustMatchChain` | Edited `input_tokens` / `max_tokens` / `model` → reject |
| `TestContextLimit_UsesRecordMaxTokensNotClientOmit` | User omitted `max_tokens` → both branches use filled record / signed start value ([C15](./unified-gateway-challenge-open-concerns.md#c15)) |
| `TestContextLimitError_UnsignedErrorWarnsNoChallenge` | Error outside signed span → WARN; no challenge |
| `TestContextLimitError_NoPromptInRequest` | Branch B carries no request bytes |
| `TestGateway_PreStream400ContextError_FollowsSpeculativeProxy` | Trusted context-length 400 → stop escalation per [speculative-proxy.md](./speculative-proxy.md); no challenge / error-miss strike |
| `TestGateway_PreStream400HostFault_StillEscalates` | Host-caused 400 still escalates within attempt cap; no challenge |
| `TestGateway_TriggersContextLimitRecount` | Sum > limit → Branch A |
| `TestGateway_TriggersContextErrorChallenge` | Fits + error → Branch B |
| `TestApplyChallenge_ContextLimitStrikeInvalidates` | Threshold → Invalidated |

**Done when:** tests green (including #2093 tokenize port + engine conformance); Case 1 steps still green. Resolves [C3](./unified-gateway-challenge-open-concerns.md#c3), [C5](./unified-gateway-challenge-open-concerns.md#c5) (pre-stream 400 → [speculative-proxy.md](./speculative-proxy.md)), and [C15](./unified-gateway-challenge-open-concerns.md#c15). **Phase C complete.**

---

## Phase D — Case 3 (full validation on the same bus)

Reuse the existing full-validation pipeline. The challenge bus is how the gateway starts the same check and pays for it; protocol-owed validation stays free.

**When Case 3 is the path for gateway-detected problems** ([Signed vs unsigned streams](#signed-vs-unsigned-streams)):

- Chat-frame signing **disabled** (or no signed frame): there is no Case 1 evidence. A **token-count / output mismatch** the gateway still cares about is started as `VALIDATION` (full validation), not as `TOKEN_COUNT` / `SIGNED_COUNT_MISMATCH`.
- Revalidation needs the **hash of the full response** already bound on the inference record. Once a validator has the payload, matching that hash is enough to know it is checking the same bytes the gateway / executor claimed.
- **Known gap:** an executor that refuses to return the payload on the challenge / validation fetch is **not** treated as cheating here. Silence stays a non-strike (payload-unavailable / incomplete), same as today’s validation fetch gap.

### Step 13. Case 3: validation kind on the bus

[Status](#implementation-status).

- `VALIDATION` on `VerifyChallenge` is a **request for the host to run the normal validation path** (lease, fetch, ML) and submit the usual proposer-signed `MsgValidation` / `MsgValidationVote`. The RPC response is an **ack** (`accepted` \| `reject(cause)`), **not** a `ChallengeVote`: the vote formats differ and a gateway cannot build a `MsgValidation` from a `ChallengeVote`.
- All results apply through existing `MsgValidation` / `StatusChallenged` tallies, so SPRT and Phase B stay one code path. `MsgChallenge` is not used for this kind.
- Protocol-owed / already `Challenged`: free, no gateway fee.
- Structural `NONE` never credit validation passes.
- Gateway trigger when unsigned: token-count mismatch (and any other non-structural suspicion that still needs a body) → `RequestValidation` / `VerifyChallenge(VALIDATION)`, not Case 1 kinds.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestVerifyChallenge_ValidationKind_RunsValidate` | Validator invoked; usual tx emitted |
| `TestVerifyChallenge_ValidationKind_AckNotVote` | Response is an ack |
| `TestVerifyChallenge_ValidationKind_InvalidOpensChallenged` | Valid=false → Challenged tallies |
| `TestVerifyChallenge_ValidationKind_ValidCreditsPass` | Only ML valid credits a pass |
| `TestChallenge_StructuralNone_NoValidationPass` | Regression from Case 1 |
| `TestVerifyChallenge_Validation_ReusesLeaseRules` | Same lease / eligibility as `validateAsync` |

**Done when:** validation kind works for owed / challenged flows without a fee.

---

### Step 14. Case 3: gateway-paid trigger

[Status](#implementation-status).

**Fee primitive (C14 — fixed here):**

1. **`ValidationFee`** on session / escrow config (governance or create-time freeze, same pattern as other fees).
2. **Owed marker:** durable store keyed by `(escrow, inference)` on the **same backends as the vote / evidence stores** — **not** a new `InferenceRecord` field (no state-hash / protocol bump for the marker alone).
3. **Debit:** a Diff tx (e.g. `MsgRequestPaidValidation` or reuse an existing fee-shaped tx) that charges `ValidationFee` under the **settle barrier**. Refuse if already settled / settling, balance &lt; fee, or already owed / Challenged / validated.
4. Gateway API: `RequestValidation(inference_id)` for a `Finished` record not already owed → debit + mark owed → notify assigned / eligible validators with `VerifyChallenge(VALIDATION)`. Executor’s address is ineligible; follow public-assignment rules when that plan is live.
5. Idempotent: already Challenged / validated / owed → no second fee.
6. Protocol-owed / assigned Challenged path stays **free** (no debit).

**Tests**

| Test | Asserts |
| --- | --- |
| `TestGateway_PaidValidation_ChargesFee` | Balance drops by fee; owed marker set |
| `TestGateway_PaidValidation_InsufficientFunds` | No challenge started; no marker |
| `TestGateway_PaidValidation_RunsFullValidate` | Outcomes match normal validation |
| `TestGateway_PaidValidation_NoDoubleCharge` | Second request no fee |
| `TestGateway_PaidValidation_VsSettleBarrier` | Debit never lands after settle |
| `TestGateway_PaidValidation_OwedNotOnInferenceRecord` | Marker in store only; record hash unchanged by owed alone |
| `TestGateway_ProtocolOwedValidation_NoFee` | Challenged / assigned path free |

**Done when:** tests green. Resolves [C14](./unified-gateway-challenge-open-concerns.md#c14). **Phase D / Case 3 complete.**

---

## Phase E — Rollout (Branch A tokenize)

Addresses [C4](./unified-gateway-challenge-open-concerns.md#c4): without a capability gate, Branch A strikes stay inert while most hosts still lack `/tokenize`.

### Step 15. Rollout guide: Branch A tokenize

[Status](#implementation-status).

**Goal:** ship the code from Steps 1–14 first; enable Branch A **strikes** only when enough escrow hosts can tokenize. Until then, Branch A does **not** start (no observe-mode substitute — [C7](./unified-gateway-challenge-open-concerns.md#c7)).

**Capability signal (required for the gate):**

- Hosts already probe `/tokenize` (Step 12). Expose the result on host status the **gateway can read** (not only a local WARN): e.g. status / peer field `tokenizer_available: bool` (and optionally last-error age).
- Gateway aggregates over the escrow’s non-executor hosts: `capable_weight` / `total_weight` (slot weight, same as challenge tallies).

**Enable rule (fixed here):**

1. **Default off.** After this binary ships, Branch A strike mode stays disabled until the gate passes.
2. **Minimum capable fraction.** Gateway starts Branch A in **strike** mode only when `capable_weight / total_weight >= ContextLimitRecountMinCapable` (session / escrow config; default **2/3**, same spirit as `VoteThreshold` so a strike is reachable in principle). Below that: do **not** start Branch A (metric `context_limit_recount_gated`); never burn fees on a round that cannot invalidate.
3. **Optional deadline.** Operators may set `ContextLimitRecountEnableAfter` (unix / block height). Before it, the gate may still enable early if the fraction is met. After it, if the fraction is still unmet, keep Branch A off (do not force-enable into an inert network) and keep alerting on the capable-fraction metric.
4. **Branch B and Cases 1 / 3** are unaffected (no tokenize dependency).
5. **Re-check per challenge.** Recompute the fraction at trigger time from fresh host status; a host that lost `/tokenize` mid-escrow drops out of `capable_weight`.

**Operator checklist (doc shipped with the step):**

1. Upgrade MLNodes to a build that serves vLLM `/tokenize` (the contract Step 12 ports from [#2093](https://github.com/gonka-ai/gonka/pull/2093)).
2. Upgrade hosts to the binary that probes and reports `tokenizer_available`.
3. Confirm gateway metrics: `tokenizer_capable_hosts`, `context_limit_recount_gated`, `tokenizer_unavailable` vote reasons.
4. When `capable_weight / total_weight` holds above the min for a soak window (suggest one epoch), leave the default min in place — no manual “force on” needed.
5. If the fleet never crosses the min, leave Branch A off; use Branch B / Case 3 / sampling instead. Do not lower the min below what can pass `VoteThreshold` with capable hosts alone.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestGateway_BranchA_DisabledWhenCapableBelowMin` | Fraction &lt; min → no Branch A challenge |
| `TestGateway_BranchA_EnabledWhenCapableAtMin` | Fraction ≥ min → Branch A strike may start |
| `TestGateway_BranchA_CapabilityFromHostStatus` | Gate reads host-reported `tokenizer_available`, not only local logs |
| `TestGateway_BranchA_RecomputePerTrigger` | Host that flips unavailable mid-escrow drops capable weight |
| `TestGateway_BranchB_UnaffectedByTokenizerGate` | Signed-error Branch B still runs |
| `TestRolloutGuide_DocListsOperatorSteps` | Checklist present in the shipped rollout doc / this step |

**Done when:** gate + status field + checklist land; Steps 12–14 still green. Resolves [C4](./unified-gateway-challenge-open-concerns.md#c4). **Phase E complete.**

---

## Phase F — Chain-side structural strike (later)

Addresses the deferred half of [C6](./unified-gateway-challenge-open-concerns.md#c6). Until this lands, structural strikes remain **log + existing `Invalid` only** ([Step 2b](#step-2b-protocol-gate-and-structural-strike-logging)).

### Step 16. Chain-side structural strike penalty

[Status](#implementation-status).

**Prerequisite:** Steps 1–15 green; a short chain-side proposal exists (slash / reputation / reward reduction — pick one and document it).

**What lands**

1. **Settlement enrichment** (`MsgSettleDevshardEscrow`, `cmd/devshardctl/chain_tx_encode.go`, inference-chain `HostStats`):
   - Add `invalid_structural` (total) and per-kind counts: `empty_chunk`, `signed_count`, `token_count`, `context_limit`.
   - `applyChallenge` keeps bumping `Invalid` **and** the structural counters.
   - Encode only when non-zero, and only for sessions at or after `ChallengeProtocolVersion` (same pattern as `Validated` / `Finished`). Pre-gate sessions stay byte-identical.
   - This **does** change the state hash for gated sessions (`HostStats` is in state); `state/hash.go`, `types/snapshot_codec.go`, settlement JSON and the chain proto change together.
2. **Chain penalty:** inference-chain applies the agreed effect using the structural counters (not only undifferentiated `Invalid`). Rollout order: chain learns the fields **first**, then enable the devshard version that emits them.
3. Keep the Step 2b WARN / metric; they remain useful for ops even after the chain acts.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestHostStats_StructuralCountersBumpedByStrike` | `Invalid` and the kind counter both increment |
| `TestSettlement_EncodesStructuralCountersOnlyWhenNonZero` | New fields omitted when zero or pre-gate |
| `TestSettlement_ChainRoundTrip` | Chain handler decodes the new fields |
| `TestChain_StructuralStrikeAppliesPenalty` | Agreed chain effect fires on structural counters (mock / unit) |
| `TestChain_PreGateSettlementUnchanged` | Old sessions: no new fields, no new penalty path |

**Done when:** settlement fields + chain penalty green; Steps 2b–15 still green. Fully closes [C6](./unified-gateway-challenge-open-concerns.md#c6). **Phase F complete.**

---

## Cross-cutting rules (every phase)

- **Previous step tests must stay green** before merging the next step.
- **Strike challenges exist only from `ChallengeProtocolVersion`** ([Step 2b](#step-2b-protocol-gate-and-structural-strike-logging)); earlier sessions start none. Chain-side structural penalty is [Step 16](#step-16-chain-side-structural-strike-penalty), not 2b.
- Structural kinds: **never** dial the executor for payload, carry a prompt **only** for the Case 2 input recount; silence ≠ fault.
- **Only strike challenges run.** Soft suspicions are WARN + metric only — no observe-mode collection ([C7](./unified-gateway-challenge-open-concerns.md#c7)). `NONE` votes never reach `MsgChallenge`.
- Every stream-derived judgement uses the **one shared classifier** (`scanSSE` family).
- All new signatures follow [signature-verification.md](./signature-verification.md).
- Chat-frame evidence uses existing `ChatFrameEvidence` / `devshard.chatframe.v1` only; span evidence adds hashes, not a new signature.
- Protocol version: the new tx / RPC requires an approved version bump when Step 2 ships; name it in the Step 2 commit.

## Out of scope (follow-ups)

- A challenge on an **unfinished** stream (pre-stream HTTP 400). Handled by existing [speculative-proxy.md](./speculative-proxy.md) escalation / stop rules, not by this challenge path ([C5](./unified-gateway-challenge-open-concerns.md#c5)).
- Retiring #2088’s fetch path (it is not in this tree; no action needed unless it lands).
- Refund for provably-refused context-overflow requests (separate decision).
- TEE / private-inference packaging ([VALIDATION_PROTOCOL_PROPOSAL.md](./proposals/VALIDATION_PROTOCOL_PROPOSAL.md)).
- Missing-witness `ChallengeDue` messages ([public-validation-assignment-plan.md](./public-validation-assignment-plan.md) residuals).
- **Unsigned empty-stream detection** when chat-frame signing is off (explicitly not Case 1; see [Signed vs unsigned streams](#signed-vs-unsigned-streams)).
- **Executor payload withholding = cheating** on Case 3 / validation fetch (known gap: silence is not a strike).
- **Observe-mode challenges** (collect votes, no apply): deferred ([C7](./unified-gateway-challenge-open-concerns.md#c7)). Soft mismatches stay WARN/metric until a future step.

## Done when (whole plan)

1. Steps 1–5: bus exists; stub kinds only.
2. Steps 6–11: empty chunk and signed-count-vs-span strike from span evidence; Finish-vs-count WARNs below ×1.2 and strikes at ×1.2 on complete **signed** streams only; none needs ML, an executor fetch or a prompt. Unsigned inferences skip Case 1. Step 12 recounts input tokens (prompt to voters, tokenize only) or proves a signed-error contradiction (no prompt).
3. Step 12: context limit settled by recounting input tokens or by a signed-error contradiction.
4. Steps 13–14: full validation reachable on the same path (including unsigned token-count mismatch); response hash is enough to bind the body; gateway can pay to start it; payload silence remains a known non-strike gap.
5. Step 15: Branch A tokenize strikes gated on capable-host weight; rollout checklist shipped; [C4](./unified-gateway-challenge-open-concerns.md#c4) closed.
6. Step 16 (later): settlement structural counters + inference-chain penalty; until then structural strikes are log + existing `Invalid` only ([C6](./unified-gateway-challenge-open-concerns.md#c6)).
