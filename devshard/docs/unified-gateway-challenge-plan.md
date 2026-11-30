# Implementation plan: unified gateway challenge path

**Status:** Steps 1–11 done. Steps 8 and 8a gaps are closed ([step-8-gaps](./unified-gateway-challenge-step-8-gaps.md)).  
**Issues:** [unified-gateway-challenge-issues.md](./unified-gateway-challenge-issues.md) lists open findings from the Steps 1–11 revalidation.  
**Branch:** `feat/devshard-unified-gateway-challenge`  
**Design:** [proposals/unified-gateway-challenge.md](./proposals/unified-gateway-challenge.md)  
**Depends on:** [signature-verification.md](./signature-verification.md), [chat-frame-sparse-signature-plan.md](./chat-frame-sparse-signature-plan.md) (esp. `ChatFrameEvidence`), [public-validation-assignment-plan.md](./public-validation-assignment-plan.md) (§ Chat-frame mismatch votes)

**Open concerns:** [unified-gateway-challenge-open-concerns.md](./unified-gateway-challenge-open-concerns.md) lists C1–C16; **C1 and C2 are resolved in this plan** (Step 8); **C3 is resolved in Step 12** by landing the MLNode prompt-render client from [#2093](https://github.com/gonka-ai/gonka/pull/2093) (`POST /v1/chat/completions/render`); **C4 is resolved in Step 12** (the render route is always on; hosts do not probe it, and Branch A has no capable-weight gate); **C5 is resolved by referring to [speculative-proxy.md](./speculative-proxy.md)** (no new reconnect path); **C6 is log-only for now** ([Step 2b](#step-2b-protocol-gate-and-structural-strike-logging)), chain penalty in [Step 16](#step-16-chain-side-structural-strike-penalty); **C7: observe-mode challenges are deferred** (WARN/metric only; no vote collection); **C8–C9: durable evidence bound to the winning attempt** ([Step 6](#step-6-gateway-evidence-capture)); **C10: withhold Finish when strike-eligible** ([Step 2](#step-2-applychallenge-skeleton) / gateway compose); **C11: span evidence cap derived from Join/SignEvery** (never overflow); **C12: challenge/collection immediate; sealed → votes refused** ([Step 4](#step-4-gateway-collection-skeleton)); **C13: final signed count = `completion_tokens` via tail-frame bump** ([Step 7](#step-7-align-the-signed-token-count-with-completion-tokens)); **C14: paid validation freezes `floor((input_tokens + output_tokens) × TokenPrice / 8)`** ([Step 14](#step-14-case-3-gateway-paid-trigger)); **C15: Case 2 uses record / signed `max_tokens`** ([Step 12](#step-12-case-2-context-limit)); **C16: public-validation chat-frame section aligned** ([public-validation-assignment-plan.md](./public-validation-assignment-plan.md)). Read the rest before starting Steps 2b, 6, 7, 8, 12 and 14.

**Not in this tree (checked):** #2088 (`MsgChallenge`, `VerifyChallenge`, `emptyBodyVerdict`) did not land as a whole PR. **Step 12 is in this tree:** the voter POSTs the chat request to the MLNode at `/v1/chat/completions/render` and sets `rendered` to `len(token_ids)`. That call applies the chat template and stops. It does not call `/inference/v1/generate`, and it does not call `/tokenize`. The MLNode proxy already forwards `/v1`. The runner always launches vLLM 0.30 or later with `--enable-scale-out`, so the route is always on. Hosts do not probe it. Do not add a second client.

Each step lands alone. **Do not start the next step until that step’s tests are green.** The summary table is the source of truth for progress.

## Decisions fixed by this plan

| Topic | Decision |
| --- | --- |
| Empty chunk | In a **signed** stream: Rule 1 empty-content `data:` (spill-exempt when oversized), or Rule 2 zero-content only-`[DONE]` span. Not `DoneWithoutFinish` with content. The span goes in the diff and apply checks it. No vote. See [Step 8](#step-8-case-1-empty-chunk). |
| Evidence is a *span*, not a whole body | Proof of a bad chunk or a wrong signed count is the bytes between two signatures plus the SHA-256 midstate at the earlier one (see [Span evidence](#span-evidence)). No full body, no prompt. |
| Fault grades | **Strike** for a voted kind: votes collected, applied when weight clears the threshold. A signed error and a signed empty chunk are self-checked proofs in the diff: no vote. Soft / below-threshold suspicions are **WARN + metric only** — **no observe-mode challenge** ([C7](./unified-gateway-challenge-open-concerns.md#c7); deferred). |
| Finish vs signed count | Signed count must equal `Finish.OutputTokens`. Any difference on a complete stream → WARN + metric. Finish at ×1.2 or more on a complete stream, with `end_of_stream` set, queues `MsgTokenCount`. Apply sets `Cancelled`. No vote. A usage-only gap stays a warning. Below ×1.2: no proof. |
| Span proofs are strikes | Empty chunk, and "signed count N but span holds a different content-token count", are exact proofs under the shared classifier. They are strikes with no ratio and no vote. Both spans go in the diff (`MsgEmptyChunk`, `MsgSignedCount`). Apply sets `Cancelled` and increments `HostStats.Cancelled`. `Invalid` and `Missed` stay unchanged. `MsgFalseEnd` uses the same accounting. The tail is exempt from the signed-count proof: its count is `completion_tokens`. |
| Below-strike result | **Not applied on chain.** `applyChallenge` refuses the tx unless fault weight > `VoteThreshold` (same as `applyErrorMiss`). So there is no mark flag, no lock-out, and a gateway can retry. `InferenceRecord` gets no new field. A confirmed cancel proof (`MsgEmptyChunk`, `MsgSignedCount`, `MsgFalseEnd`, `MsgTokenCount`) bumps `Cancelled`. `applyChallenge` refuses the three kinds that already have a diff proof. Until Step 12, a bare `CONTEXT_LIMIT` vote also bumps `Cancelled`. Step 12 replaces that vote with the graded tuple and refuses the bare vote. |
| Rollout boundary | No in-process stamp check. A session is bound to one `approved_versions.name`, and that name runs as its own process. Ship `MsgChallenge` only under a new protocol name. Do not same-name-roll it: the old binary cannot apply the transaction, so the state roots fork. |
| Empty | Rule 1: empty-content `data:` (spill-exempt when oversized). Rule 2: signed span with **zero content tokens** that is only `[DONE]` — same as the sparse sink (`DoneWithoutContentSendsNothing`). Content then `[DONE]` without `finish_reason` stays the existing `DoneWithoutFinish` **WARN**, not an empty-chunk strike. See [Step 8](#step-8-case-1-empty-chunk). |
| Prompt render | Case 2 counts the prompt with `POST /v1/chat/completions/render` on the voter's MLNode, the client from [#2093](https://github.com/gonka-ai/gonka/pull/2093). `rendered` is `len(token_ids)`. The route is always on. Hosts do not probe it. |
| Cut stream | Never evidence for a Finish-vs-count challenge. Only a complete signed stream qualifies. |
| Case 2 payload | A context-length error, signed or not, is judged by rendering the chat request. The request goes to voters for that check only. A claimed sum over the limit uses the same render. Case 1 never carries a prompt. |
| Signed vs unsigned path | See [Signed vs unsigned streams](#signed-vs-unsigned-streams). A chunk-signed inference uses Case 1 evidence. A signed empty chunk sets `Cancelled`. Any unsigned response with no content tokens sets `Cancelled` the same way, after the response hash matches. A legal over-limit refusal stops. |
| Gateway evidence durability | Tail / complete flag / span violations live in a **`ChallengeEvidenceStore`** (memory / SQLite / Postgres, same as the vote store) so HA failover does not drop the challenge ([Step 6](#step-6-gateway-evidence-capture), [C8](./unified-gateway-challenge-open-concerns.md#c8)). [I17](./unified-gateway-challenge-issues.md#i17) is deferred: a restart reconnects to the open stream, and an empty-stream proof that dies with the process is accepted. |
| Hedge / winner binding | Evidence is keyed by `(escrow, inference, executor)`; challenges use only the **winning** attempt’s row. Loser rows are never attached to the applied Finish ([C9](./unified-gateway-challenge-open-concerns.md#c9)). |
| Finish vs structural strike ([C10](./unified-gateway-challenge-open-concerns.md#c10)) | If the gateway has **strike-eligible** evidence, it **does not put `MsgFinishInference` in the diff**. Structural challenge runs first. Finish is composed only after the strike path clears (no invalidate). Validation never sees a `Finished` record that should have been struck. Structural and validation stay separate kinds. |
| Span evidence cap ([C11](./unified-gateway-challenge-open-concerns.md#c11)) | **Derive** the per-span retention / wire budget from `SignEvery`: `SignEvery × 16 KiB + slack`. Join is not in the product. Reject schedules whose budget exceeds 2 MiB. Capture, queue, apply, and the fault use that one cap. Covered by the Step 6 C11 test block (formula, admission, near-budget retain+strike, no silent drop, voter over-budget reject). |
| Challenge timing ([C12](./unified-gateway-challenge-open-concerns.md#c12)) | Start strike challenge and vote collection **immediately** on detection (withhold Finish). Do not wait on seal. If the inference **seals** before apply, further votes / `MsgChallenge` are **refused** — no long retry loop past seal. |
| Final signed count ([C13](./unified-gateway-challenge-open-concerns.md#c13)) | Intermediate frames: event-based. **Final / tail frame:** executor sets signed `token_count` = `completion_tokens` (bump if event count lags). Shared helpers for signer / gateway / voter. |
| Signed error | A chat-frame signature over a terminal error is enough, including a context-window error. The capped event goes in the diff with Finish. Apply checks the signature, the hash, and `IsTerminalErrorResponse`, then sets `Failed` and increments `HostStats.Failed`. `Missed` stays unchanged. No vote. An oversized event keeps today's `MsgErrorMiss` vote. See [Step 8a](#step-8a-signed-error-miss). |
| Paid validation ([C14](./unified-gateway-challenge-open-concerns.md#c14)) | Same ledger as Start and Finish. Formula and branches: [Paid validation](./proposals/error-finish-miss.md#paid-validation). [Step 14](#step-14-case-3-gateway-paid-trigger) adds the tx. |
| Effective `max_tokens` ([C15](./unified-gateway-challenge-open-concerns.md#c15)) | Case 2 uses record / signed start value (post-gateway default and cap), never the client’s omitted raw field. |
| Public-validation wording ([C16](./unified-gateway-challenge-open-concerns.md#c16)) | [Chat-frame mismatch votes](./public-validation-assignment-plan.md#chat-frame-mismatch-votes) names the same kinds as this plan (`EMPTY_CHUNK`, `SIGNED_COUNT_MISMATCH`, `TOKEN_COUNT`). |

---

## Signed vs unsigned streams

Chat-frame join/sign is optional per inference (gateway enable + session `ChatFrameJoin` / `ChatFrameSignEvery`). The challenge path splits on whether that inference actually produced a signed Chat stream.

| Inference | What the gateway has | Empty stream | Token-count / output mismatch | What revalidation needs |
| --- | --- | --- | --- | --- |
| **Chunk-signed** (`ChatFrames` non-nil and at least one verified frame) | One retained evidence set: tail `ChatFrameEvidence` and any span-violation snapshots from that stream | Signed empty span in the diff. Apply checks it, sets `Cancelled`, increments `HostStats.Cancelled`. No vote. No frames at all is not proof | Signed-count mismatch is `MsgSignedCount`. Finish vs the flagged tail is `MsgTokenCount`. Both set `Cancelled`. Apply grades the proof. No vote | The span, or the tail frame, in the diff. No executor payload. |
| **Unsigned** (signing disabled for the inference, or no signed frame) | No Chat-frame evidence (`ok == false`) | **Case 3 empty stream.** Any body with no content tokens is `Cancelled` once `sha256(payload)` matches the response hash. No ML. A legal over-limit refusal stops before that cancel | Goes through **Case 3 full validation** (`VALIDATION`). The validators fetch the executor payload and run ML | The record’s **response hash** binds a fetched body. A no-token body needs that payload and no ML pass. A legal refusal needs the prompt, rendered on the voter’s own MLNode |

**Zero-token body.** Voters POST the chat request to their own MLNode at `/v1/chat/completions/render` and set `rendered` to `len(token_ids)`. Effective `max_tokens` is the record value. A model in the `InputSpread` table (DeepSeek-V4 96, MiniMax-M2.7 8, GLM-5.3-Flash 8) is a legal refusal when `rendered + InputSpread + effective_max_tokens > limit` and Finish claims no output. That refusal stops. Every other body with no content tokens is [Step 13](#step-13-case-3-validation-kind-on-the-bus): `MsgEmptyResponse` sets `Cancelled`. A model outside the table uses spread 0, and a refusal that fits at 0 but not at 96 abstains. An unknown limit and a render error abstain. A signed context-length phrase stays [Step 12](#step-12-case-2-context-limit) (`MsgContextLimit`, `Cancelled`). The route is always on. Hosts do not probe it, and the check has no capable-weight gate.

**Known gap (unsigned Case 3):** if the executor does not return the payload when validation / a paid challenge asks for it, that silence is **not** counted as cheating under this plan. Validators cannot re-hash what they never receive, and withholding is not a structural strike. Treat as a known gap (same class as today’s payload-unavailable validation outcomes); do not invent a new “silent executor = invalid” rule here.

---

## Delivery order

| Phase | What lands | Cases covered |
| --- | --- | --- |
| **A. Structure** | Proto, strike-only apply, RPC, gateway collection (**strike only**), identity, vote store | Scaffold for all |
| **B. Case 1** | Signed error, empty chunk, signed-count, and Finish-vs-tail apply from the diff. The three count and empty proofs set `Cancelled` | No ML node, no executor fetch |
| **C. Case 2** | Context length: MLNode `/v1/chat/completions/render`. A signed context-length error uses the same legal-refusal check as Case 3 | Prompt token ids, no generation |
| **D. Case 3** | Any no-token body sets `Cancelled` after the response hash matches. A legal over-limit refusal stops. A body with tokens is full validation. A paid ML check freezes `floor((input + output) × TokenPrice / 8)` | Payload hash match, no ML, for a no-token body |
| **E. Chain strike** | Inference-chain penalty for structural strikes ([C6](./unified-gateway-challenge-open-concerns.md#c6)) | Later; log-only until then |

---

## Implementation status

| Step | Work | Status |
| --- | --- | --- |
| [1](#step-1-challenge-protos-and-domain-tags) | Challenge protos, kinds, evidence oneof, domain tags | Done |
| [2](#step-2-applychallenge-skeleton) | `applyChallenge` (strike-only); gateway **withholds Finish** when strike-eligible ([C10](./unified-gateway-challenge-open-concerns.md#c10)) | Done |
| [2b](#step-2b-protocol-gate-and-structural-strike-logging) | Structural strikes **logged** (no in-process protocol gate; chain penalty later in [Step 16](#step-16-chain-side-structural-strike-penalty)) | Done |
| [3](#step-3-verifychallenge-rpc-skeleton) | `VerifyChallenge` RPC + host dispatch by kind | Done |
| [4](#step-4-gateway-collection-skeleton) | Gateway collect / filter / send; **immediate** strike collection; sealed refuses votes ([C12](./unified-gateway-challenge-open-concerns.md#c12)) | Done |
| [5](#step-5-durable-vote-store) | One kept vote per inference (memory / SQLite / Postgres) | Done |
| [6](#step-6-gateway-evidence-capture) | Durable evidence; winner bind; **span budget from SignEvery** ([C8](./unified-gateway-challenge-open-concerns.md#c8)–[C11](./unified-gateway-challenge-open-concerns.md#c11)) | Done |
| [7](#step-7-align-the-signed-token-count-with-completion-tokens) | Executor signs a count equal to `completion_tokens` | Done |
| [8a](#step-8a-signed-error-miss) | Signed terminal error → `Failed` in the diff, no vote | Done; gaps in [step-8-gaps](./unified-gateway-challenge-step-8-gaps.md) |
| [8](#step-8-case-1-empty-chunk) | Case 1: empty chunk applied from the span, no vote | Done; gaps in [step-8-gaps](./unified-gateway-challenge-step-8-gaps.md) |
| [9](#step-9-case-1-signed-count-vs-span-content) | Case 1: signed count N, span holds fewer tokens | Done |
| [10](#step-10-case-1-finish-vs-signed-count) | Case 1: Finish vs signed count (WARN below ×1.2; strike at ×1.2) | Done |
| [11](#step-11-case-1-integration-and-abuse) | Case 1: offline executor, forged / replayed evidence, metrics | Done |
| [12](#step-12-case-2-context-limit) | Case 2: MLNode `/v1/chat/completions/render`. Legal context-length refusal, signed or unsigned, uses that count | Done |
| [13](#step-13-case-3-validation-kind-on-the-bus) | Case 3: `VALIDATION` is an ack. Any no-token body sets `Cancelled`. A legal over-limit refusal stops. A body with tokens runs `MsgValidation` | Done |
| [14](#step-14-case-3-gateway-paid-trigger) | Case 3: `MsgPayValidation` freezes `floor((input + output) × TokenPrice / 8)` and pays it to the voters | Done |
| [Follow-up](#follow-up-one-validation-pipeline) | One validation pipeline: the paid start and the owed validator share admission and `enqueueValidation` | Enqueue landed. Paid start closed until one validator is selected |
| [16](#step-16-chain-side-structural-strike-penalty) | Chain-side structural strike penalty ([C6](./unified-gateway-challenge-open-concerns.md#c6)) | Not started (after Steps 1–14) |

---

## Span evidence

The sparse signature covers a **running hash of the whole uncompressed prefix** plus a cumulative token count. A chunk cannot be checked alone against it, and one signature may cover up to `SignEvery` chunks (default 13, max 4096). So a proof of "this chunk is bad" is:

| Part | Why |
| --- | --- |
| `prev`: previous verified `ChatFrameEvidence` (or "stream start": count 0, hash = `newChatStreamHash(escrow, inference, promptHash)` digest) | Anchors the span start. Verified like any frame. |
| `prev_midstate`: `encoding.BinaryMarshaler` state of the SHA-256 at `prev` | Lets the voter continue hashing without the earlier bytes. Voter checks `midstate.Sum() == prev.content_hash`; it cannot be forged without breaking SHA-256. |
| `span_bytes`: uncompressed bytes from `prev` to `cur` | The only content sent. Budget is **`SignEvery × 16 KiB + slack`** ([C11](./unified-gateway-challenge-open-concerns.md#c11)); a legal schedule never overflows. |
| `cur`: the signed `ChatFrameEvidence` that ends the span | The executor’s signed claim about the span. |

**Span budget (C11 — never overflow)**

Worst case between two signatures is `SignEvery` chunks. The sink cuts each chunk at `chatGzipCoalesceMax` (16 KiB). Join groups content tokens inside a chunk and does not multiply the byte cap. Use one shared helper, e.g.:

```text
SpanEvidenceBudget(Join, SignEvery) = SignEvery * chatGzipCoalesceMax + SpanEvidenceSlack
```

(`SpanEvidenceSlack` covers finish/usage/`[DONE]` tails on the last chunk — small fixed constant. `Join` stays in the signature so callers compile; it is not multiplied.)

Rules:

1. **`SpanEvidenceBudget(Join, SignEvery)` is the retention and challenge wire cap** for that inference’s schedule — not a fixed global 256 KiB that silently drops. Capture, queue, apply, and the fault compare against this one number.
2. **Schedule admission:** when setting session / per-inference `ChatFrameJoin` / `ChatFrameSignEvery`, compute the budget. If it exceeds `MaxSpanEvidenceAbsolute` (2 MiB), **reject the schedule** (config / create / enable path). That ceiling is admission only. Do not run chat-frame signing with a schedule that cannot fit evidence.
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
- **No** `InferenceRecord` field. A successful strike sets `Cancelled`. A vote applies Finish first. A cancel proof still applies from `Started` when Finish was withheld ([C10](./unified-gateway-challenge-open-concerns.md#c10)).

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

1. Detect strike-eligible evidence → persist evidence (Step 6). A vote (`RunChallenge`) applies a pending Finish before it asks anyone, then sends `MsgChallenge` in a later diff. A cancel proof still withholds Finish so the proof and Finish share one diff.
2. Strike weight `> VoteThreshold` → `MsgChallenge` sets `Cancelled`.
3. Challenge clears (below threshold after retries, or voters all `NONE`, or collection ends without a strike) → Finish is already applied.
4. Soft WARN-only cases (below ×1.2, etc.) do **not** withhold Finish.

A cancel proof still keeps the record off `Finished` until that proof applies. A vote applies Finish first, so the record is `Finished` while the votes are collected, and the later `MsgChallenge` unwinds that credit when it strikes.

**`applyChallenge` (state machine)**

- Verify each vote: slot in group, one per address, signature recovered then `hostSignerAllowedLocked`, binds the record identity / hashes the kind requires, voter is not the executor, `fault == STRIKE`. Any bad vote → refuse the whole tx (like `applyErrorMiss`).
- Sum strike weight (`addressToSlotCount`). `<= VoteThreshold` → refuse (`ErrInsufficientVotes`). **Nothing is recorded**, so the gateway may retry with more votes.
- `> VoteThreshold` → **Cancelled**. From `Finished`, refund `ActualCost`, subtract it from `Cost`, decrement `Finished` when it is above 0, and subtract the credited passes from `Validated`. From `Started`, refund `ReservedCost` and leave `Cost`, `Finished`, and `Validated` unchanged. `hs.Cancelled++`. `Invalid` and `Missed` stay unchanged.
  - Accept **Started** or **Finished**. Refuse `Validated`, `Challenged`, `Invalidated`, `Cancelled`, `Failed`, and a sealed inference ([C12](./unified-gateway-challenge-open-concerns.md#c12)).
- `EMPTY_CHUNK`, `SIGNED_COUNT_MISMATCH`, and `TOKEN_COUNT` are proved in the diff and refused here. Until Step 12 the remaining vote is `CONTEXT_LIMIT`. `UNSPECIFIED` and `VALIDATION` are refused (`ErrUnsupportedChallengeKind`); validation stays on `MsgValidation` until Step 13. An applied kind is recorded in the log line only.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestApplyChallenge_AboveThresholdInvalidates` | Strike weight > threshold → `Cancelled`, `Cancelled + 1`, `Invalid` unchanged, balance restored |
| `TestApplyChallenge_FromStartedWhenFinishWithheld` | Started → `Cancelled`, refund `ReservedCost`, `Invalid` unchanged; no Finish in the diff |
| `TestApplyChallenge_AccountingMatchesRule` | Cost / Finished / Cancelled / Validated for Started and Finished, including the Finished clamp. `Invalid` unchanged |
| `TestApplyChallenge_BelowThresholdRefusedAndRetriable` | Refused, record unchanged, a later tx with more votes applies |
| `TestApplyChallenge_NoneVoteRejected` | `NONE` (and any reserved `OBSERVED`) votes in a tx → refused |
| `TestApplyChallenge_RejectsExecutorVote` | Executor address vote fails the tx |
| `TestApplyChallenge_RejectsBadSigOrDuplicate` | Whole tx refused |
| `TestApplyChallenge_ValidatedChallengedRefused` | Validated / Challenged → refuse (gateway must not rely on striking after validation) |
| `TestApplyChallenge_SealedRefused` | Sealed record → error |
| `TestApplyChallenge_StateRootUnchangedOnRefuse` | Refused tx leaves root identical |
| `TestGateway_WithholdsFinishWhenStrikeEligible` | Hold test: `WithholdFinishForStrike` keeps Finish out of the diff. Strike-eligible classification waits on Step 6 |
| `TestGateway_EmitsFinishAfterStrikeClears` | Hold test: `ReleaseStrikeFinishWithhold` lets Finish compose. Not a below-threshold or NONE collection |
| `TestGateway_DoesNotWithholdFinishOnWarnOnly` | Hold test: no withhold call, so Finish composes. WARN classification waits on Step 6 |

**Done when:** `go test ./state/` (+ gateway compose tests for withhold) green; no RPC yet. Document the protocol version name in the commit (new tx type needs an approved bump). Resolves [C10](./unified-gateway-challenge-open-concerns.md#c10).

---

### Step 2b. Protocol gate and structural-strike logging

[Status](#implementation-status).

**Chain-side penalty for structural strikes does not** ([C6](./unified-gateway-challenge-open-concerns.md#c6)): for now we only **log** (and metric) them. A dedicated chain strike lands later in [Step 16](#step-16-chain-side-structural-strike-penalty).

There is **no in-process protocol gate**. The binary that contains `MsgChallenge` only serves sessions bound to its protocol name. Older names stay on the binary that does not have this transaction. Do not roll `MsgChallenge` out under an existing name.

Apply, pin, kind, Finished-counter, and the test holes from that pass are fixed. Strike-eligible detection is still Step 6.

**Logging only (this step — no new chain penalty)**

- On an applied `MsgChallenge` (`CONTEXT_LIMIT`, until Step 12 carries the proof): bump `HostStats.Cancelled` and emit the WARN / metric with `kind` `context_limit`. `Invalid` stays the ML-validation counter.
- On an applied cancel proof (`MsgEmptyChunk`, `MsgSignedCount`, `MsgFalseEnd`): bump `HostStats.Cancelled` and emit the same WARN / metric with `kind` `empty_chunk`, `signed_count`, or `false_end`. `Invalid` and `Missed` stay unchanged. From `Started`, refund `ReservedCost`. From `Finished`, refund `ActualCost` and unwind `Cost`, `Finished`, and `Validated`.
- Do **not** yet add `invalid_structural` / per-kind fields to settlement or require the inference-chain module to interpret them. Settlement bytes stay as today for this step.
- `InferenceRecord` still gets no new field.
- Operators / alerts can act on the log and metric; there is no separate structural slash / reputation effect until Step 16.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestApplyChallenge_StructuralStrikeLogsAndBumpsInvalid` | Applied strike → `Cancelled++`, `Invalid` unchanged, WARN + metric with kind |

**Done when:** log/metric path green. Resolves the “what does the chain do now?” part of [C6](./unified-gateway-challenge-open-concerns.md#c6) as **log only**; chain penalty deferred to Step 16.

---

### Step 3. `VerifyChallenge` RPC skeleton

[Status](#implementation-status).

- `SessionService.VerifyChallenge`: owner-only (SeedHeightSync style), `RPCWeightVerify`, large-message mux, proxy heavy ACL. Evidence size caps enforced at admission (span cap, request cap). Request bytes are accepted only for `CONTEXT_LIMIT` branch A.
- Request: `inference_id`, `ChallengeKind`, evidence, catch-up diffs, and `finish_tx`. Catch-up is the committed prefix and stops at `Started`. `finish_tx` is the withheld `MsgFinishInference`. The host checks the executor signature and signs `ChallengeVoteContent.response_hash` from that Finish. It does not apply the bytes, so the verifier record stays `Started` until the deciding diff.
- Host: bind session, dispatch per kind. Each kind has a registered stub that returns `kind_not_ready` until its own step lands; unknown kind → `unsupported_kind`. `sealed` is rejected before the snapshot status is read, including when the caller still holds a `Finished` copy. The vote store is not written on that reject.
- Response: pending \| reject(cause) \| vote (signed; fault = `NONE` \| `STRIKE`). `NONE` votes are signed so the gateway can verify them before deciding the outcome.
- Follow [signature-verification.md](./signature-verification.md) §5.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestVerifyChallenge_OwnerOnly` | Group member / warm key of member cannot open |
| `TestVerifyChallenge_UnsupportedKind` | Reject cause; no vote stored |
| `TestVerifyChallenge_KindNotReady_PerKind` | Each unimplemented kind → `kind_not_ready`; implemented kinds are not |
| `TestVerifyChallenge_FinishTxLeavesStarted` | Catch-up leaves the record Started; `finish_tx` is signed and not applied |
| `TestVerifyChallenge_SealedFinishedCopyIsRejected` | `sealed` plus a Finished copy → `reject` / `sealed`; checker not run; store not written |
| `TestVerifyChallenge_OversizeEvidenceRejected` | Span over cap → reject |
| `TestRPC_VerifyChallenge_WeightAndEndpoint` | In endpoint set / weight table / traffic |

**Done when:** `go test ./transport/... ./host/` green.

The review notes in [Steps 3–4 gaps](./unified-gateway-challenge-step-3-4-gaps.md) are closed.

---

### Step 4. Gateway collection skeleton

[Status](#implementation-status).

Mirror timeout / error-miss collection. **Strike mode only** for this plan ([C7](./unified-gateway-challenge-open-concerns.md#c7): no observe-mode challenge).

**Immediate challenge ([C12](./unified-gateway-challenge-open-concerns.md#c12) — required)**

- On strike-eligible detection: **start `RunChallenge` at once** — do not defer until Finish bind, seal proximity, or a later sweep. A pending Finish is applied before anyone is asked.
- Collection is a short, prompt round: ask every host except the executor, through `HTTPClient`, `RPCClient`, or `lazyHostClient`. Each ask gets that host's catch-up, which includes the Finish diff, so the vote binds the hash on the `Finished` record. Brief retry for pending / 429 / 503. Early-exit when the outcome is settled **on slot weight** (stop when strike weight > `VoteThreshold`, or when remaining unasked weight cannot reach it). A vote counts only when its slot owner is the address that was asked. Weight is that address's slot count. Send `MsgChallenge` under the settle barrier; `FeePerNonce`.
- The deciding diff carries only `MsgChallenge`. Apply sees `Finished` and unwinds that credit when the strike weight passes.
- `challengeInFlight` is the set of inference ids inside `RunChallenge`. Two ids can collect at once. A second call for an id already in the set returns `failed` and does not withhold again. `challengeSettle` covers that set and `finalizeInFlight`: Finalize returns while any id is in the set, and a challenge that acquires the lock after Finalize has claimed the flag returns `failed` without withholding. The phase and the sealed bit are re-read under that lock.
- **Sealed = hard stop.** If the inference seals while collection is in flight (or before apply): stop asking; do not count late votes; `MsgChallenge` / apply **refused** (same as Step 2 sealed refuse). Outcome `incomplete` or `sealed` — **not** an accusation, and **not** a cue to keep retrying past seal. Votes are simply not accepted anymore.
- Soft suspicions (below ×1.2 token gap, underbill, unsigned error, …) **do not** call `RunChallenge` — gateway WARN + metric only.
- Outcomes: `cancelled`, `none`, `incomplete`, `sealed`, `no_votes`, `nonce_cap`, `failed`, `unsupported_protocol`.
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
| `TestApplyChallenge_SealedRefused` | Sealed record → `MsgChallenge` refused (votes not accepted); landed in Step 2 |
| `TestRunChallenge_SettleBarrier` | Escrow not settled while collection runs |
| `TestRunChallenge_NonceCap` | Cap → `nonce_cap`, no partial apply |
| `TestRunChallenge_DecideChallengeSignsFinishHash` | Deciding diff applies Finish, then `MsgChallenge`; the pending Finish stays held |
| `TestRunChallenge_BelowThresholdComposesFinish` | Below threshold releases the hold and Finish composes. Same release for `no_votes`, all-`NONE`, compose failure, and a nonce cap taken after the hold |
| `TestCollectChallengeVotes_ProductionClientsBindAskedHost` | One ask per non-executor through the production client; catch-up has no Finish; forged and relayed votes drop; a later honest vote counts |
| `TestRunChallenge_OverlappingIDsAskAndBlockFinalize` | Two ids collect at once; Finalize waits; a duplicate call for one id does not drop its hold |

**Done when:** `go test ./user/` collection tests green (including immediate start + sealed stop). Resolves [C12](./unified-gateway-challenge-open-concerns.md#c12).

The review notes in [Steps 3–4 gaps](./unified-gateway-challenge-step-3-4-gaps.md) are closed.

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

`VerifyChallenge` returns the kept vote for `(escrow, inference, kind)` without grading again. A later kind on the same inference gets its own vote. The first put wins. The host process opens that store on its session-storage backend. Rows older than the seal horizon are pruned. A stored vote for a sealed inference is returned as `reject` / `sealed`.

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
| `TestSpanEvidenceBudget_DerivedFromJoinSignEvery` | `SpanEvidenceBudget(J,S) == S*chatGzipCoalesceMax + slack` for several `(J,S)` pairs; Join does not change it |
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

The gateway keeps the winning attempt's tail, stream-complete flag, and violation spans in `ChallengeEvidenceStore` on the same backend as its other HA data. `ForWinner(escrow, inference)` returns that row only after the winner is recorded. A schedule whose `SpanEvidenceBudget` exceeds `MaxSpanEvidenceAbsolute` is rejected. A span longer than that budget is rejected before a vote is signed. Evidence rows are pruned on the seal horizon. The stream-start span checks its midstate. Settled span bytes are dropped, and tail writes wait for the next frame or `Close`.

[I17](./unified-gateway-challenge-issues.md#i17) stays deferred. A gateway restart reconnects to the stream that is still open. A pending signed-count span, false end, or empty-chunk span that was not yet in a sent diff may be lost with the process, and that loss is accepted.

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

The tail bump is in place for a stop stream with one usage object and `[DONE]`. An error flush and `Close` use that same tail for the count only; a signed error is [Step 8a](#step-8a-signed-error-miss), not a count challenge.

---

### Step 8a. Signed error miss

[Status](#implementation-status).

A terminal engine error that the executor signed sets `Failed`. The signature is the proof, so the diff carries the error and apply checks it. There is no `VerifyErrorMiss` round and no `RunChallenge`. A context-window error is a terminal error and takes this path.

This does not replace `MsgErrorMiss`. An unsigned error, and a signed error larger than the cap, still use that vote. [Step 12](#step-12-case-2-context-limit) later distinguishes a legal context-length refusal by tokenizing the input. Until that step replaces this apply for that phrase, the phrase stays `Failed`, and `Failed` is final.

**Proof.** `MsgSignedError` carries the error event and the chat-frame signature that covers it. The event is at most `MaxSignedErrorProofBytes` (16 KiB, the same bound as `ChatGzipCoalesceMax`). The diff is Finish, then `MsgSignedError`. Finish sorts first, so apply sees `Finished`.

**Apply.**

1. The signature recovers to the executor and covers this escrow, inference, and prompt hash.
2. `event` is the raw SSE prefix. Writing it onto the chat-stream hash equals the frame's `content_hash`.
3. `response` is the stored envelope. `sha256(response)` equals Finish `ResponseHash` or `ServedHash`, and the envelope's events are the payload lines of `event`. The gateway reads those hashes from the pending Finish while the record is still `Started`.
4. `IsTerminalErrorResponse` accepts `response`, including `maximum context length is ` and `context length exceeded`.
5. Accounting is `failFinishedLocked`: `StatusFailed`, `ActualCost` returned, `HostStats.Failed` incremented. `Missed` stays unchanged. `Failed` is final.

A bad signature or a non-error body is refused. Nothing is recorded. The gateway does not withhold Finish for this path, and it does not start a Case 1 challenge for the same stream.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestApplySignedError_VerifiedErrorIsMiss` | No votes. `StatusFailed`, cost returned, `HostStats.Failed` incremented, `Missed` unchanged |
| `TestApplySignedError_FinishSortsFirst` | Diff is Finish, then `MsgSignedError`. Apply sees `Finished` |
| `TestApplySignedError_BadSigRejected` | Refused. Record unchanged |
| `TestApplySignedError_NotAnErrorRejected` | Content event refused |
| `TestApplySignedError_ContextLengthFails` | Context-window error → `Failed`, same as any other terminal error |
| `TestApplySignedError_OversizeKeepsTheVote` | Event over 16 KiB does not enter the diff. `MsgErrorMiss` still collects votes |
| `TestGateway_SignedErrorDiffHasNoChallenge` | No `RunChallenge`, no `VerifyErrorMiss` |

**Done when:** tests green; Steps 6–7 still green.

The apply tests pass. The gateway builds the proof from the hashed prefix and the stored envelope, using the pending Finish hash. The named gateway tests still call helpers. Open gaps: [Step 8 and 8a gaps](./unified-gateway-challenge-step-8-gaps.md).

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

**Apply, no vote.** A Rule 1 or Rule 2 span is small and the executor signed it. `MsgEmptyChunk` carries that span. Apply runs the verifier above. A strike sets `Cancelled` and increments `HostStats.Cancelled`. It does not increment `Invalid` or `Missed`, and it does not read a vote. `NONE` is refused and records nothing. Finish stays withheld ([C10](./unified-gateway-challenge-open-concerns.md#c10)): the proof applies from `Started` (refund `ReservedCost`) or from `Finished` (refund `ActualCost` and unwind the finish credit). There is no `RunChallenge` and no `VerifyChallenge` for this kind.

**Gateway trigger:** when the gateway sees a **strike-eligible** Rule 1 or Rule 2 span that a signature covers, it snapshots the span (Step 6) and puts `MsgEmptyChunk` in the diff. Independent of stream completeness. Oversized Rule 1 alone, and `DoneWithoutFinish` with content, do not start this kind. A signed error is [Step 8a](#step-8a-signed-error-miss), not an empty chunk.

**No-frame empty stream** (receipt applied, nothing signed, no content tokens) is not an `MsgEmptyChunk`: there is no span to check. It goes to [Case 3](#step-13-case-3-validation-kind-on-the-bus). Validators match the body to the response hash and do not run ML. Any such body is the same empty-stream strike (`Cancelled`). A legal over-limit refusal stops before that cancel.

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
| `TestApplyEmptyChunk_NoVotes` | Verified Rule 1 or Rule 2 span → `Cancelled`, `HostStats.Cancelled` incremented, `Invalid` and `Missed` unchanged. Vote weight is not read |
| `TestGateway_EmptyChunkProofInDiff` | Strike-eligible span → `MsgEmptyChunk`. `RunChallenge` is not called |
| `TestGateway_SpilledIgnorable_NoEmptyChunk` | C1-shaped stream → no `MsgEmptyChunk` |
| `TestGateway_DoneWithoutFinish_NoEmptyChunk` | Content then DONE without finish → WARN only; no `MsgEmptyChunk` |
| `TestGateway_NoFrameEmptyStream_NoStrike` | WARN logged; no proof and no challenge |
| `TestVerifyEmptyChunk_OmittedPrevSigCannotSliceDone` | Finish then `[DONE]` cut to bare `[DONE]` with no `prev.sig` → refused |
| `TestVerifyEmptyChunk_ExecutorSignedDoneOnlySpanIsStrike` | Executor signed both ends of a `[DONE]`-only span → strike |
| `TestApplyEmptyChunk_SlicedDoneRefused` | Sliced `[DONE]` span → record stays `Started` |
| `TestApplyEmptyChunk_BadSpanRefused` | Bad signature or broken chain → refused, record unchanged |

**Done when:** tests green (including C1 spill and C2 Rule 2 narrowing); Steps 6–8a still green. Resolves [C1](./unified-gateway-challenge-open-concerns.md#c1) and [C2](./unified-gateway-challenge-open-concerns.md#c2).

The verifier tests pass. A span that does not start at the stream hash now requires the executor's signature on `prev`. One inference has one empty-chunk tx and one signed-error tx. A gateway restart reseeds a committed proof from the journal and queues an uncommitted empty-chunk span once from the evidence store. A host that already applied the proof refuses a second copy. `MsgEmptyChunk` opens one chunk and carries the other chunks as hashes. Apply rejects a revealed chunk larger than `Join` × 16 KiB. Gaps are closed: [Step 8 and 8a gaps](./unified-gateway-challenge-step-8-gaps.md).

---

### Step 9. Case 1: signed count vs span content

[Status](#implementation-status).

**Fault:** an intermediate signature says token count `N` at `cur`, `prev` says `p`, but the span holds fewer than `N − p` content tokens by the shared classifier (and the reverse: more). The executor signed a false statement about bytes it also hashed — an exact proof, so `STRIKE`, no ratio and no vote. `MsgSignedCount` carries the span. Apply uses the same close as `MsgEmptyChunk`: `Cancelled`, `HostStats.Cancelled` incremented, `Invalid` and `Missed` unchanged.

The tail is not this fault. Its signed count is `completion_tokens`, and a difference from the event count is the Step 7 bump. A span that ends on `[DONE]`, an error, or the `Close` signature is `NONE` when that signed count equals `completion_tokens`. An error stream is [Step 8a](#step-8a-signed-error-miss), not this kind.

**Verifier:** same checks as Step 8 (signatures, midstate, hash chain), then compare `cur.token_count − prev.token_count` to the classifier’s count over the span. Any difference on an intermediate span → `STRIKE`; equal → `NONE`. The tail exemption above → `NONE`.

**Gateway trigger:** `ChatFrameVerifier` already detects `TokenCountMismatch` on an intermediate span; it snapshots the span (Step 6), **withholds Finish from the diff** ([C10](./unified-gateway-challenge-open-concerns.md#c10)), and puts `MsgSignedCount` in the diff. There is no `RunChallenge` for this mismatch. The gateway drops the stream.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestVerifySignedCount_SpanHasFewerTokens` | STRIKE |
| `TestVerifySignedCount_SpanHasMoreTokens` | STRIKE |
| `TestVerifySignedCount_Exact` | NONE |
| `TestVerifySignedCount_FirstFrameAnchorsAtStreamStart` | prev = start (count 0) works |
| `TestVerifySignedCount_BadSigOrChain` | Reject |
| `TestApplySignedCount_Cancels` | Mismatch → `Cancelled`, `HostStats.Cancelled` incremented, `Invalid` and `Missed` unchanged |
| `TestGateway_TriggersSignedCountChallenge` | Mismatch → `MsgSignedCount`, stream dropped, status `Cancelled`. No `MsgChallenge` |

**Done when:** tests green; Steps 6–8a still green. An error stream is not this kind.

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
- if Finish itself is at ×1.2 or more and the tail sets `end_of_stream`: put `MsgTokenCount` in the diff with the pending Finish. Finish sorts first. Apply runs `TokenCountFault` and sets `Cancelled`. There is no vote. A usage-only gap logs a warning and does not queue the proof;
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
| `TestGateway_TokenCountMismatchWarnsNoChallenge` | Below ×1.2 → WARN; no `MsgTokenCount` |
| `TestGateway_TokenCountStrikeAtRatio12` | Complete stream, ×1.2 → `MsgTokenCount`, status `Cancelled`. No `MsgChallenge` |
| `TestGateway_CutStreamNeverChallenges` | Honest executor, cut at 80% (ratio ≥ 1.25) → no challenge of any kind |
| `TestApplyTokenCount_Cancels` | Flagged tail at ×1.2 → `Cancelled`, `HostStats.Cancelled` incremented. A `TOKEN_COUNT` vote is refused |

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
| **A. Recount** | `Finish.InputTokens + effective_max_tokens > limit` | The input count the executor charged is wrong | **Yes**, render the chat request, no generation |
| **B. Signed context-length error** | The stream carried a context-window error inside a signature | The refusal is legal only when the rendered prompt plus effective `max_tokens` exceeds the limit. The same check Case 3 uses | **Yes**, render the chat request, no generation |

### Step 12. Case 2: context limit

[Status](#implementation-status).

**Common**

- Resolve `--max-model-len` from epoch model args (implement `MaxModelLen` parsing and a per-`(epoch, model)` cache in this tree; do not wait for whole #2093 to merge). The last flag wins, matching vLLM. A missing flag, a zero, or a value that is not a positive integer is unknown. Limit unknown → abstain.
- Kind `CONTEXT_LIMIT` with two evidence variants. The gateway chooses the variant from the chain values; a voter recomputes the branch itself and rejects evidence of the wrong variant.
- **Effective `max_tokens` (C15):** both branches and attached evidence use the **record / signed start** value (post-gateway default and cap). If the user omitted `max_tokens`, use the filled default the engine saw. Voters re-read that same on-chain / log field — never re-parse the raw client body for a missing field.
- **Diff proof, same shape as `MsgTokenCount`.** Voters render the chat request. The diff message carries the numbers they graded: `rendered` (`len(token_ids)`), the governance `--max-model-len`, effective `max_tokens`, and the prompt hash those numbers were counted from, with host signatures over that tuple. Apply checks the signatures, checks that the prompt hash is this inference's prompt, and checks that the numbers are a strike. It then sets `Cancelled` and increments `HostStats.Cancelled`. It does not call an MLNode. A bare `MsgChallenge` of kind `CONTEXT_LIMIT` is refused. Hosts who sign the same false `rendered` still pass, because apply does not render again.
- **State effect:** a strike sets `Cancelled`. `NONE` has no state effect. `Invalid` is not this counter. A refund for a provably legal refusal is a separate decision.
- **Not also `MsgSignedError`.** A context-length phrase takes this proof. `MsgSignedError` would set `Failed`, and `Failed` is final, so the render check would never run. Until this step lands, that phrase stays on `MsgSignedError` ([Step 8a](#step-8a-signed-error-miss)).

**Branch A — recount input tokens (`RequestEvidence`)**

- **MLNode render (C3):** bring the #2093 client into this tree — `CountPrompt` posting the chat request to the voter's MLNode at **`/v1/chat/completions/render`**. `rendered` is `len(token_ids)`. Drop `stream`, `stream_options`, `max_tokens`, `max_completion_tokens`, and `min_tokens` from the body before the POST: the prompt length does not depend on the output budget, and the route can refuse a `max_tokens` that does not fit beside the prompt. The call applies the chat template and returns the prompt token ids. It does not call `/inference/v1/generate` and it does not call `/tokenize`. Adapt it to this plan's Branch A recount (compare `Finish.InputTokens` to `rendered`). Do not invent a parallel HTTP client, and do not add a fallback render-server pool. A 404 means the route is missing. A 400 or 422 means the body was refused. Either one signs no tuple. Keep a conformance test that `rendered` is `len(token_ids)`. Honest builds of one model can still disagree by `InputSpread` (DeepSeek-V4 96, MiniMax-M2.7 8, GLM-5.3-Flash 8). A model in that table uses its spread. A model outside it uses 0, and a refusal that fits at 0 but not at the largest tabulated spread abstains. The MLNode proxy already forwards `/v1`. The runner always launches vLLM 0.30 or later with `--enable-scale-out`, so the route is always registered. Hosts do not probe it.
- Gateway trigger: gateway holds Finish (compose withheld if Branch A will strike) and `Finish.InputTokens + effective_max_tokens > limit` (whether or not the executor produced output). Strike-eligible → withhold Finish from the diff ([C10](./unified-gateway-challenge-open-concerns.md#c10)).
- Evidence: the request bytes the gateway sent, capped (`MaxRequestEvidenceBytes`), plus model and epoch. Attached / compared `max_tokens` is **effective** ([C15](./unified-gateway-challenge-open-concerns.md#c15)).
- Voter: request hashes to the record’s `PromptHash`; count prompt tokens with the **ported #2093 render client** (the chat request to `/v1/chat/completions/render`, no generation, no executor dial); discard the request after signing the graded tuple. We expect the MLNode to work and be the same stack as the engine, so there is no separate local renderer pin. The signed tuple is what the diff carries. Apply rechecks the inequality and does not render. The route is always on. There is no startup probe, no periodic probe, no `render_available` status, and no capable-weight gate ([C4](./unified-gateway-challenge-open-concerns.md#c4)). A render call that errors does not sign a strike, because there is no graded tuple.
  - `Finish.InputTokens <= rendered + InputSpread` → `NONE` (the claim is within the measured build spread). A model outside the table has spread 0, so an equal count is `NONE`.
  - `Finish.InputTokens > rendered + InputSpread` → `STRIKE` (input overbilled; this also covers a refusal justified by an inflated count).
  - `Finish.InputTokens < rendered` → `NONE` for the challenge (underbilled; no harm). Gateway **WARN + metric only**; no observe challenge ([C7](./unified-gateway-challenge-open-concerns.md#c7)).
- Privacy: this branch **does** fan the prompt out to hosts. It is started only by the escrow owner who owns the prompt, size-capped, never persisted or logged by voters (the vote store keeps the vote, not the request), and disabled for private / TEE sessions where plaintext fan-out is not allowed.

**Branch B — signed context-length error (`ContextErrorEvidence`)**

The verdict is the legal-refusal check, the same numbers [Case 3](#step-13-case-3-validation-kind-on-the-bus) uses when an unsigned challenge fetches a context-length error. Do not strike from `Finish.InputTokens` alone. A signed context-length phrase is this proof. `MsgSignedError` would set `Failed`, and `Failed` is final, so that phrase does not apply as `Failed`.

- Gateway trigger: the stream carried a context-window error inside a signature (`maximum context length is ` or `context length exceeded`).
- Evidence: span evidence ([Span evidence](#span-evidence)) whose span contains the error event and ends at a signed frame, plus the request bytes, **effective** `max_tokens`, and `model`.
- Voter: verify the span and classify the error with the shared classifier. Render the request on the MLNode with the Step 12 client. `rendered + InputSpread + effective_max_tokens > limit` → `NONE` (legal refusal). The request still fits with that spread → sign the graded tuple. A model with no tabulated spread abstains when the request fits at spread 0 and does not fit at the largest tabulated spread. A render call that errors does not sign a strike. The gateway does not also queue `MsgSignedError` for this phrase. Apply of the diff message rechecks the tuple, including the model's spread, and sets `Cancelled`.
- An unsigned zero-token body has no span. `SelectContextLimitBranch` does not select Case 2 for it. [Step 13](#step-13-case-3-validation-kind-on-the-bus) cancels it with `MsgEmptyResponse`. A legal over-limit refusal stops. It does not send `MsgContextLimit`.
- **Scope:** only an error that arrives in-stream, with a held Finish whose counts fit the limit (compose withheld while striking — [C10](./unified-gateway-challenge-open-concerns.md#c10)). An executor that hides the error behind a pre-stream HTTP 400 leaves no signed evidence. A challenge on that path is **out of scope** here. Do **not** invent a new reconnect: follow the existing speculative race in [speculative-proxy.md](./speculative-proxy.md) (§ Immediate attempt failure — `isTrustedDeterministicRejection` / `contextRefusalIsFinal`). A trusted request-caused context-length 400 **stops escalation** for the request (return the error; other hosts would reject the same body). A host-caused 400 still escalates within `MaxSpeculativeAttempts`. Started nonces clean up via today’s timeout path. Never send a pre-stream 400 to challenge or error-miss as a strike. Resolves [C5](./unified-gateway-challenge-open-concerns.md#c5).

**Tests**

| Test | Asserts |
| --- | --- |
| `TestMaxModelLen_ParsesArgs` | Parses governance args |
| `TestMaxModelLen_LastFlagWins` | The last `--max-model-len` wins. A bad last value is unknown |
| `TestInputSpreadFor_KnownModels` | DeepSeek-V4 96, MiniMax-M2.7 8, GLM-5.3-Flash 8 |
| `TestChainContextLimits_CachesPerEpochModel` | Cache keyed by epoch and model |
| `TestContextLimit_BranchSelectedByChainValues` | Wrong-variant evidence rejected |
| `TestContextLimitRecount_MatchesFinishIsNone` | Rendered equals Finish → NONE |
| `TestContextLimitRecount_FinishInflatedIsStrike` | Finish above rendered → STRIKE |
| `TestContextLimit_InputSpread` | A claim inside the model's spread is NONE. Past it is STRIKE |
| `TestContextLimitError_UnknownModelNearLimitAbstains` | No tabulated spread, and the refusal is inside the largest tabulated band → no signature |
| `TestContextLimitRecount_FinishLowWarnsNoChallenge` | Finish below rendered → WARN; no challenge |
| `TestContextLimitRecount_RequestMustMatchPromptHash` | Hash mismatch → reject |
| `TestContextLimitRecount_Uses2093RenderClient` | Branch A calls the ported `#2093` `/v1/chat/completions/render` client (no second client, no `/tokenize`) |
| `TestContextLimitRecount_RenderMatchesEnginePromptTokens` | Conformance: `len(token_ids)` equals engine `prompt_tokens` for the same request (C3) |
| `TestContextLimitRecount_RenderErrorDoesNotStrike` | A render call that errors signs no tuple |
| `TestContextLimitRecount_NoRenderProbe` | No startup or periodic probe, and no `render_available` status |
| `TestContextLimitRecount_NoExecutorDial_NoRetention` | Dialer unused; request not stored after vote |
| `TestContextLimitRecount_DisabledForPrivateSession` | Gateway refuses to send the request |
| `TestContextLimitRecount_RequestSizeCap` | Oversize → reject |
| `TestContextLimitError_RenderedFitsIsStrike` | Rendered request fits the limit → STRIKE |
| `TestContextLimitError_RenderedOverLimitIsNone` | Rendered request plus `max_tokens` exceeds the limit → NONE |
| `TestContextLimitError_AttachedValuesMustMatchChain` | Edited `input_tokens` / `max_tokens` / `model` → reject |
| `TestContextLimit_UsesRecordMaxTokensNotClientOmit` | User omitted `max_tokens` → both branches use filled record / signed start value ([C15](./unified-gateway-challenge-open-concerns.md#c15)) |
| `TestContextLimitError_UnsignedGoesToCase3` | Context-length error with no signature → Case 2 does not select a branch. The verdict is Step 13 |
| `TestContextLimitError_RenderMatchesCase3` | Signed context-length error renders the request. Over the limit → NONE. Fits → STRIKE |
| `TestGateway_PreStream400ContextError_FollowsSpeculativeProxy` | Trusted context-length 400 → stop escalation per [speculative-proxy.md](./speculative-proxy.md); no challenge / error-miss strike |
| `TestGateway_PreStream400HostFault_StillEscalates` | Host-caused 400 still escalates within attempt cap; no challenge |
| `TestGateway_TriggersContextLimitRecount` | Sum > limit → Branch A |
| `TestGateway_TriggersContextErrorChallenge` | Signed context-length error → Branch B render, same verdict as Case 3 |
| `TestApplyContextLimit_CancelsFromGradedTuple` | Signed `rendered`, limit, `max_tokens`, and prompt hash that strike → `Cancelled`. A bare `CONTEXT_LIMIT` vote is refused |

**Done when:** tests green (including the #2093 render client and engine conformance); Case 1 steps still green. A bare `CONTEXT_LIMIT` vote no longer applies. Resolves [C3](./unified-gateway-challenge-open-concerns.md#c3), [C4](./unified-gateway-challenge-open-concerns.md#c4) (the route is always on; hosts do not probe it, and Branch A has no capable-weight gate), [C5](./unified-gateway-challenge-open-concerns.md#c5) (pre-stream 400 → [speculative-proxy.md](./speculative-proxy.md)), [C15](./unified-gateway-challenge-open-concerns.md#c15), and the bare-vote half of [I3](./unified-gateway-challenge-issues.md#i3). **Phase C complete.**

---

## Phase D — Case 3 (full validation on the same bus)

Reuse the existing full-validation pipeline. The challenge bus is how the gateway starts the same check. Payment is [Step 14](#step-14-case-3-gateway-paid-trigger): a check with no `MsgPayValidation` moves no balance.

**When Case 3 is the path for gateway-detected problems** ([Signed vs unsigned streams](#signed-vs-unsigned-streams)):

- **No signature, no content, and no error.** Receipt applied, a 200, nothing signed, and no error object. Validators fetch the payload and match it to the response hash. They do not run ML. A body with no tokens is an empty stream: `Cancelled`, `HostStats.Cancelled` incremented, same accounting as `MsgEmptyChunk`. It is not `MsgEmptyChunk`, because there is no signed span.
- Chat-frame signing **disabled** (or no signed frame): there is no Case 1 evidence. A **token-count / output mismatch** the gateway still cares about is started as `VALIDATION` (full validation), not as `TOKEN_COUNT` / `SIGNED_COUNT_MISMATCH`.
- **Unsigned body with no content tokens.** Render when the prompt is attached, so a legal over-limit refusal can stop. Every other no-token body is `MsgEmptyResponse`: `Cancelled`, same accounting as `MsgEmptyChunk`. A signed context-length phrase is already `MsgContextLimit`.
- Revalidation needs the **hash of the full response** already bound on the inference record. Once a validator has the payload, matching that hash is enough to know it is checking the same bytes the gateway / executor claimed.
- **Known gap:** an executor that refuses to return the payload on the challenge / validation fetch is **not** treated as cheating here. Silence stays a non-strike (payload-unavailable / incomplete), same as today’s validation fetch gap.

### Step 13. Case 3: validation kind on the bus

[Status](#implementation-status).

This step turns `VALIDATION` on. It does not add a render client, a probe, or a second prompt-token count.

- `VALIDATION` on `VerifyChallenge` is a **request for the host to run the normal validation path** (lease, fetch, ML) and submit the usual proposer-signed `MsgValidation` / `MsgValidationVote`. The RPC response is an **ack** (`accepted` \| `reject(cause)`). A gateway cannot build a `MsgValidation` from a `ChallengeVote`.
- All results apply through existing `MsgValidation` / `StatusChallenged` tallies, so SPRT and Phase B stay one code path. `MsgChallenge` is not used for this kind. `applyChallenge` already refuses `VALIDATION`.
- A `MsgValidation` with no applied `MsgPayValidation` moves no balance. The freeze and the voter payout are [Step 14](#step-14-case-3-gateway-paid-trigger).
- A structural `NONE`, and a Step 12 `MsgContextLimit` that sets `Cancelled`, do not credit a validation pass and do not increment `Invalid`.
- Gateway trigger when unsigned and the body has tokens: a token-count mismatch, and any other non-structural suspicion that still needs a body → `RequestValidation` / `VerifyChallenge(VALIDATION)`, not Case 1 kinds. A body with no content tokens is `MsgEmptyResponse`, not this ML path.

**Unsigned zero-token error**

`SelectContextLimitBranch(signed=false, …)` does not select Case 2. The landed proof needs a signed span (`SpanIsContextLength`) and host signatures over `ContextLimitGradeContent`. This step does not send `MsgContextLimit` for an unsigned body, and it does not require the two context-length sentences. On an unsigned stream the executor chooses the sentence, and an honest engine often uses another one. The trigger is the body #2093 uses: an error that returned no generated positions.

This path does not fetch the executor payload and does not take a validation lease. The voter renders the prompt on its own MLNode. `RenderClient.CountPrompt` posts the chat request to `/v1/chat/completions/render` and sets `rendered` to `len(token_ids)`. `ContextLimitErrorStrike` and `InputSpreadFor` decide the fit. `MaxModelLen` is the last governance flag, cached per `(epoch, model)`.

- Effective `max_tokens` is `InferenceRecord.MaxTokens`. The body is not parsed again for a missing field.
- `sha256(request)` must equal `record.PromptHash`. A mismatch rejects, and nothing is stored.
- A render error stops the check. That includes a transport failure, a 404 (`ErrRenderRouteMissing`), and a 400 or 422 (`ErrRenderRefused`). No `Failed`, no `MsgValidation`.
- An unknown or zero `--max-model-len` abstains.
- A model in the table uses its `InputSpread`: DeepSeek-V4 96, MiniMax-M2.7 8, GLM-5.3-Flash 8. `rendered + InputSpread + max_tokens > limit`, with `Finish.OutputTokens == 0`, is a legal refusal.
- A model outside the table uses spread 0. A refusal that fits at 0 and does not fit at 96 (`MaxTabulatedInputSpread`) abstains (`ErrContextLimitAbstain`). A refusal already over the limit at spread 0 is legal.
- A claim of output tokens is not a legal refusal. A context refusal generated nothing.
- The claimed `Finish.InputTokens` does not decide the fit. A claimed sum already over the limit is Step 12 Branch A.
- A private or TEE session does not fan the prompt out (`ContextLimitFanoutAllowed`). No render, and no cancel.

A legal refusal, an abstain, or a render error stops here.

Every other response with no content tokens is an empty stream. The sentence may be a crash, a timeout, a context-length phrase, or a 200 with an empty body. Apply is `MsgEmptyResponse`, not `MsgSignedError` and not `MsgContextLimit`. `sha256(payload)` must equal the record response hash, and `CountTokens` must report no content tokens. A hash mismatch stops this proof. A body that contains tokens goes to `VALIDATION` above. Silence on a payload fetch stays a non-strike.

Apply uses the same accounting as `MsgEmptyChunk`: `StatusCancelled`, `HostStats.Cancelled` incremented, `ActualCost` refunded from `Finished`. `Invalid` and `Failed` stay unchanged. The host does not sign a `ChallengeVote` and does not take an ML lease.

An unsigned body that did return tokens stays on `VALIDATION` and does run ML.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestVerifyChallenge_ValidationKind_RunsValidate` | Validator invoked; usual tx emitted |
| `TestVerifyChallenge_ValidationKind_AckNotVote` | Response is an ack |
| `TestVerifyChallenge_ValidationKind_InvalidOpensChallenged` | Valid=false → Challenged tallies |
| `TestVerifyChallenge_ValidationKind_ValidCreditsPass` | Only ML valid credits a pass |
| `TestChallenge_StructuralNone_NoValidationPass` | A Case 1 `NONE` does not credit a validation pass |
| `TestVerifyChallenge_Validation_ReusesLeaseRules` | Same lease / eligibility as `validateAsync` |
| `TestVerifyChallenge_ZeroTokenError_ReusesStep12Render` | Any zero-token error calls `CountPrompt` on `/v1/chat/completions/render`. The sentence is not required. `rendered` is `len(token_ids)`. No executor payload fetch |
| `TestVerifyChallenge_ZeroTokenError_LegalStops` | `rendered + InputSpread + record max_tokens > limit` and no output claim → no cancel, no lease |
| `TestVerifyChallenge_ZeroTokenError_FitsCancels` | The sum still fits → ack `empty_response`. Apply is `MsgEmptyResponse`: `StatusCancelled`. `Failed` and `Invalid` unchanged |
| `TestVerifyChallenge_ZeroTokenError_OutputClaimIsNotLegal` | Finish claims output tokens and the body has none → `Cancelled`, not a legal refusal |
| `TestVerifyChallenge_ZeroTokenError_UnknownModelNearLimitAbstains` | No tabulated spread, and the refusal is inside the 96-token band → no cancel |
| `TestVerifyChallenge_ZeroTokenError_RenderErrorStops` | 404, 400/422, or a transport error → no cancel |
| `TestVerifyChallenge_ZeroTokenError_UsesRecordMaxTokens` | Omitted client `max_tokens` uses `InferenceRecord.MaxTokens` |
| `TestVerifyChallenge_Empty200_FetchesPayloadNoML` | 200 and no tokens does not run ML |
| `TestVerifyChallenge_Empty200_Cancels` | Matching empty payload → `StatusCancelled`, `HostStats.Cancelled` incremented. `Invalid` and `Failed` unchanged |
| `TestVerifyChallenge_Empty200_HashMismatchStops` | Payload hash differs from the record → no empty-stream cancel |

**Done when:** validation kind works for owed / challenged flows without a fee. `VerifyChallenge(VALIDATION)` returns `accepted` and no `ChallengeVote`. A body with tokens runs `MsgValidation`. Any other no-token body is `MsgEmptyResponse` and sets `Cancelled`. A legal over-limit refusal, an unknown limit, a near-limit abstain, and a render error stop.

---

### Step 14. Case 3: paid validation

[Status](#implementation-status).

The ledger is [Paid validation](./proposals/error-finish-miss.md#paid-validation), next to the Start and Finish accounting. This step adds `MsgPayValidation`. `RequestValidation` does not submit it. Paid validation stays closed until one validator is selected for the check. The owed worker does not submit the pay tx. The ledger stays as written here for a diff that already contains the tx.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestPayValidation_FreezesEighth` | `Finished` with tokens `in`, `out` and price `P` sets `ValidationReserved = floor((in + out) × P / 8)` and subtracts that from `Balance` |
| `TestPayValidation_InsufficientBalance` | `Balance < V` refuses. `ValidationReserved` stays `0`. `ValidationAccounted` stays false |
| `TestPayValidation_SecondTxRefused` | A second `MsgPayValidation` on the same inference is refused. `Balance` is unchanged by it |
| `TestPayValidation_ZeroTokensRefused` | `V == 0` refuses. No freeze |
| `TestPayValidation_SettleBarrier` | `Phase != Active` refuses |
| `TestPayValidation_CleanPassPaysOneHost` | `MsgValidation` with `Valid == true` on `Finished` adds `V` to that validator slot's `Cost`. Executor `Cost` is unchanged. `ValidationReserved` becomes `0` |
| `TestPayValidation_InvalidationRefundsInferenceAndSplitsFee` | `ActualCost` returns to `Balance` and leaves the executor's `Cost`. `V` is split by `floor(V / n)` across the voting addresses. `Balance` increases by `V mod n` only |
| `TestPayValidation_ChallengeValidatedSplitsFee` | Executor keeps `ActualCost`. The same `floor(V / n)` split is credited to every voting address |
| `TestPayValidation_ShareIsPerAddress` | A two-slot voter is one member of `S`. `Cost` increases on `slot(A)` only. Tally weight is still that address's slot count |
| `TestPayValidation_UnresolvedReturnsFreeze` | Seal or settle while `ValidationReserved != 0` and the check is still `Finished` or `Challenged` adds `V` back to `Balance` |
| `TestPayValidation_ZeroFieldHashUnchanged` | A record that never pays hashes as before. A non-zero `ValidationReserved` changes the hash |
| `TestPayValidation_NoPayTxMovesNoBalance` | `MsgValidation` with no `MsgPayValidation` leaves `Balance` and every `Cost` unchanged by the check |

**Done when:** tests green. Resolves [C14](./unified-gateway-challenge-open-concerns.md#c14). **Phase D / Case 3 complete.**

---

### Follow-up. One validation pipeline

[Status](#implementation-status). The validation enqueue has landed. The paid gateway start is closed until one validator is selected. This does not change the [paid-validation ledger](./proposals/error-finish-miss.md#paid-validation).

The ML result already has one apply path: `MsgValidation` and `MsgValidationVote`. `applyChallenge` refuses `VALIDATION`. `RunChallenge` does not collect it, because `StructuralChallengeKind` is false for that kind. Payout already runs inside `applyValidation` and `resolveChallengeTalliesLocked`. Seal and settle already return an open freeze. Pending order already places `MsgPayValidation` at priority 3, `MsgValidation` at 4, and `MsgValidationVote` at 5.

Three starts still exist.

| Start | Who calls it | What it runs | What it submits |
| --- | --- | --- | --- |
| Owed worker | Each host receipt calls `collectValidationJobs` over `OwedValidationIDs` | `enqueueValidation` → `validateAsync`: lease, payload fetch, ML | Proposer-signed `MsgValidation` while `Finished`, `MsgValidationVote` while `Challenged` |
| `VALIDATION` ack | `ServeVerifyChallenge` and the in-process client, after `DecideChallenge` | A body with no tokens classifies and returns. A body with tokens is an `accepted` ack with an empty cause | That ack enqueues `validateAsync`. Cause `empty_response` does not. `DecideChallenge` does not run ML |
| Pay | Closed. `RequestValidation` and a token body in `ReviewUnsigned` do not start it | One validator is not selected yet | Nothing |

A `MsgValidation` with no pay tx still moves no `Balance` and no `Cost`. Invalidation still refunds `ActualCost`. That split is the ledger.

**Messages that stay separate**

`MsgPayValidation` stays unsigned, and the amount stays computed at apply. `MsgValidation` stays proposer-signed. Putting the fee on `MsgValidation` would freeze a balance for every owed sample. The owed worker still does not submit the pay tx.

A body with no content tokens, a legal over-limit refusal, an abstain, and a render error still return from `validationChecker` before any queue, and they still do not pay.

**Shared pieces**

1. **Admission.** One predicate, used by `RequestValidation` and `applyPayValidation`: phase `Active`, record `Finished`, not accounted, reserved `0`, fee ≠ 0, balance enough. Apply remains the authority under the lock. The session call uses that same predicate, so the queue and apply agree on a tx the queue can already judge.

2. **Host work.** A `VALIDATION` ack whose body has tokens calls `Host.enqueueValidation` with the same `validateJob` that `collectValidationJobs` builds. `validateAsync` is the only ML runner. `SetValidationRunner` goes away once that call exists. `DecideChallenge` stays a grade: it does not touch the queue. `ServeVerifyChallenge` and the in-process `VerifyChallenge` already hold the `Host`. On `accepted`, kind `VALIDATION`, and an empty cause, that server enqueues. Cause `empty_response` does not enqueue. `validating` and the mempool already drop a second job for the same inference, so a later owed scan is safe.

3. **Paid gateway start.** One session method queues `MsgPayValidation` and then calls `VerifyChallenge(VALIDATION)` on the group. It does not call `RunChallenge`. Hosts that ack a token body enqueue the owed worker's job. An unpaid suspicion does not queue the pay tx. The receipt scan stays the unpaid trigger.

**One diff.** Pay applies first. The validator's `MsgValidation` applies next. A clean pass credits that validator slot. A later close splits whatever is still reserved. A refused pay tx leaves the ML tx able to apply, and that tx moves no fee.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestVerifyChallenge_Validation_EnqueuesValidateAsync` | A token body on a `Host` enqueues one `validateJob` and emits `MsgValidation` through `validateAsync`. `SetValidationRunner` is unused |
| `TestVerifyChallenge_EmptyResponse_DoesNotEnqueue` | Cause `empty_response` leaves the validation queue empty |
| `TestPayValidation_StartAsksValidators` | The paid start queues one `MsgPayValidation` and calls `VerifyChallenge(VALIDATION)`. It does not call `RunChallenge` |
| `TestPayValidation_SameDiffPaysCleanPass` | Pay at priority 3 and `MsgValidation` in one diff. The clean pass credits the validator slot. An owed `MsgValidation` with no pay tx leaves `Balance` and every `Cost` unchanged |

Steps 13 and 14 stay green.

**Left as they are**

- Finish, the owed worker, and the empty-stream path do not submit `MsgPayValidation`.
- One tally, one lease, and no `MsgChallenge` for `VALIDATION`.
- `V`, the clean-pass recipient, and the per-address split stay the Step 14 ledger.

**Done when:** one enqueue, one payable predicate, one paid gateway start. The fee moves only after `MsgPayValidation` has applied.

---

## Phase E — Chain-side structural strike (later)

Addresses the deferred half of [C6](./unified-gateway-challenge-open-concerns.md#c6). Until this lands, a cancel proof and a voted `CONTEXT_LIMIT` challenge increment `HostStats.Cancelled` in devshard state. `Invalid` stays the ML-validation counter.

### Step 16. Chain-side structural strike penalty

[Status](#implementation-status).

**Prerequisite:** Steps 1–14 green; a short chain-side proposal exists (slash / reputation / reward reduction — pick one and document it).

**What lands**

1. **Settlement enrichment** (`MsgSettleDevshardEscrow`, `cmd/devshardctl/chain_tx_encode.go`, inference-chain `HostStats`):
   - Add `invalid_structural` (total) and per-kind counts: `empty_chunk`, `signed_count`, `token_count`, `context_limit`.
   - `applyChallenge` keeps bumping `Invalid` **and** the structural counters.
   - Encode only when non-zero (same pattern as `Validated` / `Finished`). Binaries that do not contain these counters keep today's settlement bytes. Do not same-name-roll the new fields.
   - This **does** change the state hash for gated sessions (`HostStats` is in state); `state/hash.go`, `types/snapshot_codec.go`, settlement JSON and the chain proto change together.
2. **Chain penalty:** inference-chain applies the agreed effect using the structural counters (not only undifferentiated `Invalid`). Rollout order: chain learns the fields **first**, then enable the devshard version that emits them.
3. Keep the Step 2b WARN / metric; they remain useful for ops even after the chain acts.

**Tests**

| Test | Asserts |
| --- | --- |
| `TestHostStats_StructuralCountersBumpedByStrike` | `Invalid` and the kind counter both increment |
| `TestSettlement_EncodesStructuralCountersOnlyWhenNonZero` | New fields omitted when zero |
| `TestSettlement_ChainRoundTrip` | Chain handler decodes the new fields |
| `TestChain_StructuralStrikeAppliesPenalty` | Agreed chain effect fires on structural counters (mock / unit) |
| `TestChain_OlderBinarySettlementUnchanged` | A binary without the counters encodes settlement as today |

**Done when:** settlement fields + chain penalty green; Steps 2b–14 still green. Fully closes [C6](./unified-gateway-challenge-open-concerns.md#c6). **Phase E complete.**

---

## Cross-cutting rules (every phase)

- **Previous step tests must stay green** before merging the next step.
- **No in-process protocol gate.** Ship `MsgChallenge` under a new protocol name; do not same-name-roll it. Chain-side structural penalty is [Step 16](#step-16-chain-side-structural-strike-penalty), not 2b.
- Structural kinds: **never** dial the executor for payload, carry a prompt **only** for the Case 2 input recount; silence ≠ fault.
- **Only strike challenges run.** Soft suspicions are WARN + metric only — no observe-mode collection ([C7](./unified-gateway-challenge-open-concerns.md#c7)). `NONE` votes never reach `MsgChallenge`.
- Every stream-derived judgement uses the **one shared classifier** (`scanSSE` family).
- All new signatures follow [signature-verification.md](./signature-verification.md).
- Chat-frame evidence uses existing `ChatFrameEvidence` / `devshard.chatframe.v1` only; span evidence adds hashes, not a new signature.
- Protocol version: `MsgChallenge` ships as a new `approved_versions.name`. That name is the rollout boundary. There is no second check inside the binary.

## Out of scope (follow-ups)

- A challenge on an **unfinished** stream (pre-stream HTTP 400). Handled by existing [speculative-proxy.md](./speculative-proxy.md) escalation / stop rules, not by this challenge path ([C5](./unified-gateway-challenge-open-concerns.md#c5)).
- Retiring #2088’s fetch path (it is not in this tree; no action needed unless it lands).
- Refund for provably-refused context-overflow requests (separate decision).
- TEE / private-inference packaging ([VALIDATION_PROTOCOL_PROPOSAL.md](./proposals/VALIDATION_PROTOCOL_PROPOSAL.md)).
- Missing-witness `ChallengeDue` messages ([public-validation-assignment-plan.md](./public-validation-assignment-plan.md) residuals).
- **Executor payload withholding = cheating** on Case 3 / validation fetch (known gap: silence is not a strike).
- **Observe-mode challenges** (collect votes, no apply): deferred ([C7](./unified-gateway-challenge-open-concerns.md#c7)). Soft mismatches stay WARN/metric until a future step.

## Done when (whole plan)

1. Steps 1–5: bus exists; stub kinds only.
2. Steps 6–11: a signed terminal error, including a context-window error, sets `Failed` from the diff, with no vote (Step 8a). `HostStats.Failed` increments and `Missed` stays unchanged. A signed empty chunk, a signed-count mismatch, and a Finish-vs-tail gap at ×1.2 cancel from the proof in the diff, with no vote: status `Cancelled`, `HostStats.Cancelled` incremented. Finish-vs-tail WARNs below ×1.2. None needs ML, an executor fetch or a prompt. No signature, no content, and no error waits for Case 3. Step 12's render check replaces the `Failed` apply for a context-length phrase; it does not reopen an inference already `Failed`.
3. Step 12: the MLNode `/v1/chat/completions/render` client lands here. It recounts a claimed input, and it decides whether a context-length error is a legal refusal. Signed and unsigned errors use that one check. The route is always on. Hosts do not probe it, and Branch A has no capable-weight gate ([C4](./unified-gateway-challenge-open-concerns.md#c4)).
4. Steps 13–14: full validation reachable on the same path (including an unsigned token-count mismatch). Any unsigned body with no content tokens is `Cancelled` once the response hash matches. A legal over-limit refusal stops. A paid ML check freezes `floor((InputTokens + OutputTokens) × TokenPrice / 8)` and pays that freeze to the voters; invalidation still refunds `ActualCost`. Payload silence on that fetch remains a known non-strike gap.
5. Step 16 (later): settlement structural counters + inference-chain penalty. Until then a voted `MsgChallenge` is log + existing `Invalid`, and a cancel proof is log + `HostStats.Cancelled` ([C6](./unified-gateway-challenge-open-concerns.md#c6)).
