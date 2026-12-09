# Devshard v6.1: seeded-sampling validation (the tape)

The original concept was proposed by Arip Asadulaev ([@machinestein](https://github.com/machinestein)), Generated Computers. We are very grateful to him for it.

This proposal keeps v6 as the primary devshard version and adds v6.1 as an experimental version that can be used in parallel with v6. The v4 line (v4.1, v4.2) are removed from the approved versions.

[PR #2273](https://github.com/gonka-ai/gonka/pull/2273) merged into `devshard-0.2.x-v6.1.0`. The [v6.1.0 release](https://github.com/gonka-ai/gonka/releases/tag/devshard/v6.1.0) was built from tag `release/devshard/v6.1.0` with protocol version `v6.1` and binary version `v6.1.0`.

## What this proposal does

This proposal does two things to `approved_versions`:

1. **Adds devshard v6.1 beside v6.** v6.1 is v6 with one change: the validator judges an answer by a new check, the tape, instead of the logprob distance. Nothing else moves — no new ML node call, no change on the executor's side, no new port, no new protocol label (v6.1 speaks protocol v6 and runs with the v6 gateway on the wrapping already in place). v6 remains the main line and is not changed. Brokers start sending part of their traffic to v6.1 in parallel with v6. If the tape holds up on mainnet traffic, it would be proposed as the main validation mechanism in a later line.
2. **Removes the v4 line (v4.1, v4.2).** The approved list today is v4.1, v4.2 and v6. v6 has been the active line since the v6 upgrade; keeping v4 children approved means every v6 wrapping must keep serving them over the JSON path and every host keeps an old binary around. Hosts still running a v4 child must move to v6 before the proposal executes; a v4 escrow stops being served when it does.

## Why

The current validation compares the logprobs an executor stored with the validator's own. It measures how far the two sets of numbers are from each other. It does not ask whether the answer's tokens were actually sampled by the served model under the seed of the protocol pins. So several ways to cut corners stay inside the distance threshold:

- sampling under another seed, or without the seed;
- serving another checkpoint — pruned experts, some specific quantizations;
- cutting the answer short (every token the answer keeps is a real token, so the distance sees nothing).

The tape closes these. vLLM samples a seeded request as `argmax(logprob + noise)`, and the noise depends only on the seed and the position of the token. A validator that knows the seed recomputes the noise, replays the answer through its own model and checks, position by position, that the executor's token is the one that wins. An honest executor flips a few percent of positions (hardware and quantization move near ties); anything else flips far more. The last token of the answer is checked separately, so a cut answer fails too.

What the new validation gives the network:

- **New classes of violations are caught.** Wrong seed, wrong weights and truncation, none of which the distance check sees.
- **No dependence on executor logprobs.** The tape needs only the answer's tokens and the validator's own replay. The executor's stored logprobs are not an input to the verdict.
- **Aligned with Decode PoC.** Both ask the same question — was this exact work done by this exact model under these exact parameters — so an over-optimized executor that would pass a distance check is flagged here, the same way it is in PoC.
- **Costs nothing extra.** The replay the old validation already makes is reused; the ML node receives no additional call.

## Measured

### Old validation against the new, on the same answers

Each answer was judged twice: by the logprob distance (old) and by the tape (new, threshold `p0 = 0.08` unless noted). DeepSeek-V4-Flash-0731 on b300.

| what the executor does | answers | old rejects | new rejects |
| --- | --- | --- | --- |
| samples under another seed | 128 | 0 % | 70 % (90) |
| serves the model with half the experts pruned | 160 | 59 % (94) | 81 % (123 of 152 judged) |
| honest, for reference | 308 | 0.6 % (2) | 1.3 % (4 of 306 judged) |

A pruned checkpoint is caught significantly often by the tape. Int4 is on the edge currently, to not force the honest model misses. It would be modified in next updates, near the next model release. 

DeepSeek-V4-Flash-0731, executor and validator on separate engines, run through the real Go validation path (threshold `p0 = 0.08`):

| executor → validator | answers | positions off the winner | flagged |
| --- | --- | --- | --- |
| honest, NVFP4 on one B300 → the same node | 684 | 4.8–5.4 % | 10 (1.5 %) |
| honest, FP8 on 4×H100 → NVFP4 on B300 | 976 | 3.7–4.7 % | 3 (0.3 %) |
| honest, FP8 on 4×H100 → FP8 on 4×H100 | 496 | 2.2–3.0 % | 0 |
| the same B300 sampling under another seed | 128 | 20.2 % | 97 (76 %) |
| REAP-145B (128 of 256 experts) served as the model | 149 | 18.0 % | 122 (82 %) |

The honest requests cover temperatures 0 to 1, top-p, top-k, a frequency penalty, `json_object`, tool calls, stop strings, thinking off, answers up to 8192 tokens and prompts up to 84k tokens. Honest executors on other hardware and other quantization pass at 99.7–100 %. An executor on another seed or another checkpoint is flagged on three answers in four, per answer; over a stream of answers it is flagged with certainty.

MiniMax-M2.7, FP8 on 4×H100, one node as executor and validator: 208 answers, 3.2 % of positions off the winner, none flagged.

Truncation: Qwen3-0.6B, answers cut at 64 tokens — 1077 of 1080 flagged by the end-of-answer rule; 0 of 592 honest answers over fifteen request shapes flagged.

Honest flip rates were measured per model and are built into the binary: DeepSeek-V4-Flash-0731 (FP8 on B300 and 2×H200, NVFP4 on B300), MiniMax-M2.7 (FP8), GLM-5.3-Flash (B300 and 8×H200). Thresholds carry two points of margin for hardware that was not measured.

## What changes for hosts and brokers

**Hosts.** v6.1 runs on the wrapping already in place; no compose edit. The mode is set by `DEVSHARD_TAPE_VALIDATION` in `config.env` (`vote` by default; `shadow` logs the tape beside the old verdict without voting; `off` disables it). Per-model thresholds can be overridden in `DEVSHARD_TAPE_MODELS`. Every validation writes one `tape validation` log line with both verdicts, so a host can compare the two on its own traffic.

Because v6.1 is a separate approved version and not a replacement of v6, the `vote` default inside v6.1 is what makes the parallel run meaningful: an escrow on v6.1 is validated by the tape, an escrow on v6 by the logprob distance, and the two lines are compared on live traffic. A host that wants v6.1 on its node but not its vote sets `shadow`.

**Brokers.** Start routing part of the traffic to v6.1 escrows beside v6. Everything the tape cannot judge — raw logprobs, beam search, a model without a threshold, a replay that fails — falls back to the old verdict, so an escrow on v6.1 is never less protected than one on v6.

**Known limit.** A very short answer gives the tape little to judge: a one-token answer always passes. This is the same for the distance check today.

## Approved versions

| Name | Binary | sha256 |
| --- | --- | --- |
| v6 | https://github.com/gonka-ai/gonka/releases/download/devshard%2Fv6.0.0/devshardd.zip | `531eb433392a56d009c14c63a74070cac410110f4c761437614af1a4360722e2` |
| v6.1 | https://github.com/gonka-ai/gonka/releases/download/devshard%2Fv6.1.0/devshardd.zip | `d1bf9646d4dd2cec696eafd769adbe74de4e1a67da05dd9023a163004efeab4f` |

v4.1 and v4.2 are removed. Since v0.2.16 the approved list is its own store, so the on-chain proposal carries one `MsgPutDevshardApprovedVersion` for v6.1 and one `MsgDeleteDevshardApprovedVersion` each for v4.1 and v4.2; `devshard_escrow_params` is not touched.

## Proposed process

1. Active hosts review this proposal on GitHub. Hosts still on a v4.1 or v4.2 child move to v6.
2. If the on-chain proposal is approved, this PR is merged after the proposal is executed on-chain.
3. Brokers begin parallel use of v6.1. Tape and comparison verdicts are compared on live traffic over the following epochs.
4. A later proposal makes the tape the main mechanism, or adjusts thresholds, based on what mainnet shows.

Technical description: [devshard/docs/proposals/tape-validation.md](https://github.com/gonka-ai/gonka/blob/feat/infval-echo-tape-v6/devshard/docs/proposals/tape-validation.md).

