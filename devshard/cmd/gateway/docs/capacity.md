# Devshard gateway — capacity and host health

Three separate questions, three separate mechanisms:

| Question | Owner |
|---|---|
| How many requests and tokens may the *gateway* have in flight, and for which model? | `limits.GatewayLimiter` |
| How many input and output tokens may *this participant* hold in flight? | `limits.ParticipantLimiter` |
| Is this participant an outlier, and what can it not serve? | `perf.Tracker` |

They are not one thing. The first protects the gateway and respects the network's view of how much of the model's capacity this gateway commands; the second protects the participant from the gateway; the third is an outlier detector plus the sticky record of what a host has proved it cannot do.

A host is removed from a pick by the participant limiter or by the ejection verdict — see [Outlier ejection](#outlier-ejection) for what the ejection verdict is capped by before routing honours it.

The design principle across all three is **adaptation instead of punishment**: an overloaded host receives less traffic within one round trip and recovers on its own, and the longest it is held out of rotation is minutes rather than a sentence it has to sit out ([rules.md](./rules.md), "Not provided").

## Capacity: what the chain says this gateway may use

`limits.Capacity` holds the latest chain snapshot and the escrow membership pushed by the registry, and answers two questions.

**Scale factor for a model** — the fraction of the network's reference weight for that model that is currently available to this gateway:

```text
scaleFactor(model) = clamp( Σ availableCurrentWeight / Σ fullWeight , 0, 1 )
```

with three fixed answers at the edges (`limits/capacity.go`, `Capacity.ModelWeights`; `limits/weights.go`, `scaleFactor`):

- Requests blocked by the chain phase → **0**.
- The model is not served → **0**.
- No reference weight observed at all → **1.0**. An unobserved baseline means unlimited, not zero.

**Escrow weight** — how much serving weight one escrow commands for a model:

```text
escrowWeight(escrow, model) = Σ_participant currentWeight[p] × hostShare[p] × available(p)
```

`hostShare` is a **normalised share**, `slots(p, this escrow) / slots(p, all live escrows)`, computed by the registry (`registry/membership.go`, `hostShares`). The type is a plain float map, so nothing stops a caller passing raw slot counts — and doing so type-checks, works, and silently gives a participant serving three escrows its full weight in each, tripling its apparent capacity so the gateway over-admits. The invariant lives only in this prose; no type enforces it.

`available` is the participant limiter's non-mutating peek, so congestion-window and cut-off state feed *back* into capacity weighting and escrow scoring (`app/compose.go`, `compose`, which hands `ParticipantLimiter.Available` to `limits.NewCapacity`).

### Two fail-safes with opposite directions

**Unknown model fails closed.** A model absent from a *populated* per-model weight view is served by nobody and gets zero — it does not inherit the all-model view (`limits/capacity.go`, `Capacity.modelServedLocked`). With no per-model view at all (cold start, or an older chain response), the generic view still applies to everything, and the two sides fall back independently so a missing full-weight entry does not suppress a present current-weight one (`limits/capacity.go`, `Capacity.currentWeightsLocked` and `Capacity.fullWeightsLocked`). This matters because `model` is unvalidated client input: without the guard an unrecognised model string inherits full network capacity.

**Unobserved weights fail open.** When neither weight view has any key at all, escrow scoring falls back to the availability-filtered membership share instead of zero (`limits/capacity.go`, `Capacity.EscrowWeight`). Zero would make every escrow score as unusable, so every request in the boot window would be refused. The test is *emptiness*, not staleness: a chain-reported participant is a key in the view whatever its weight, so an empty view means the chain named nobody.

That fallback serves requests correctly and silently, which is its own hazard — an operator sees traffic flowing and cannot tell routing is running blind. So the `WeightsUnobserved` flag of `Capacity.ModelWeights` is derived from the *same two predicates the fallback branch itself reads* and published as `devshard_gateway_capacity_weights_unobserved_by_model`. A gauge computed from the same predicates cannot drift from the behaviour it reports.

## The gateway limiter

Three dimensions — in-flight requests, in-flight input tokens and reserved output tokens in flight — at two scopes.

**The configured maxima are each model's own budget.** Two models under `max_concurrent_requests: 512` get 512 each, not 512 between them, and a per-model override replaces the configured maximum for its model rather than narrowing it further (`limits/gateway.go`, `GatewayLimiter.admissionFor`). This is forced by the dimension the cap is derived from: the effective limit below comes from *one model's* chain weight, so charging it against another model's in-flight count would make the enforced cap depend on which model's request happened to arrive first. Nothing here bounds the process across models — the escrow registry does, by rejecting an unserved model before it can reach the limiter (`api/routes.go`, `Server.chat` and `Server.routableModel`), so the model set is the operator's and not the client's, and cycling model strings mints nothing.

**Effective token limits come from weight when weight is known** (`limits/admission.go`, `weightedBound`). With a per-10 000-weight token budget configured and a baseline weight observed, the limit on each side becomes the minimum of the current-weight-derived and baseline-derived tokens — current weight can lower the cap, never lift it above the baseline. The request count stays the configured `max_concurrent_requests`, a plain backstop on goroutines and sockets that is not derived from weight; it is a ceiling as configured once a baseline weight is known and is scaled by the capacity scale factor only while none is.

**The room the hosts themselves have is a floor under that**: each side's limit is never less than the tokens their congestion windows hold between them right now (`limits/report.go`, `ParticipantLimiter.ModelRoom`). Both are priced from the same figures, so a cold fleet's door is the sum of its hosts' windows, or what its weight buys if that is more (during proof-of-compute the windows are capped, so the door is the sum of the capped windows, or what the preserved weight buys if that is more); what the two differ by is growth, and a door that stayed at the cold number would leave a request queueing in front of a host with room. When no weight is known at all, the hosts' room is the whole answer. **A weight-derived limit yields to a lone request**: a model with nothing in flight admits one request whatever its size, as a host's windows do, so a model of small weight never refuses a long prompt for good. The configured `max_input_tokens_in_flight` never yields: it is the operator's own ceiling over the input side, scaled by the scale factor, **rounded to nearest**: flooring would take a configured cap of 1 to 0 at any partial capacity, refusing every request for that model instead of degrading it. A NaN or out-of-range scale clamps to **zero**, never to one: a corrupted scale must not grant unlimited capacity (`limits/admission.go`, `scaleClamp` and `clampUnit`).

A scale factor of zero therefore means an immediate 429 rather than a queue — which is what happens while the chain is blocking requests, if a request somehow reaches the limiter at all. A weight-derived limit of zero — every host of the model cut off or none tracked, or no preserved weight — is answered at once with `ErrNoLiveWeight` and reaches the client as a 503 with the host cut-off base as `Retry-After`, counted under the `no_live_weight` rejection reason: the model has no capacity right now, which a client should not read as a quota it exceeded. While any host of the model is tracked and not cut off, its window holds at least one full request of the model on each side, so the limit does too: a model whose only live hosts have no weight admits at least one full request per host.

The capacity values are passed **in** to each acquire and never re-read from a snapshot inside the limiter, and the contract on that parameter is that they are already availability- and block-filtered (`limits/gateway.go`, `ModelCapacity`). Only the composition root satisfies it.

### The queue

If the request does not fit, it joins a queue in arrival order and its own goroutine parks in a `select` on a channel and a timer. There is no per-waiter goroutine and no broadcast on release: a releasing request decrements the counters **and hands the freed capacity directly to the queued waiter, inside the same lock hold** (`limits/gateway.go`, `waiter` and `GatewayLimiter.ReleaseForModel`). Admission is transferred, not re-contested, so an admitted waiter never competes with newly arriving requests.

Waking every waiter on each release starves the oldest: under measurement one waiter is overtaken 1.67 million times in 1.2 seconds and times out into a 429 while newer arrivals pass it.

The promotion sweep walks the queue in arrival order and skips — rather than stops at — a waiter its own model still cannot serve (`limits/gateway.go`, `GatewayLimiter.promoteLocked`). A saturated model therefore cannot stall the others, which is the whole point of the budgets being per model. Within a model it is not first-come-first-served: a waiter whose input tokens do not fit is passed by a smaller request that does, queued behind it or just arriving, which keeps the model's throughput up. Passing has a ceiling, so a large request is never starved by a stream of small ones: once the model's head has been passed 64 times or has waited half its admission wait, no request of that model passes it until it is admitted, and only from then on does the head block the model behind its own tokens (`limits/gateway.go`, `maxQueueHeadPasses`, `queueHeadPatienceDivisor`, `GatewayLimiter.passQueueHeadLocked`).

A new arrival that fits may pass a queued waiter without unfairness, because a queued waiter is by definition one that current capacity cannot serve.

Both races at the edges are handled explicitly. If the timer fires but the waiter was already promoted, the acquire *succeeds* — the slot is already held, and refusing it would leak the transfer. If the context is cancelled but the waiter was already promoted, the slot was handed to a caller that is gone, so it is released (`limits/gateway.go`, the `select` in `GatewayLimiter.AcquireForModel`).

`Reconfigure` swaps the caps and sweeps the queue, so a widened limit reaches a waiting request immediately rather than at the next release.

## The participant limiter: IOCW

State is per `{participant, model}`, and each pair carries two congestion windows rather than one: the input congestion window (ICW) over the tokens an attempt must prefill, and the output congestion window (OCW) over the tokens it reserved for its answer (`limits/host_state.go`, `hostState`). Both are taken at admission and given back together when the attempt ends. A reservation that drained as its tokens arrived would make a host look freer the longer it generates, which is exactly the host with least left to give.

**A window is sized by the weight the host earned and counted in tokens.** The model sets the step: its context length sizes a request on the input side and its output cap on the other (`limits/pricing.go`, `ParticipantLimiter.windowsForLocked`), and an answer widens the output window by that cap and the input window by the step set out below. The race compares a host's context refusal against a different number, the `--max-model-len` hosts run with ([race.md](./race.md), "Escalation").

A context length is resolved in three steps — what governance reports as `Model.context_window` (read by `chain.Reader.Models` and carried on `PhaseSnapshot.Models`), then the operator's pin `models.<id>.max_model_len`, then `fallback_max_model_len`. Governance comes first because it moves before an operator could react: a pin that outranked it would keep pricing a model at a length the chain has already changed. Only governance's latest reply outranks the pin: a length it has stopped naming ranks below the pin and above `fallback_max_model_len` (`limits/pricing.go`, `ParticipantLimiter.windowsForLocked`), which is the order the race and the balance floor read too (`config.Limits.ContextLength`). A context window above a hundred million tokens is not a unit a window could be priced in, so governance reporting one is dropped rather than clamped and that model keeps the length it was last priced at (`app/capacity.go`, `contextWindowsOf`), while an operator configuring one is refused (`config/validate.go`, `Config.Validate`).

The output side takes the model's own `max_tokens_cap` (`models.<id>.max_tokens_cap`) and falls back to the network `max_tokens_cap`, or the matching `default_max_tokens` where that is larger, because a request that names no budget is reserved at the default and the cap does not clamp it. The additive step is that same unit — one request of that model — so there is no step to tune. The input window's step is the output step scaled by `input_tokens_per_10000_weight` over `output_tokens_per_10000_weight` (`limits/pricing.go`, `inputStep`), so one answer widens the input window by the same share of the weight-priced budget as it widens the output window: 62 500 tokens at the default budgets and a 16 384-token output cap. With either budget at zero the ratio is undefined and the input window steps by a whole context length; a host with no weight steps like any other.

**No output budget passes `filters.MaxOutputTokens`, ten million.** Every path through `capOutputTokens` clamps to it, the admin bypass included, and `Validate` refuses a `max_tokens_cap`, a `default_max_tokens` or a per-model override above it (`filters/rules_tokens.go`, `capOutputTokens`; `config/validate.go`, `Config.Validate`). A request that cannot ask for more than the ceiling is a request whose price, and the window priced from it, stay inside the arithmetic that counts them ([rules.md](./rules.md), "10. Counters saturate").

**A host with nothing in flight always admits one request, whatever its size** (`limits/participant.go`, `admissionLocked`). Without that rule a prompt larger than the whole window is a request no host could ever serve. With work already in flight both dimensions have to fit, a half-open probe is one request whatever its size and is admitted whatever older leases are still in flight, and an open cut-off admits nothing at all.

That rule is a floor under the arithmetic rather than the common case for a host with weight to speak of. A request is priced against the output window at its reserved `max_tokens`, the same budget the gateway limiter charges it, and against the input window at its prompt's token count, so how many requests fit is whatever their sizes add up to.

### What a host's weight buys

The chain already says how much compute each host brought: its weight, per model, refreshed every epoch and cut when it spends that compute on proof-of-compute instead. The gateway-wide limits are priced from it — `input_tokens_per_10000_weight` and `output_tokens_per_10000_weight` turn the fleet's weight into the tokens it may hold in flight (`limits/admission.go`, `weightedBound`). **Outside proof-of-compute the same figures price each host's own windows**, so the two levels agree by construction instead of contradicting each other: the sum of what every host is allowed is what the fleet is allowed, except where the floor of one full request lifts a host above what its weight buys. While the chain reports requests blocked the gateway-wide limits take the `poc_` figures (`app/capacity.go`, `modelCapacity.ForModel`), and each host's windows keep their plain starting size but are capped by the same figures applied to the host's preserved weight (see "The PoC ceiling"). Model weight is not normalised across models, so a model whose hosts move more or fewer tokens per unit of weight takes `models.<id>.input_tokens_per_10000_weight` and `models.<id>.output_tokens_per_10000_weight` from the admin settings; the participant limiter holds one configuration per model.

```text
ICW floor   = max(weight × input_tokens_per_10000_weight / 10000,  the model's context length)    the starting size too
OCW floor   = max(weight × output_tokens_per_10000_weight / 10000, the model's output cap)       the starting size too
```

**Every host holds at least one full request of its model on each side**, however little weight the chain gave it, so a host with zero or small weight always takes one whole inference and weight only buys room once it buys more than that (`limits/pricing.go`, `flooredWindow`). A per-10 000-weight budget of 0 leaves that floor alone on its side.

Input and output stay two budgets because they cost a host differently: prefill of the input is compute-bound and runs in parallel, decode of the output is memory-bandwidth-bound and runs token by token, and both hold cache while in flight. A request reserves its whole output budget at admission and the window gives it back whole, so the output window counts reserved tokens, not the tokens an answer ends up using.

Outside proof-of-compute neither number is a ceiling: a host that keeps answering grows past both, and one that struggles is narrowed back to what its weight bought, or to one full request if that is more, and no further. Because the fleet's own door takes the hosts' room as its floor, that growth is admission the gateway can actually use rather than capacity that queues behind a cap priced for a cold fleet. Weights arrive on the phase snapshot the capacity model already watches, taking the lower of the chain's current and full views so a current weight above the full one cannot buy a wider window (`app/capacity.go`, `participantWeightsOf`).

**A window follows its floor up and its starting size down, and only down when that size actually fell** (`limits/participant.go`, `ParticipantLimiter.ObserveWeights`). Both halves are load-bearing and neither is the plain clamp it looks like. The snapshot lands every few seconds whether or not the chain said anything new, so re-basing every open window on each one would take back within a poll interval everything a host answered its way into. And a weight that moves *up* raises the starting size past nothing: a host that grew above what its old weight started at would be reset by the very snapshot that says it earned more, which is the ceiling this section denies, arriving through the back door. What the section promises — narrowed back to what its weight bought and no further — is the floor, and the floor is followed unconditionally.

The tokens a weight buys are rounded to the nearest token and never below one for a positive weight, so no whole-request rounding discards or invents room (`limits/weights.go`, `tokensForWeight`).

**`Acquire` returns a lease**: a closure that gives back exactly what it took, exactly once (`limits/participant.go`, `ParticipantLimiter.releaseFor`). The lease travels to the attempt on `scheduler.Assignment.HostSlot` and is released where the attempt ends, the same shape as the escrow hold beside it (`scheduler/contract.go`, `Assignment.ReleaseHostSlot`). The engine's view of the limiter can neither acquire nor release, so the pairing is not something a call site can get wrong.

**One answer buys one step of room.** A successful answer widens the output window by one output cap and the input window by that cap scaled by the input rate over the output rate (`limits/pricing.go`, `inputStep`), whatever the answer itself measured (`limits/congestion.go`, `grownBy`). A window widens only when its peak since the last adjustment reached half of it, so an idle host accumulates nothing (`limits/window.go`, `window.growIfEarned`). A host serving eight at once therefore climbs eight rungs in the time it takes to answer them, and one serving one climbs one. **There is no ceiling** — where a window stops is what the host's congestion signals say, not a number an operator guessed.

**Narrowing is one ladder of four factors**: soft `0.85`, hard `0.70`, severe `0.50`, and `0.90` on the window the signal did *not* blame, because prefill and decode share one device and a host struggling at one end has less to give at the other (`limits/congestion.go`, `CongestionFactors.narrowingFor`). A signal that blames the host as a whole applies its own factor to both windows and carries no cross factor. Nothing goes below the floor, which is what the host's weight bought. Any factor other than one starts that window's peak again from what is in flight, including a narrowing that finds the window already at its floor (`limits/reaction.go`, `ParticipantLimiter.narrowLocked`; `limits/window.go`, `window.narrow`).

What each answer blames, and what it does to the cut-off (`limits/congestion.go`, `responseFor`):

| The attempt ended as | Input window | Output window | Cut-off |
|---|---|---|---|
| a healthy answer, with the delay signal quiet | grows | grows | cleared, and a half-open probe recovers |
| a healthy answer, with the delay signal naming one dimension | soft when it names input, cross when it names output | soft when it names output, cross when it names input | cleared, and a half-open probe recovers |
| a healthy answer, with the delay signal naming both | soft | soft | cleared, and a half-open probe recovers |
| a late answer, from a host that missed a deadline | untouched | untouched | cleared, and a half-open probe recovers |
| `429` or `503` | soft | soft | counts when the host carried nothing else of ours for this model as the refusal landed, or when it is the half-open probe's, untouched on the race's report |
| a burn-empty the host held past the refusal timeout | soft | soft | counts when the host carried nothing else of ours for this model as the refusal landed, or when it is the half-open probe's, untouched on the race's report |
| an attempt the twenty-minute backstop cut | soft | soft | counts when the host carried nothing else of ours for this model as the refusal landed, or when it is the half-open probe's, untouched on the race's report |
| an upstream `5xx`, or an empty answer whose nonce closed | hard | hard | untouched |
| an empty answer that left its nonce open | severe | severe | counts |
| a missed receipt deadline | severe | severe | untouched |
| a missed first-token deadline | severe | cross | untouched |
| a stream whose content-token minute sat under the floor | cross | severe | untouched |
| a transport fault — a dial failure, a `403`, a clock drift | untouched | untouched | counts |
| a model outcome — a burn-empty inside the refusal timeout, an error stream, a capability refusal | untouched | untouched | untouched |

A receipt arrives before any prefill, so a receipt deadline a host missed says nothing about which half of it is slow and narrows both. A first token is what prefill produces and a silence mid-stream is what decode failed to, so each of those blames its own window and touches the other through the cross factor. A silence is the one severe signal the cut-off ignores: a host answering slowly is not the host the cut-off is for, and one that stalls again and again is the outlier detector's to withhold. A transport fault is the mirror image — it moves no window at all, because it says the host is broken rather than full, and a broken host is exactly the cut-off's business. A model outcome moves nothing and creates no state: it is what the model produced, not what the host failed to carry, and narrowing for it would penalise the wrong party (`limits/congestion.go`, `response.inert`).

Two of the rows above are the ladder reaching past the terminal an attempt carries (`engine/judgement.go`, `RaceOutcome.Verdict`). A burn-empty is the model's own output and moves nothing, until the host has held the request past the chain's refusal timeout and still returned nothing, which is a host that took on more than it could carry. An attempt still running when the twenty-minute backstop cuts it says the same thing, and both report the overload a `429` reports.

**The delay signal narrows a host before anything has failed.** `perf` keeps 64-sample p75 rings for first content and for time per output token, and a baseline per ring: the best p75 the host has held (`perf/host.go`, `latencyWindow`). `Tracker.Pressure` is the current p75 over that baseline, and a healthy answer from a host more than `host_congestion_slack` above it is soft congestion on the dimension it names rather than growth (`limits/reaction.go`, `ParticipantLimiter.OnResult`; `limits/congestion.go`, `Pressure.congestedDimension`).

One congested dimension moves both windows, like any other signal that blames one: the named window takes the soft factor and the other takes the cross factor, and neither grows, because an answer that arrived late for its host is not an answer that earned it more room. The baseline falls to a new best at once and rises a thousandth of the gap per sample, an order of magnitude slower than the ring fills: a baseline that kept up with the ring would track the latency the host currently holds, and a host degrading steadily would never read as congested.

**The cut-off** trips after `host_cutoff_after_failures` consecutive faults of the kinds that count towards it — a transport fault, an empty answer that left its nonce open, and an overload from a host that carried nothing else of ours for this model when it refused — or immediately when a half-open probe fails, because a probe gets exactly one try.

An overload is split on what the host was carrying at the moment it refused, which the race reads live rather than at its report, because by the time a race reports the host's other requests may have ended or new ones landed: the coordinator calls `CountRefusal` as it handles the attempt's `AttemptDone` (`engine/report.go`, `raceCoordinator.countRefusal`). One that refused while this gateway had nothing else on it for this model, or that was the half-open probe, is refusing work rather than full of ours, so it counts, and every host answering `503` stops costing a nonce per request once its cut-off opens; one still carrying other requests of ours is busy, so its refusal leaves the count where it was rather than clearing a streak of faults it did nothing to end. The race's report then narrows the windows and leaves the count alone, so no refusal is counted twice (`limits/reaction.go`, `ParticipantLimiter.CountRefusal` and `ParticipantLimiter.OnResult`).

Backoff is `base × 1.6^count` clamped to the maximum, with up to 20% jitter added after the clamp so hosts saturated together do not all reopen on the same tick; the count stops rising once saturated so the exponent cannot overflow the duration (`limits/reaction.go`, `ParticipantLimiter.applyBreakerLocked`). The jitter is gRPC's connection-backoff constant.

Recovery walks the ladder back down: a healthy answer while half-open clears the trip *and* decrements the backoff count. The subtle part is that it must clear the open-until timestamp and not just the probe flag — any host with a non-zero open-until reads as half-open, so clearing only the flag pins a recovered host at one probe forever. Only the probe decides: the result and the refusal of an attempt launched before the cut-off opened neither reopen it nor close it, so a slow host's older leases cannot hold it half-open for minutes nor lift it on a late success (`limits/reaction.go`, `ParticipantLimiter.OnResult` and `ParticipantLimiter.CountRefusal`).

**`Admits` is a peek, not an authority.** It evaluates the same predicate against the smallest possible request, without mutating in flight, without setting the half-open flag and without creating state for an unseen participant (`limits/participant.go`, `ParticipantLimiter.Admits`). An unseen participant answers `open` without building a throwaway state, because a fresh state is never cut off and carries nothing. The peek holds the limiter's lock for reading only, so concurrent picks do not queue behind each other, only behind an acquire, a release or a verdict.

It answers with `open`, `window_full`, `poc_ceiling` or `cut_off` rather than a bare boolean, because routing treats a busy host and a broken one differently: only a full window may be crossed by a forced send. `Available` is the same peek read as a yes or no, which is all the capacity weighting needs.

It exists because routing needs a cheap pre-filter where a stale answer costs nothing. Using it *as* the authority opens the admission time-of-check-to-time-of-use hole described in [rules.md](./rules.md); the acquire that authorises a send happens inside the same step that commits the nonce.

**`Overdraft` is the same acquire with the window's vote removed.** It takes the tokens whether or not they fit and hands back the same lease, and the only thing that still refuses it is the cut-off — open, or half-open with its probe already in flight (`limits/participant.go`, `take`). The scheduler calls it for one binding at a time, after a run of burns long enough to be worth more than the latency the overdraft costs; the rule that decides when is in [routing.md](./routing.md), "The forced send". The tokens it spends are in flight like any other request's, so the next window decision already sees them and the lease gives them back exactly once.

**The growth gate reads a peak, and that is what makes call order irrelevant.** `Acquire` records each window's in-flight high-water mark at the instant it takes the tokens, where nothing can undo it, and `OnResult` compares that peak — not the live count — against half the window (`limits/window.go`, `window.take`; `limits/reaction.go`, `ParticipantLimiter.growLocked`). This matters because the engine releases an attempt's lease before it announces the attempt is done and reports its verdict afterwards: a gate reading the live count would see the tokens already given back and refuse to widen a window that had been genuinely saturated.

Reading the peak decides identically whichever of release and result runs first, so for growth the order of the three calls is an implementation detail and **not** a contract. The live refusal count is the one reading that does depend on order: `runAttempt` gives the lease back before it emits `AttemptDone`, and the coordinator counts a refusal as it handles that event, so the in-flight count `CountRefusal` reads is the host's other work for this model at the moment of the refusal (`engine/attempt.go`, `runAttempt`).

**Manual reset.** `POST /v1/admin/participants/unquarantine` clears every model's cut-off for one participant, restores both windows to their initial size and puts them back in slow start, and reports "not found" for a participant the gateway is not tracking (`limits/window.go`, `window.reopen`). In-flight counts are left alone: they count attempts still running, not penalty.

Both limiters take a settings change without a restart. The gateway limiter swaps its whole configuration; the participant limiter keeps what each host has earned.

Governance naming a model's context length moves the bounds a host is judged against and lifts a window to the new floor, but never returns a window a run of bad answers took away (`limits/participant.go`, `ParticipantLimiter.ObserveModels`). The first length named for a model that was priced at `fallback_max_model_len` is the exception: it rebases that model's hosts both ways, as a weight change does, so a host opened on the fallback is not left at it. A governance reply that names no model is no observation rather than a chain that named nobody: the read is not counted as fetched, each model keeps the length it was last priced at, and an observation that does arrive is merged into what is already known (`chain/observer.go`, `PhaseObserver.fetchModels`). The direction is load-bearing because the floor only ever rises once a length is known — one empty reply read as an answer would reprice every model at `fallback_max_model_len` and leave every host's input window that wide for the life of the process.

An operator raising the initial window is the deliberate act, and it does lift a window that collapsed below it (`limits/participant.go`, `ParticipantLimiter.Reconfigure`) — a knob that reached only a restarted process would be useless exactly when it is reached for. Any other settings write, one that leaves the initial size where it was, keeps every narrowed window narrowed and lifts it only to the floor: an unrelated admin call during an incident must not reopen the hosts the gateway just backed off from. Nothing is lost by being generous: a host that is still failing narrows again within seconds, and the cut-off is what protects against one failing badly.

Both admission defaults are sized against the gap between arrivals rather than against a round trip. The hold grace exists because a nonce bound to a host no waiting request can use burns before the next request reaches it, so the grace has to outlast that gap. Queue depth is bounded the same way: a waiter that provably cannot reach the front inside the wait budget is refused on arrival rather than made to wait it out.

### The PoC ceiling

While an epoch proof-of-compute or a confirmation proof-of-compute is blocking requests, a host's preserved nodes are the only ones serving, and the rest of the host's weight is busy. A congestion window that grew while the whole host served would keep sending the preserved nodes more than they can hold, and an empty stream under the PoC bypass never narrows it, so the ceiling is independent of feedback. Each host's two windows are capped at `max(preserved weight × poc_*_tokens_per_10000_weight / 10000, one full request)` per direction (`limits/poc_ceiling.go`, `ceilingFor`). The figures are the same `poc_` budget that prices the gateway-wide door; the per-host ceiling is the per-host meaning of the same figures, and a figure of 0 turns the ceiling off for that model and side.

The ceiling bounds every path that sizes a window: growth stops at it (`limits/congestion.go`, `grownBy`), a settings write and every five-second weight poll lower a window to it (`limits/participant.go`, `Reconfigure`, `rebaseLocked`, `ObserveModels`), and the starting size and floor are clamped to it, so a reset reopens under it. Work already in flight above a lowered ceiling is not cancelled; new admissions wait until it drains. An idle host still admits one request of any size, as it does outside the phase.

The forced send may cross a full congestion window and never the ceiling: a host that is not idle and would pass it answers `poc_ceiling`, so the binding burns and the request's burn cap bounds what that costs (`limits/participant.go`, `take`; `scheduler/gates.go`, `blockForAdmission`). The scheduler holds a host with no room left under its ceiling as a block of its own, which neither the forced send nor the unthrottled list crosses, and a host that refused only a request too large for that room as a full window ([routing.md](./routing.md), "Where the nonce, the slot and the hold are taken"). Unthrottled participants are held at the ceiling too, because it protects the nonce. An empty stream after a receipt under the PoC bypass stays forgiven: no penalty, no narrowing, no cut-off.

The phase and its source come from the chain observer, which publishes the rule that chose the preserved nodes with each snapshot (`chain/snapshot.go`, `PhaseSnapshot.Preservation`; `app/capacity.go`, `pocPhaseOf`):

| Chain state | Preservation rule | Ceiling source |
| --- | --- | --- |
| not blocked | all | `off` |
| confirmation PoC grace, or the two blocks before an epoch PoC | all, the snapshot is not written yet | `off` |
| epoch PoC or confirmation PoC | the preserved snapshot | `preserved`: preserved weight × the `poc_` figure |
| epoch PoC | the legacy rule: the snapshot read failed or its anchor is stale | `preserved`, from the legacy allocation weights |
| confirmation PoC | the legacy rule: the snapshot read failed or its anchor is stale | `floor_only`: one full request per host |
| epoch PoC or confirmation PoC | carried over: the participants read failed on the poll that entered the phase, so the previous all-node weights are kept | `floor_only`: one full request per host, until the next good poll |

During proof-of-compute validation the snapshot's current weights also include the nodes able to validate, and the ceiling is priced on those weights. A confirmation PoC on the legacy rule fails closed because the legacy view can name the wrong set of hosts there, and a floor degrades service where over-sending an empty stream is the defect. Strict PoC mode refuses requests at the API, so the ceiling is inert there.

The ceiling per host and model is on `GET /v1/admin/hosts` as `poc_ceiling_input_tokens`, `poc_ceiling_output_tokens` and `poc_ceiling_source`. Metrics are per model only; the metric and journal lines are in `observability.md`.

## The balance floor

An escrow that runs to zero does not stop serving — it starts failing. A depleted escrow left in selection fails every request routing hands it: three of them produce 178 `insufficient escrow balance` errors in a minute, over half of a day's client-facing failures.

The floor prices what an escrow must hold to be `full` (the guarantee) and the creation floor, and retires nothing. It reads the balance alone and never the requests already on the escrow. The session's balance is net of what every started request reserved (`devshard/state/machine.go`, `applyStartInference`), and every escrow hold that counts a request is taken inside the `Advance` that commits its reservation or after it (`scheduler/dispatcher_queue.go`, `drain`; `engine/race.go`, `begin`), so nothing a hold counts is still to be charged. Counting the holds again would charge every request on the escrow twice, and because a race keeps its hold until its vote is posted, minutes after its answer, that would refuse arrivals the balance can pay and refuse a race's own hedge on account of the race itself.

There is nothing to tune: routing prices the request the way the chain does, `(input_length_bytes + max_tokens) × token_price + fee_per_nonce`, reading both prices off the escrow's own session. A token price of zero leaves only the nonce fee, and with no fee either the escrow is never priced on this rule: a floor sized in the wrong unit would misprice every escrow at once, so the gateway declines to guess.

**Both sides are priced in the units the chain charges them in, and the units are the whole point.** The chain reserves `(InputLength + MaxTokens) × token_price` (`devshard/state/machine.go`, `applyStartInference`) and then takes `fee_per_nonce` for the nonce that carries it, refusing the whole nonce when the balance left cannot pay the fee (`devshard/state/machine.go`, `applyCore`). A floor that prices either term differently is wrong in the one direction that does not show up anywhere: it lets through exactly the arrivals it exists to stop, silently, because nothing downstream compares the two numbers.

- **The input side is the body's bytes.** `InputLength` is the length of the normalised body, while the gateway's own input number is the request's prompt token count, the one the congestion windows are denominated in: the pinned tokenizer's count when the request was tokenized, or that same length divided by four otherwise ([`request.md`](request.md), "The prompt token count"). Pricing the floor in that count budgets a fraction of the input term: on an 8 KB body the chain reserves 8 192 for the prompt and the floor would budget about 2 048. The request profile therefore carries both numbers, named for what each one is (`scheduler/contract.go`, `RequestProfile`, `InputTokens` and `InputBytes`).
- **The nonce fee is charged on top.** A balance that covers the reserve but not the fee is refused just the same, so every price the floor takes — the request, the escrow's own floor — adds one fee per answer (`scheduler/escrow_pick.go`, `requestCost`). A burned nonce pays the fee too; the floor does not price the burns a pick forecasts.
- **The output side is what this request reserved.** `MaxTokens` is the number the chain is handed, and it can sit far above `max_tokens_cap`, because a per-model cap replaces the global one and an admin request skips the cap entirely (`filters/rules_tokens.go`, `capOutputTokens`).

**Two prices, because the floor is asked two different questions** (`scheduler/gates.go`, `requestReserve` and `retirementReserve`).

*Can this escrow pay for this request?* is a fact about the request, priced exactly as above. An escrow that cannot is skipped for this arrival and the caller is answered `ErrInsufficientBalance`. Nothing else follows: the escrow serves the next ordinary request unchanged.

*Is this escrow finished?* is a fact about the escrow, and it is the question the funding planner prices `full` and the creation floor on. So it reads nothing from the arriving request, whichever of the two the tick ends up choosing, and is priced on the escrow's model: its floor is the model's context length — the `--max-model-len` the chain registers, else the operator's `models.<id>.max_model_len`, the same length the race judges a context refusal against ([race.md](./race.md), "Escalation"; `config.Limits.ContextLength`) — counted as prompt bytes at the gateway's standing estimate of `filters.PromptBytesPerToken` (4), because the chain reserves a prompt by its bytes, and never less than one capped answer, which is all a model with no known length is priced at (`config.Limits.RetirementReserve`; `scheduler/gates.go`, `retirementReserve`). Nothing is added for load: the balance a session reports is already net of what its started requests reserved, so an escrow is full when that balance pays one whole race at the floor, however busy it is (`scheduler/escrow_pick.go`, `affordsAttempts`; `liquidity.Classify`).

Pricing it on the request instead lets a single arrival take an escrow that is perfectly solvent out of routing, and because the pick walks every candidate against the same price, one oversized arrival takes *every escrow of the model* out of routing in a single pick. Both terms of a request price are unbounded in the way that matters: a body reaches the ingest cap, and the chain counts that body's **bytes**, while an admin request's `max_tokens` reaches ten million.

**An unpinned model is priced at one capped answer, and a prompt past what an escrow holds is refused by balance.** With no governed length and no `models.<id>.max_model_len` pin, the floor is `max_tokens_cap` and the guarantee counts escrows full that cannot pay a long prompt; a prompt costing more than the model's `amount` less the create fee fits no escrow the planner could open, so routing answers it `insufficient escrow balance` and the planner drops the money-short mark it leaves. Pinning the length makes admission refuse a prompt past it with a context-length error, and prices the floor as prompt bytes at that length, so `amount` must be at least the create fee plus that floor times the attempts a race funds, or the guarantee is off (`model amount cannot fund a full escrow`).

**A floor of one capped answer strands an escrow.** A balance that covers a capped answer but not a long-context request refuses every long request with `ErrInsufficientBalance` and is never retired by routing, so it stays in routing answering 503 until the planner replaces it, fees wear it down or the epoch rotates it. The model's context length as prompt bytes closes most of that band but not all of it: four bytes per token is an estimate, not a bound, so a prompt whose text runs denser in bytes — non-Latin scripts, heavy JSON escaping — can still cost more than the floor near the context length, and an escrow holding less than that refuses it without routing retiring it. A request past the context length is refused by the hosts themselves. The floor is per model, so a short-context model needs a fraction of what a long-context one does.

The same split governs a nonce the session refused to compose. `Advance` answering `ErrInsufficientBalance` prices *that request*, so the dispatcher marks the escrow spent only when it also cannot cover the escrow's own floor (`scheduler/dispatcher.go`, `escrowIsSpent`), and the tick drops that mark and counts it in `devshard_gateway_planner_ignored_marks_total` rather than replacing the escrow ([escrows.md](./escrows.md), "Depletion"). One request too dear for an escrow is not the end of its life.

The funding planner keeps `full_context_slots` regular escrows above this floor (see [`escrow/README.md`](../escrow/README.md), "The funding planner").

## An empty stream has degrees

`empty_stream` is the bottom of the classification ladder: a receipt arrived, no error came, and nothing the client could render did either — not `content`, not `reasoning`, not `reasoning_content`, not a tool call. An empty string does not count, because upstream opens every reply with `{"delta":{"content":"","role":"assistant"}}` and crowning on that would hand the client a winner chosen for sending a preamble first.

That one label covers three very different hosts, so the finished-attempt line carries `stream_chunks` and `usage_tokens` whenever it fires:

| stream_chunks | usage_tokens | what it was |
|---|---|---|
| 0 | 0 | nothing after the receipt — the host took the nonce and never wrote a byte |
| > 0 | 0 | events arrived and all of them were empty |
| > 0 | > 0 | the host reported tokens it never delivered |

`stream_chunks` counts every write, not the content-bearing ones, which is what separates the first row from the second. On an empty-answer route (a profile with `empty_answer_counts_tokens`) the third row is classified as `burn_empty` instead, because there the host's own token count is the one signal that separates a model producing nothing from a host carrying nothing.

The distinction matters for what it costs. A host that answers empty after a receipt cannot have its nonce closed early: the timeout vote is only accepted once the chain's execution deadline has passed, around thirty minutes from the receipt, and the escrow's in-flight count carries it the whole time.

## What in-flight actually counts

`devshard_runtime_active_requests` is not the number of clients waiting. The escrow hold a race takes is kept "for as long as the race's vote is owed" (`engine/engine.go`, `raceRegistration.holdEscrow`), and it is released on the goroutine that posts the timeout vote for every nonce the race left unfinished — after the losers have been given their grace, which defaults to ten minutes. So a request whose answer was delivered long ago keeps its escrow's count up until the chain has been told what became of each of its nonces. Reading the gauge as "requests still generating" overstates load by however much settlement is behind.

A retired escrow stays in `Snapshot` until that count reaches zero, reporting `devshard_runtime_active` as 0 while it drains (`registry/registry.go`). Dropping it at retirement instead would hide the most interesting minutes of an escrow's life behind a panel that no longer has a series to draw.

## Outlier ejection

`perf.Tracker` answers two questions in O(1) with no lock: **is this participant withheld from routing** (`Ejected`), and **did the detector want it out at all** (`Degraded`). They differ only by the pool-wide cap, and each has exactly one job.

**`Ejected` is a routing gate.** It is one of the scheduler's eight host gates — outside the trust list, proof-of-compute-required, windows full, cut off, at its PoC ceiling, ejected, state-blocked and excluded by this waiter — so a host it names receives no request while the gate holds, unless `participants.unthrottled` names it (routing.md, "Unthrottled participants").

**`Degraded` is why the gate is not the whole story.** The cap below refuses to honour an ejection once too many of a model's hosts are failing at once, which is exactly the moment the gate stops protecting anything: those hosts stay in rotation. `Degraded` reports the verdict *before* the cap, and the race reads it for one decision — a primary the detector wanted out starts its second attempt immediately, under `primary_degraded`, rather than waiting out the receipt or first-token deadline. That hedge is bounded by the attempt budget, so a correlated outage costs at most one extra attempt per request and never an unbounded retry storm.

**What it tracks is health and latency both.** A sample carries participant, model, whether the host was responsive, and two timings: first content and time per output token (`perf/sample.go`, `Sample`). The timings feed two 64-sample rings whose p75 the escalation ladder reads; the health counters are decayed and feed ejection.

**Ejection triggers** (`perf/ejection.go`, `ejectionPolicy.evaluate`): a run of consecutive failures, or a failure rate above the threshold once the decayed volume is large enough. The minimum-volume gate is why a quiet host is not ejected by one bad request.

**The ladder.** Only a *fresh* trigger starts an ejection — an already-ejected host rides out its current timer rather than having it pushed back. Each fresh trigger lengthens the next ejection linearly in the ejection count, capped, and resets the outcome counters so the rate restarts from zero. Outcomes that land while the host is ejected are discarded the same way, whether from attempts in flight when it tripped or from traffic the cap kept routing to it, so a released host's rate is judged only on what it does after its release. The consecutive-failure run is not reset: it spans the ejection, so a host whose first answer after release fails again is ejected at once, and its first success clears it. The count decays back one rung per full healthy window, with the anchor advancing so the ladder cannot unwind faster than that.

**The pool-wide cap.** Envoy's max-ejection-percent applies per model: at most `min(fraction × known hosts, known hosts − minimum available)` ejections are honoured, resolved by ejection count first, most chronic kept out, with the participant key breaking ties.

**Why it is lock-free.** The shape is sized for a per-host, per-admission read: at five hundred hosts a scan under one global mutex costs 2.35 ms and roughly 1 300 lock acquisitions per request. The tracker publishes two atomic maps of keys to expiry times, one capped for routing and one uncapped; a read is an atomic load, a map lookup and a time comparison, with no lock. The cap and the tie-break are resolved once, at rebuild time, and each entry carries its own expiry so ageing out needs no rebuild at all. The rebuild itself is conditional — only when the membership the cap is computed over actually moved (`perf/tracker.go`, `Tracker`'s two published views, `Tracker.RecordSample` and `rebuildEjectedViewLocked`).

Stale host state is swept at most once per tenth of the staleness window, because entries age out over minutes and scanning every host on every sample costs O(hosts) under the global lock for nothing.

**Capability refusals** — an unsupported protocol version, a tool call the build does not implement, a context length it will not take — are counted, and the smallest context a host has admitted to is kept beside them. Nothing here withholds a host from routing: the counts say what to fix and how often it happened, and a refusal that repeats is a build that refuses everything rather than a one-off. Version refusals are keyed by participant, because a protocol version is a property of the build; tool and context refusals are keyed by participant and model.

## Buffered replies have a ceiling of their own

A client that asked for one whole answer is still served over a stream: the gateway forces `stream: true` upstream. The events are folded into the answer as they arrive and the raw stream is dropped, so what such a request holds is the reply being assembled — and the internal fields nobody will see are removed before the merge, not after it, so a client that did not ask for logprobs never accumulates them. `max_buffered_response_bytes` (`GATEWAY_MAX_BUFFERED_RESPONSE_BYTES`, 512 MiB) is the ceiling on every such reply at once.

The per-request cap is separate and much smaller — 32 MiB on one reply as it is assembled, the same constant the streaming path uses to bound an unterminated SSE event (`api/stream.go`, `maxBufferedResponseBytes`). This ceiling is the only bound on the *sum*, and the request limiter does not stand in for it: with `max_concurrent_requests` unset its cap comes from network weight and routinely admits thousands at once, which made the exposure one per-request ceiling times however many requests arrived.

Past the ceiling a request is refused with `503`, the same answer as a shard with no room — the gateway has nothing left to hold, which is not the caller's doing. A ceiling of zero holds nothing back, for a deployment that would rather be killed by the kernel than refuse a request. Lowering it at runtime stops admitting rather than repossessing: what is already held drains on its own.

`devshard_gateway_buffered_response_bytes` is what is held right now. Watch it before choosing a number: the sum is driven by the *typical* reply, and the ceiling only bounds the tail.

## Nothing here is persisted

Every restart starts clean: no ejections, no capability counts, every congestion window at its initial size, every cut-off closed, every decayed counter at zero. Minute-scale backoff self-heals faster than replaying stale penalties is worth. The cost is that a genuinely bad host gets one free window after every deploy.

The same clean start happens once per epoch, when `EffectiveEpochIndex` rises (`app/epoch_reset.go`). That is after the proof-of-compute has ended and the new validator set is in force, and it is the epoch the gateway already uses for epoch-scoped work; the epoch index that moves at the start of the proof-of-compute and a confirmation proof-of-compute never trigger it. The reset clears the per-host counters, failure runs, latency rings and baselines, ejection rungs and the published view, reopens every congestion window at the initial size priced from the new epoch's weights, closes every cut-off and forgets the escrow-lookup refusal runs. It keeps what describes live attempts or the host's build: the in-flight tokens and the leases that give them back, the in-flight gauge, the capability refusals, the suspicious-host pins and the per-escrow divergence blocks. The first snapshot after a start sets the baseline and resets nothing, because a fresh process is already clean. Attempts that started before the boundary can still report after it: the congestion windows and the host tracker both drop what they report by launch time, so an old attempt can neither narrow a reopened window, count towards a cut-off nor trip a first ejection rung; a result with no launch time, such as a served-binding mismatch, counts on arrival. The ejection rung crosses the epoch boundary in memory only: the reset remembers each host's rung, and an unvoteable host for its model (`perf/unvoteable_hosts.go`: it holds so many of an escrow's slots that `quorum.Voteable` is false for its own nonces) when it is next ejected resumes at the rung above the remembered one instead of the first, relaxed by one rung per healthy window that has passed since, because no timeout vote can refund an unvoteable host's unfinished sends; any other host starts from the first rung, and the memory is spent at the host's next ejection or at the next reset, whichever comes first.

The one host judgement that *is* persisted is the operator's manual suspicious-host pin, and for the opposite reason — a pin the gateway acts on but forgets on restart is a state an operator cannot see. The store is written before the in-memory copy (`app/operations.go`, `suspiciousHosts.Add`).

Two things the code does not state:

- The participant limiter forgets a `{participant, model}` pair on the window the performance tracker ages hosts out on, `perf_host_staleness_seconds`, but only a pair with no tokens and no request in flight (a request that carries no tokens counts) and no cut-off still running. The scan runs inside `Acquire`, at most once per tenth of the window, after the pair it is asked about is marked used (`limits/participant.go`, `ParticipantLimiter.forgetIdleLocked`). Giving a lease back marks the pair used as well, so a host whose verdict has not arrived yet is not forgotten between the release and the result it is about to be judged on (`limits/participant.go`, `ParticipantLimiter.release`). A forgotten host that returns starts at the initial windows with a closed cut-off, as it would after a restart.
- Ejection thresholds are re-read from configuration on every sample, so they hot-reload — but a host's decay half-life is captured when the host is first seen, so a changed half-life applies only to hosts seen afterwards.

## Configuration

| Knob | Default | Effect |
|---|---|---|
| `max_concurrent_requests` | 2 048 | Per-model in-flight request cap: scaled by capacity while no baseline weight is known and a plain ceiling once one is. |
| `max_input_tokens_in_flight` | 0 (unlimited) | Per-model input-token budget, scaled by capacity. |
| `input_tokens_per_10000_weight` | 500 000 | The input tokens each host's window starts at and is never narrowed below for every 10 000 of its weight, or one full request if that is more, growth past it being uncapped; with an observed baseline it also prices the gateway-wide input bound. |
| `output_tokens_per_10000_weight` | 131 072 | The reserved output tokens one host may hold in flight for every 10 000 of its weight, or one full request if that is more, and the fleet's output door: eight requests of 16 384 output tokens. |
| `poc_input_tokens_per_10000_weight` / `poc_output_tokens_per_10000_weight` | 1 000 000 / 262 144 | The same two, used for the gateway-wide bounds while the chain reports requests blocked, and per host as its ceiling on preserved weight (see "The PoC ceiling"); 0 turns the per-host ceiling off for that side. In the environment, a plain budget set to a non-default value moves the PoC figure to the same value unless the PoC one is set too; in a model's own settings, a plain budget set in any layer makes the model's PoC figure equal its final plain value unless a PoC one is set in any layer. All four are refused at load outside 0 to 1 000 000 000, and a weight whose price passes the int64 range is held at its largest value rather than converted. |
| `admission_queue_wait_ms` | 300 000 | How long a request waits for a free slot before a 429. The same value is returned as `Retry-After`. |
| `fallback_max_model_len` | 1 000 000 | The context length one request is priced at for a model neither the operator nor governance names one for. It is deliberately generous: an unknown context must not strangle prefill, and a window that opens too wide narrows itself within a round trip while one that opens too narrow burns nonces. |
| `models.<id>.max_model_len` | unset | The operator's pin for one model's context length, used only while governance's latest reply names no usable one for it. |
| `io_aimd_beta_soft` / `io_aimd_beta_hard` / `io_aimd_beta_severe` | 0.85 / 0.70 / 0.50 | What a narrowing multiplies the blamed window by, one factor per rung of the ladder. Each is above 0 and below 1: a factor of one never narrows, and one of zero closes a window nothing could reopen. |
| `io_aimd_beta_cross` | 0.90 | What the window a signal did not blame takes with it, because prefill and decode share one device. One is the operator saying there is no cross-dimension penalty. |
| `host_congestion_slack` | 0.30 | How far above the best latency it has held a host may drift before a healthy answer counts as soft congestion on that dimension instead of growth. |
| `host_cutoff_after_failures` | 3 | Consecutive faults of the kinds that count towards the cut-off before the host stops receiving requests. |
| `host_cutoff_ms` / `host_cutoff_max_ms` | 5 000 / 60 000 | How long a cut-off host stays out, first time and at most. The maximum must not exceed the performance ejection maximum, so ejection stays the dominant authority. |
| `perf_consecutive_fail_threshold` | 5 | Consecutive-failure ejection trigger. |
| `perf_failure_rate_threshold` / `perf_failure_rate_min_volume` | 0.15 / 20 | Rate-based ejection trigger and its volume gate. |
| `perf_ejection_base_seconds` / `perf_ejection_max_seconds` | 30 / 60 | Ejection duration ladder; the maximum is at least the base and at least `host_cutoff_max_ms`. |
| `perf_max_ejection_fraction` / `perf_min_available_hosts` | 0.5 / 4 | Pool-wide ejection cap, and the reason the routing gate cannot empty a model's fleet. |
| `perf_host_staleness_seconds` | 3 600 | When an unseen host is forgotten by the performance tracker and the participant limiter, and when its participant-labelled race series are deleted. |
| `GATEWAY_PERF_EWMA_HALFLIFE_SECONDS` | 600 | Half-life of the decayed success and failure counters. |

Every row above is an admin override, changeable at run time without a redeploy. `max_concurrent_requests`, `max_input_tokens_in_flight`, the four `_tokens_per_10000_weight` rows, `admission_queue_wait_ms` and the `perf_*` rows also take a `GATEWAY_*` environment variable read at boot; `fallback_max_model_len`, `models` and the window, congestion and cut-off rows are reachable through the admin surface alone. Every row but `fallback_max_model_len` can be set per model under `models.<id>`: the participant limiter holds one configuration per model, so a model's windows, congestion ladder and cut-off follow its own values, and the gateway limiter reads its caps, queue depth and admission wait per model.

The default input-token budget of zero means unlimited, which is worth an operator's attention: input in flight is then held only by the weight-derived bound and the hosts' windows, and the body-size cap does not throttle load.

## The wait budget

A shard with no room should not answer 429. That status means the client exceeded a quota, and a client that ran into the shard's own capacity exceeded nothing — it carries no hint of when to return, so a well-behaved client retries immediately and deepens the shortage it just hit. Those refusals answer 503. The gateway's own limiter is the other case and keeps 429, because there the caller did exceed a quota (`api/errors.go`, `statusForError`, and api/README.md, "Errors and statuses"). Both carry `Retry-After`: the wait already spent when that is known, a default otherwise.

`admission_queue_wait_ms` is the budget a request may spend looking for capacity, not a delay. A queued waiter is promoted the instant a slot frees. The budget has to outlast the tail of a slot hold rather than its median: a budget shorter than the slowest holds cannot reach most waiters before it runs out.

`admission_queue_per_slot` follows from the same ratio: depth is set so a burst is held without admitting waiters the budget provably cannot reach. Waiting the whole budget out and being refused anyway costs the client the wait and the shard the connection, so a request that provably cannot reach the front in time is refused on arrival instead. Depth is counted per model against that model's own bounds, because the caps are per model: a heavy model does not shrink a light one's queue. The queue is full when the waiting requests reach the slot count times the request cap, or the waiting input or output tokens reach it times the weight-derived bound of their side.

Two gates can refuse, and they answer different questions. The gateway limiter asks whether there is budget — concurrency, input and output tokens, chain weights. The scheduler asks whether a live host will take it — participant windows, breakers, chain phase. A request can pass the first and stall at the second: one burst answers zero limiter refusals against nine scheduler refusals. The budget bounds the limiter side only; the scheduler refuses immediately rather than waiting.

Escrow membership must reach this layer: without it `EscrowWeight` returns zero for every escrow, escrow selection fails on every request, and the gateway serves nothing while every health check stays green.

## Nonce dispositions

Settlement counts completed inferences per slot. For numeric v7 and later the chain uses the signed `HostStats.Assigned - HostStats.Missed`. Each accepted `MsgStartInference` counts once, including a ghost burn that commits a start. Heartbeats and other service diffs without a start contribute zero. Earlier protocols and named tags such as `dev` use the slot's share of all nonces minus its misses. The gateway ledger's `assigned_nonces` still measures that share for every version.

The ledger records which starts the gateway sent, how their timeouts resolved, and when several attempts served the same client request. These events explain differences between the chain's count and the answers clients received.

| what the ledger folds | where it comes from |
|---|---|
| escrow membership, its latest nonce, and what the chain recorded per slot | a ten-second sweep of the published escrow set: `Snapshot` names the escrows, each session's `SnapshotState` carries the slot group, the latest nonce, and `HostStats` |
| a burned nonce and its reason | `tracedDispatches.GhostBurned`, which carries the nonce and one of twelve reasons (`scheduler/vocabulary.go`) |
| every attempt of one race | `nonceAccountedRaces.RecordRace`: per attempt the nonce, whether it was sent, whether the protocol finished it, and whether the client got its answer |
| a timeout's kind, action and reason | `nonceAccountedRaces.RecordTimeout` |

Three of those are pushed and three are swept. Membership and host stats have no event of their own and change slowly, so reading them on a timer is both simpler and less invasive than a callback on every nonce; a race and a burn are single moments and must be told.

One race outcome aggregates a send, a winner, a loser, an unknowable usage and the finish.

**A nonce names its own slot.** The chain's own convention makes the executor the slot at nonce modulo group size (`accounting/book.go`), so the ledger attributes a nonce arithmetically and needs no protocol-transition channel at all.

**No event is deduplicated.** A race outcome carries a slice of attempts, so it cannot be a comparable struct or a map key, and it does not need to be: a race reports itself once, a burn is recorded once, and swept facts are idempotent by construction because each observation replaces the last. Neither a dedup map nor a comparable event struct is required.

**An unapplied timeout is not a settled one.** Every path out of `user.HandleTimeout` returns an error, including its own success — that error carries "this inference timed out" back to the request. So the error says nothing about whether the vote reached the chain, and `TimeoutResult.Applied` is what the ledger reads instead. The distinction is the whole point: a nonce whose timeout never gathered enough votes still settles as a completed inference for a participant that never answered, and recording it as a posted vote hides exactly that.

**An unfinished nonce is not a verdict, and a received Finish is not a finish.** A nonce is finished in the ledger when the escrow's log holds its Finish: the sweep reads every live record and marks a nonce finished once its record is `Finished`, `Challenged`, `Validated` or `Invalidated`, or when it is sealed away after being read in one of those (`accounting/book.go`, `FinishApplied`). A record can reach a terminal status and be sealed between two sweeps — a validated one seals within twenty nonces — so the sweep also closes every open nonce whose record has left the window: the record the state machine kept at seal time says whether its Finish applied, and the session's own outcome answers when that copy is absent, which is safe for a sealed record because nothing can change it any more (`nonces/sweep.go`, `closeSealed`).

The session's own view — a Finish in the mempool that would apply — never finishes a nonce, so one whose Finish is queued, pinned for an error-miss claim or stuck stays in flight where an operator sees it. The protocol can finish a nonce after the race that gave up on it; the next sweep that reads the record moves it out of flight.

**What the ledger cannot see.** A nonce is invisible to it between commitment and the end of the race that spent it, because a race reports only when it ends. Those nonces fall into `unobserved` alongside genuinely protocol-only ones, so that number is a floor on protocol overhead rather than a measurement of it; a baseline that grows while traffic is steady is the signal worth watching. `pending` is the separate case of a nonce seen unfinished whose timeout has not settled, and `overcounted` — classified beyond what the chain assigned — should never be anything but zero.

The gateway's vocabulary is richer where its facts are. Eleven ghost reasons, not five: `affinity_skip`, `participant_ejected_no_send`, `participant_untrusted`, `participant_state_diverged_no_send`, `participant_absent_from_chain_no_send`, `request_abandoned_before_dispatch`, and `nonce_spent_on_failed_prepare` are first-class rather than an unknown reason, and a host that had no room (`participant_window_full_no_send`) is told apart from one this gateway had already stopped sending to (`participant_cut_off_no_send`), because the two call for opposite answers.
