# Seeded-sampling validation (the tape)

Status: implemented behind `DEVSHARD_TAPE_VALIDATION`. PR: gonka#2273.

## Problem

The logprob comparison measures how far the logprobs an executor stored are from the validator's. It does not ask whether the tokens of the answer were sampled by the served model under the seed devshard pins. An answer sampled under another seed or without the seed, by another checkpoint, or with speculative decoding can stay within the distance threshold. An answer cut short keeps every token it has.

## Idea

vLLM samples a seeded request as

    token = argmax over tokens of (processed logprob + noise)

The noise is a function of the seed, the position and the token. So a validator that knows the seed recomputes it. If the executor ran the served model under the pinned seed, its token is the winner of that sum at almost every position, by the validator's own logprobs as well.

The check runs on the validator only. It reads the replay the logprob comparison already makes, so the ML node gets no extra call and executors change nothing.

## Design

### Noise (`common/validation/philox.go`)

torch draws the exponential noise of a request with its own seed from a CUDA Philox4x32-10 generator, one launch per sampling step:

- `ceil(vocab/256)` blocks of 256 threads;
- thread `i` writes the four values of the block `(step, 0, i, 0)` under the key `(seed_lo, seed_hi)` to elements `i`, `i+stride`, `i+2*stride`, `i+3*stride`, with `stride = 256 * blocks`;
- vLLM samples `argmax p_i / q_i` over the kept tokens, which is `argmax (logprob_i + noise_i)` with `noise_i = -ln(q_i)`.

The stride is not shorter than the row, so element `i` is the first value of thread `i`: the noise of a token does not depend on the width of the logits.

`TorchExponential` and `TapeNoise` recompute these values in Go. They are checked against torch's own (`testdata/torch_exponential_100000.json`). torch's last step is a fast-math logarithm, so the values differ from its own in the last bits.

This is the layout of a GPU that holds all blocks of the launch at once. A card with fewer resident blocks writes the ids past its own stride from other words: an H20 holds 624 of the 782 blocks MiniMax-M2.7 needs. Honest answers of such a card are up to about a percent of positions further off the winner. The thresholds carry that with the other differences between nodes. The validator keeps the one layout: a table of cards would have to be updated on every validator for each new card.

### Score (`ScoreTape`)

For every position the replay returns the processed logprobs of the answer's token and of the five most likely tokens. A position is off the winner (a flip) when another candidate has a larger `logprob + noise`.

- A token the validator's sampler masked out counts as a flip.
- A request at temperature 0 has no noise: its token must be the most likely one. vLLM samples a temperature under 0.01 at 0.01, noise included.

`TapeSignals` also carries the largest gap of the flips. It is logged and not judged. The gap is in the units of the processed logprobs, so it grows as `1/T`: an honest answer at temperature 0.1 has a median largest gap of 12.7 and up to 48, against 1.3 and 4.5 at temperature 1. Between nodes that render a prompt or apply a grammar differently a few positions sit tens of units off while the share stays where it is. Over 1010 DeepSeek answers the logprob comparison passed, a bound of 7 on the gap failed 34 %; the share alone fails 2.9 %.

### Verdict (`TapeThresholds.Pass`)

An honest executor also flips: hardware and quantization shift the logprobs a little, and a near tie goes the other way. The honest count over `n` positions is taken as `Binomial(n, p0)`, and an answer passes within its 99.5 % bound:

    flips <= p0·n + 2.576·sqrt(n·p0·(1 − p0)) + 0.5

`p0` is the honest share of the model with two points added for nodes that were not measured.

| model | `p0` | honest share measured |
|---|---|---|
| DeepSeek-V4-Flash-0731 | 0.08 | FP8 on B300 and 2×H200: 3.4–4.1 % (512 answers); NVFP4 on B300: 4.3–6.0 % at temperatures 0 to 1 (1074 answers) |
| MiniMax-M2.7 | 0.08 | FP8: 1.7–4.6 % |
| GLM-5.3-Flash | 0.09 | B300 executors for a B300 validator: 2.1–2.3 %; 8×H200 executors on the same image: 7.5–8.3 % |
| testnet Qwen models | 0.02 | one RTX 3090: 0.3–1.2 % |
| Qwen3-8B, Qwen3-4B-Thinking-2507 | 0.05 | not measured; set for the devnet |

At DeepSeek's 0.08 an answer under another seed is 20 % off the winner and three answers in four are flagged. An answer of a checkpoint with half the experts pruned is 18 % off the winner.

### End of the answer

The share cannot see an answer cut short: every token it keeps is on the tape, and the cut is one position. So the token that ends the answer is judged on its own.

Where the answer ends is read from the validator's replay, not from the stored `finish_reason`:

- the engine stops on the answer's own last token (`end=token`);
- or the answer carries no end token and the engine closes it with its own (`end=appended`);
- or the replay runs to the token limit, and there is no end to judge.

In the first two cases the answer fails when the ending token is more than `endGapLimit` = 10 logits behind the winner of its position, or when the validator's sampler masked it out. The gap is multiplied by the temperature, because processed logprobs are logits over the temperature.

Qwen3-0.6B on one RTX 3090, executor and validator one engine: over 515 honest answers the end token is at most 0.10 behind. Over 648 answers cut at 64 tokens under a sampler with no top_k or top_p it is 9 to 48 behind, three of them under the limit. Under a top_k or top_p the sampler does not hold the end token at the cut at all (432 answers of 432).

### What the tape does not judge

The comparison's verdict stands (`ErrTapeUnjudged`) for:

- raw logprobs, beam search, tokens forced by the request itself;
- a model without a threshold;
- no replay response: the comparison failed before the replay, or passed on the engine's 4xx;
- a replay shorter than the answer, or one that returns another token.

### Modes

`DEVSHARD_TAPE_VALIDATION`:

| value | vote |
|---|---|
| `vote` (default) | the tape, in place of the logprob distance |
| `shadow` | the logprob comparison; the tape is only logged |
| `off` | the logprob comparison alone |

In `vote` the tape replaces only the distance verdict (`SimilarityValidationResult`). A rejection for usage, `min_tokens`, a stop token or an output check stays final, whatever the tape says.

### Settings

The table above is built in. An operator sets other models, or other values for the ones in it, in one variable: a JSON object by model name. The join compose files pass it to `versiond`, so it is set in `config.env`.

    DEVSHARD_TAPE_MODELS='{"Qwen/Qwen3-8B":{"flip_rate":0.05},"Qwen/Qwen3-4B-Thinking-2507":{"flip_rate":0.05}}'

| field | value |
|---|---|
| `flip_rate` | the honest share `p0` of the model |
| `end_gap_limit` | the end limit of the model in logits |

A field left out keeps the built-in value. A model is judged when it has a share, built in or set. A field the check does not know is refused at start.

The chain carries the same two values in a model's record: `Model.tape_flip_rate` and `Model.tape_end_gap_limit`, set by `MsgRegisterModel`. devshard reads them from the epoch's model snapshot, where it reads `validation_threshold`, once an epoch. A read that fails is retried once; if it fails again, a validation in `vote` is deferred and retried, so that the validator does not vote on other values than the chain's. The operator's variable comes first, then the chain, then the built-in table. So a model registered with a share is judged on the same value by every validator that does not set the variable, with no new binary. A validator that sets it votes on its own value.

### Log

Every mode but `off` writes one `tape validation` line per validation: `mode`, `comparison` (the comparison's verdict), `tape` (`pass`, `fail`, `end`, `unjudged`, `error`), `steps`, `count`, `max_gap`, the request's `temperature` / `top_p` / `top_k` / `grammar`, `finish`, `replay_past`, `end`, `end_gap`, `voted` (the vote).

## Why it works

For one position of the answer:

- `X`: the token the executor returned.
- `L_i`: the logprob of token `i` on the executor's side.
- `Y_i`: the logprob of token `i` on the validator's side.
- `G_i`: the noise of token `i`, the same on both sides because it comes from the seed.
- `δ_i = L_i − Y_i`, so `L_i = Y_i + δ_i`.

The executor samples `X = argmax_i (L_i + G_i)`. The validator computes `S_i = Y_i + G_i` and `A = argmax_i S_i`; the position is a flip if `X ≠ A`, by the margin `M = S_A − S_X`.

Since `X` has the largest sum on the executor's side, `L_X + G_X ≥ L_A + G_A`, which is `S_X + δ_X ≥ S_A + δ_A`. Hence

    M ≤ δ_X − δ_A

For an honest executor the logprobs differ from the validator's only by hardware and quantization: `|δ_i − δ_j| ≤ ε`. So an honest flip has `M ≤ ε`: it happens only where two candidates are within ε of each other. Such positions are a few percent of an answer, which is the honest share `p0`. Another seed, another model or a cut change the winner at positions that are not near ties, and far more often.

The check counts the flips. It applies the bound on the margin directly only to the end of the answer.

## Measurements

DeepSeek-V4-Flash-0731 on live engines through the Go path (executor: `ModifyRequestBody`, the engine, `ExecutorResponseProcessor`; validator: `ExecuteValidationWithPolicy`, then `TapeOfReplay`), threshold 0.08:

| executor → validator | answers | off the winner | flagged |
|---|---|---|---|
| honest, NVFP4 on one B300 → the same node | 684 | 4.8–5.4 % | 10 (1.5 %) |
| honest, FP8 on 4×H100 → NVFP4 on B300 | 976 | 3.7–4.7 % | 3 (0.3 %) |
| honest, FP8 on 4×H100 → FP8 on 4×H100 | 496 | 2.2–3.0 % | 0 |
| the same B300 sampling under another seed | 128 | 20.2 % | 97 (76 %) |
| REAP-145B (128 of 256 experts) served as the model | 149 | 18.0 % | 122 (82 %) |

## Limits

- A short answer gives the share little to judge: at a share of 0.08 an answer of one token always passes, and one of ten tokens passes with three flips.
- An answer cut where its end token is within the limit passes.
- When the replay does not return the answer's tokens, the check does not judge the answer.
- Each answer is judged on its own, so that the other hosts of a challenge recompute the vote from the answer.
- Speculative decoding on an executor puts its answers off the seed's sampling and is flagged as such.
