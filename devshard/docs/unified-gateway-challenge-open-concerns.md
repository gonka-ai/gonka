# Unified gateway challenge: open concerns

**Plan:** [unified-gateway-challenge-plan.md](./unified-gateway-challenge-plan.md)  
**Design:** [proposals/unified-gateway-challenge.md](./proposals/unified-gateway-challenge.md)  
**Status:** [C1](#c1)–[C16](#c16) resolved or deferred in the plan / existing docs. Each entry names the step it blocked.

Severity: **High** can strike an honest executor or make a kind unusable. **Medium** is a missing piece the plan needs. **Low** is a decision or alignment item.

Entries marked *(code-checked)* were confirmed in the tree. The rest are inferred from reading the plan against the code and need a check when their step starts.

---

## Summary

| ID | Concern | Severity | Blocks |
| --- | --- | --- | --- |
| [C1](#c1) | Honest spill can hash an ignorable event | High → **resolved in plan** | Step 8 (spill exemption) |
| [C2](#c2) | Bare `[DONE]` rule too broad | High → **resolved in plan** | Step 8 (align with sink) |
| [C3](#c3) | MLNode tokenize endpoint not in tree | High → **resolved in plan** | Step 12 A (port [#2093](https://github.com/gonka-ai/gonka/pull/2093)) |
| [C4](#c4) | Branch A may never reach a strike | High → **resolved in plan** | [Step 15](./unified-gateway-challenge-plan.md#step-15-rollout-guide-branch-a-tokenize) |
| [C5](#c5) | Reconnect semantics after pre-stream 400 | High → **resolved (existing docs)** | Step 12 B → [speculative-proxy.md](./speculative-proxy.md) |
| [C6](#c6) | Chain-side penalty undefined | Medium → **log now; strike later** | [Step 2b](./unified-gateway-challenge-plan.md#step-2b-protocol-gate-and-structural-strike-logging) → [Step 16](./unified-gateway-challenge-plan.md#step-16-chain-side-structural-strike-penalty) |
| [C7](#c7) | Observed results have no consumer | Medium → **deferred** | Steps 4, 10 (no observe challenge for now) |
| [C8](#c8) | Evidence retention under HA failover | Medium → **resolved in plan** | [Step 6](./unified-gateway-challenge-plan.md#step-6-gateway-evidence-capture) |
| [C9](#c9) | Hedged attempts: bind to winner | Medium → **resolved in plan** | [Step 6](./unified-gateway-challenge-plan.md#step-6-gateway-evidence-capture) |
| [C10](#c10) | Validated / Challenged block strikes | Medium → **resolved in plan** | [Step 2](./unified-gateway-challenge-plan.md#step-2-applychallenge-skeleton) (withhold Finish) |
| [C11](#c11) | Span cap vs sign schedule | Medium → **resolved in plan** | [Step 6](./unified-gateway-challenge-plan.md#step-6-gateway-evidence-capture) / [Span evidence](./unified-gateway-challenge-plan.md#span-evidence) |
| [C12](#c12) | Retries vs seal horizon | Medium → **resolved in plan** | [Step 4](./unified-gateway-challenge-plan.md#step-4-gateway-collection-skeleton) |
| [C13](#c13) | Step 7 mechanism undecided | Low → **resolved in plan** | Step 7 |
| [C14](#c14) | Fee primitive undecided | Low → **resolved in plan** | Step 14 |
| [C15](#c15) | Effective `max_tokens` | Low → **resolved in plan** | Step 12 |
| [C16](#c16) | Public-validation plan wording | Low → **resolved in docs** | none |

---

## High

### C1

**Honest spill can hash an ignorable event** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 8](./unified-gateway-challenge-plan.md#step-8-case-1-empty-chunk)

In `transport/chat_gzip.go`, `scheduleSignedEvent` drops ignorable events unless `sent` is true (`already > 0 || folded`). A size-cap spill can therefore put an empty-content `data:` event into an honest signed hash.

**Resolution (in plan):** Rule 1 strikes only when the whole event fits under `chatGzipCoalesceMax` (16 KiB). Oversized Rule 1 events are spill-exempt → `NONE`, not a strike. Sink still commits spilled bytes (hash continuity); the exemption is verifier-only. Tests: `TestChatFrameSink_SpilledIgnorableEventEntersHash`, `TestVerifyEmptyChunk_SpilledIgnorableEventIsNotStrike`, `TestVerifyEmptyChunk_SpilledIgnorableDoesNotBlockOtherStrike`, `TestGateway_SpilledIgnorable_NoEmptyChunkChallenge`.

### C2

**"Bare `[DONE]`" is broader than "bare"** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 8](./unified-gateway-challenge-plan.md#step-8-case-1-empty-chunk)

An early plan draft treated Rule 2 like `DoneWithoutFinish` (`[DONE]` with no `finish_reason` anywhere in the span). That would strike contentful streams the existing verifier only WARNs on.

**Resolution (in plan):** reuse the sparse sink design. Rule 2 = signed span with **zero content tokens** that is only `[DONE]` (honest sink sends no frame for that). Content then `[DONE]` without `finish_reason` stays `DoneWithoutFinish` WARN, not an empty-chunk strike. Legitimate `finish_reason` + `[DONE]` with zero content is NONE. Tests: `TestVerifyEmptyChunk_OnlyDoneSpanIsStrike`, `TestVerifyEmptyChunk_ContentThenDoneWithoutFinishIsNone`, `TestGateway_DoneWithoutFinish_NoEmptyChunkChallenge`.

### C3

**The MLNode tokenize endpoint is not in this tree** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 12](./unified-gateway-challenge-plan.md#step-12-case-2-context-limit) branch A

A search on this branch found no tokenizer client outside an unrelated admission-control approximation in `gateway.go`. Branch A needs an endpoint that returns the same `prompt_tokens` the engine charged.

**Resolution (in plan):** Step 12 ports the existing MLNode tokenize client from [#2093](https://github.com/gonka-ai/gonka/pull/2093) — `common/validation.ContextLimitCheck` calling vLLM `/tokenize` (no prefill, no generation) — and wires it into Branch A recount. Do not invent a second client. Keep a conformance test that the count matches the engine’s `prompt_tokens` (tolerance 0 only after that holds). Multimodal / system-prompt injection behaviour follows whatever #2093’s client already documents; call out gaps in the Step 12 PR if any.

### C4

**Branch A may never reach a strike** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 12](./unified-gateway-challenge-plan.md#step-12-case-2-context-limit) branch A

Hosts with old MLNodes vote `NONE` by design. If most validators have not upgraded, strike weight can never exceed `VoteThreshold`, so the kind is permanently inert.

**Resolution (in plan):** [Step 15](./unified-gateway-challenge-plan.md#step-15-rollout-guide-branch-a-tokenize) — Branch A strike mode defaults off; gateway enables it only when `capable_weight / total_weight >= ContextLimitRecountMinCapable` (default 2/3), reading `tokenizer_available` from host status. Optional enable-after deadline never force-enables an incapable fleet. Operator checklist + metrics in that step.

### C5

**Reconnect after a pre-stream 400 re-executes the request** *(resolved — existing docs)* · [↑ Summary](#summary)

**Was blocking:** [Step 12](./unified-gateway-challenge-plan.md#step-12-case-2-context-limit) branch B scope

An early plan draft said the gateway “reconnects” a pre-stream HTTP 400. That underspecified nonce / charge / host / retry bounds.

**Resolution:** do **not** invent a new reconnect path. Reuse the already-documented speculative race in [speculative-proxy.md](./speculative-proxy.md) (§ Immediate attempt failure; also linked from [gateway.md](./gateway.md)):

- Each attempt is a **new nonce** mapped to the **next host** (`PrepareInference`); bound by `MaxSpeculativeAttempts` (default 2).
- A **request-caused** 400 — including context-length (`maximum context length is N tokens`) — is a trusted deterministic rejection (`isTrustedDeterministicRejection` / `contextRefusalIsFinal`): **stop escalation** for the whole request, return the host’s error, let in-flight attempts finish. Do **not** keep retrying other hosts for the same overflow (they would reject the same body). A suspicious host’s rejection does not stop the race.
- A **host-caused** 400 (missing tool parser, wrong model, overload, …) still escalates to the next host within the attempt cap.
- Every started nonce that fails is cleaned up as today (timeout vote on that host); this plan does **not** send pre-stream 400 to challenge or error-miss as a strike.
- Branch B evidence still requires an **in-stream** signed context error on a `Finished` record.

Step 12 B and the proposal now cite that doc instead of “reconnect”.

---

## Medium

### C6

**Chain-side penalty for structural strikes is undefined** *(resolved: log now, strike later)* · [↑ Summary](#summary)

**Was blocking:** [Step 2b](./unified-gateway-challenge-plan.md#step-2b-protocol-gate-and-structural-strike-logging)

An early plan draft added `invalid_structural` settlement fields without saying what the inference-chain module does with them.

**Resolution:**

- **Now ([Step 2b](./unified-gateway-challenge-plan.md#step-2b-protocol-gate-and-structural-strike-logging)):** on an applied structural strike, bump existing `Invalid` and **log / metric** the kind. No new settlement fields, no new chain penalty.
- **Later ([Step 16](./unified-gateway-challenge-plan.md#step-16-chain-side-structural-strike-penalty)):** settlement enrichment + chain-side structural strike (slash / reputation / reward — pick in that step’s chain proposal). Chain learns the fields first, then enable the emitting devshard version.

### C7

**Observed results have no consumer** *(deferred — no observe challenge)* · [↑ Summary](#summary)

**Was blocking:** [Step 4](./unified-gateway-challenge-plan.md#step-4-gateway-collection-skeleton), [Step 10](./unified-gateway-challenge-plan.md#step-10-case-1-finish-vs-signed-count)

An early plan draft ran **observe-mode challenges** (collect host votes, send no tx) for soft mismatches. That had no consumer and still cost RPC.

**Resolution (for this plan):** do **not** use observe as a challenge. Soft cases (token gap below ×1.2, input underbill, unsigned context error, …) are **WARN + metric only** — no `RunChallenge`, no vote collection. `ChallengeFault.OBSERVED` may stay reserved for a **future** step that adds observe-mode challenges and a consumer (sampling / alert / cap). Until then, challenges are **strike-only**.

### C8

**Evidence retention under HA gateway failover** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 6](./unified-gateway-challenge-plan.md#step-6-gateway-evidence-capture)

Step 5 makes the vote store durable (memory, SQLite, Postgres). An early Step 6 draft kept tail evidence, the complete-stream flag and span snapshots only in process memory. If a gateway replica fails over between the stream and the challenge, that evidence is lost and the challenge never fires.

**Resolution (in plan):** Step 6 adds a gateway **`ChallengeEvidenceStore`** on the **same backends** as the vote store (memory / SQLite / Postgres). Persist tail, `stream_complete`, and span violations (keyed by escrow / inference / executor); flush violations immediately; helpers read from the store so a failover replica can still `RunChallenge`. Retention matches the seal / live-state horizon. Persist failure → no challenge from partial evidence (ERROR), not a silent false none.

### C9

**Hedged attempts must bind evidence to the winning attempt** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 6](./unified-gateway-challenge-plan.md#step-6-gateway-evidence-capture)

`redundancy.go` races several hosts. Evidence kept only “on the attempt” without a stable key can be mixed across executors: a loser’s bad span striking the winner’s Finish, or winner evidence wiped when losers are torn down.

**Resolution (in plan):** Step 6 keys `ChallengeEvidenceStore` by `(escrow, inference, executor)`. Each attempt writes only its row; challenges load the **winning** executor’s row (must match the applied Finish). Loser rows are pruned at winner-fix and never attached to the winner’s Finish; the winner’s row survives race teardown. Tests: `TestGateway_EvidenceBoundToWinningAttempt`, `TestGateway_LoserEvidenceNeverAttachedToWinnerFinish`, `TestGateway_LoserEvidencePrunedAfterWinner`, `TestGateway_WinnerEvidenceSurvivesRaceTeardown`.

### C10

**`Validated` and `Challenged` records block strikes** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 2](./unified-gateway-challenge-plan.md#step-2-applychallenge-skeleton)

If Finish is applied first, sampled validation can move the record to `Validated` / `Challenged` before a structural strike. ML validation does not check empty events or signed counts, so a later `MsgChallenge` would be refused and the lie would stand. Structural and validation stay **separate** kinds — this is not a merge.

**Resolution (in plan):** when the gateway has strike-eligible evidence, it **does not put `MsgFinishInference` in the diff**. It holds Finish locally if needed, runs the structural strike first, and only composes Finish after the strike path clears. `applyChallenge` invalidates from **Started** (Finish withheld) or `Finished` (legacy); it still refuses `Validated` / `Challenged`. Tests: `TestGateway_WithholdsFinishWhenStrikeEligible`, `TestApplyChallenge_FromStartedWhenFinishWithheld`.

### C11

**Span cap is not tied to the sign schedule** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 6](./unified-gateway-challenge-plan.md#step-6-gateway-evidence-capture)

An early draft used a fixed `MaxSpanEvidenceBytes` (256 KiB) while `SignEvery` could be up to 4096. Oversized spans were dropped and could never be challenged.

**Resolution (in plan):** derive `SpanEvidenceBudget(Join, SignEvery) = SignEvery × Join × chatGzipCoalesceMax (+ slack)`. That budget is the retention/wire cap. **Never overflow** for an admitted schedule — no silent drop. Reject schedules whose budget exceeds `MaxSpanEvidenceAbsolute`. Defaults must fit. See [Span evidence](./unified-gateway-challenge-plan.md#span-evidence).

**Tests (required in Step 6):** `TestSpanEvidenceBudget_DerivedFromJoinSignEvery`, `TestSpanEvidenceBudget_DefaultsFitAbsolute`, `TestSpanEvidenceBudget_RejectsScheduleOverAbsolute`, `TestSpanEvidenceBudget_RejectsAtSessionParamSet`, `TestGateway_AdmittedScheduleNeverDropsSpan`, `TestGateway_NearBudgetSpanRetainedAndStrikeable`, `TestGateway_BudgetOverflowIsErrorNotSilentDrop`, `TestVerifySpan_OverBudgetEvidenceRejected`.

### C12

**Collection retries are not budgeted against sealing** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 4](./unified-gateway-challenge-plan.md#step-4-gateway-collection-skeleton), [Step 6](./unified-gateway-challenge-plan.md#step-6-gateway-evidence-capture)

An early draft allowed long 429/503 retry loops that could outlast the seal window, then refuse a late `MsgChallenge`.

**Resolution (in plan):** start challenge and vote collection **immediately** on strike detection (with Finish withheld). Brief in-round retries only. If the inference **seals**, stop collection — further votes and apply are **not accepted**. Outcome `sealed` / `incomplete`, not a long post-seal retry. Tests: `TestRunChallenge_StartsImmediatelyOnDetection`, `TestRunChallenge_SealedStopsCollection`, `TestApplyChallenge_SealedRefusesVotes`.

---

## Low

### C13

**Step 7 mechanism is undecided** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 7](./unified-gateway-challenge-plan.md#step-7-align-the-signed-token-count-with-completion-tokens)

The final signed count must equal `completion_tokens`. The plan left open whether the executor adds the unaccounted tokens to the final frame or the classifier counts per engine token. Intermediate frames stay event-based, so the Step 9 span rule depends on the choice being one shared function.

**Resolution (in plan):** Intermediate frames stay **event-based**. The executor **bumps the final / tail frame’s signed `token_count` to equal `completion_tokens`**. Signer, gateway, and voter share event helpers for spans and final equality for the tail / Step 10. Tests: `TestSignedCount_FinalEqualsCompletionTokens`, `TestSignedCount_FinalFrameBumpsToCompletionTokens`, `TestSignedCount_SignerGatewayVoterAgree`, `TestSignedCount_IntermediateFramesStayEventBased`.

### C14

**Step 14 fee primitive is undecided** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 14](./unified-gateway-challenge-plan.md#step-14-case-3-gateway-paid-trigger)

No `ValidationFee` exists in the tree. A fee plus an "owed" marker needs either a record field (state-hash change, version bump) or a separate store. Decide before coding. The fee debit must not race escrow settlement.

**Resolution (in plan):** `ValidationFee` on session / escrow config. **Owed marker** in a durable store (same backends as vote / evidence stores) — **not** an `InferenceRecord` field. Diff debit under the settle barrier; protocol-owed / assigned Challenged path stays free. Tests include `TestGateway_PaidValidation_OwedNotOnInferenceRecord` and settle-barrier coverage.

### C15

**Effective `max_tokens` when the user omits it** *(resolved in plan)* · [↑ Summary](#summary)

**Was blocking:** [Step 12](./unified-gateway-challenge-plan.md#step-12-case-2-context-limit) both branches

`MaxTokens` and `Model` exist on the inference record (`types/domain.go`). If the gateway fills a default `max_tokens` when the user omits it, both branches must use the value the engine enforced, not the user's original.

**Resolution (in plan):** Both branches and attached evidence use **`InferenceRecord.MaxTokens` / signed start `max_tokens`** (after gateway default and cap). Voters re-read that log field; never re-parse a missing client JSON field. Test: `TestContextLimit_UsesRecordMaxTokensNotClientOmit`.

### C16

**Public-validation plan names the old votes** *(resolved in docs)* · [↑ Summary](#summary)

**Was blocking:** none (documentation)

[public-validation-assignment-plan.md](./public-validation-assignment-plan.md) still described the two chat-frame votes as "token count mismatch" and "signed prefix ≠ SSE artifact". They are now signed-count-vs-span, empty chunk and Finish-vs-signed-count.

**Resolution:** [Chat-frame mismatch votes](./public-validation-assignment-plan.md#chat-frame-mismatch-votes) rewritten to name `EMPTY_CHUNK`, `SIGNED_COUNT_MISMATCH`, and `TOKEN_COUNT`, and to point at [unified-gateway-challenge-plan.md](./unified-gateway-challenge-plan.md).
