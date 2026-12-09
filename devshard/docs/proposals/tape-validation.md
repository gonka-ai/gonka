# Seeded-sampling validation (the tape): how it works

Status: implemented in devshard v6.1 (#2273, #2409).

## 1. What it is

The tape checks whether the tokens in an answer are consistent with sampling from the expected model using the seed devshard pins for the request. In v6.1 it casts the validation vote in place of the logprob distance.

It runs on the validator only. It reads the replay the logprob comparison already makes, so the ML node gets no extra call and executors change nothing. In the code it is called the tape.

## 2. The problem with the logprob distance

The logprob comparison measures how far the logprobs an executor stored are from the validator's own. It does not ask whether the tokens of the answer were sampled by the served model under the pinned seed. Some things stay within the distance threshold:

- an answer sampled under another seed, or with no seed;
- an answer of a close quantization, one that moves the logprobs no more than honest noise does;
- an answer cut short — every token it keeps is a real token.

## 3. The idea

vLLM samples a seeded request as (https://huggingface.co/blog/cxdu/fastsampling)

    token = argmax over tokens of (processed logprob + noise)

where *processed logprob* is the log-probability after temperature, top-k, top-p and any grammar, and the noise is a function of the seed, the position and the token only. So a validator that knows the seed recomputes the noise from the seed, the position and the token, using the reference GPU layout (§4.2); a card with another layout samples part of the vocabulary on other noise, and the thresholds carry that difference.

If the executor ran the served model under the pinned seed, then at almost every position the token it returned is the winner of `logprob + noise` by the validator's own logprobs too. If it did not, the winner changes at many positions.

## 4. How it works

### 4.1 Replay

The validator runs the answer through its own model with the answer's tokens forced. This replay already exists: it is what the logprob comparison uses. For every position it returns the processed logprobs of the answer's token and of the five most likely tokens.

### 4.2 Noise

torch draws the exponential noise of a seeded request from a CUDA Philox4x32-10 generator, one launch per sampling step. devshard recomputes these values in Go; the code is checked against torch's own output (`testdata/torch_exponential_100000.json`). The layout is:

- `ceil(vocab/256)` blocks of 256 threads;
- thread `i` writes the four values Philox gives for the counter `(step, 0, i, 0)` under key `(seed_lo, seed_hi)` to elements `i`, `i+stride`, `i+2·stride`, `i+3·stride`, with `stride = 256 · blocks`;
- vLLM samples `argmax p_i / q_i` over the kept tokens, which equals `argmax (logprob_i + noise_i)` with `noise_i = −ln(q_i)`.

In this layout the stride is not shorter than the row, so element `i` is the first value of thread `i`: a token's noise does not depend on the width of the logits. The validator therefore does not compute the noise of the whole vocabulary. It computes it only for the candidates the replay returns at a position: the answer's token and the five most likely ones. torch's last step is a fast-math logarithm, so the Go values differ from torch's in the last bits only.

A GPU that cannot hold every block of the launch at once (an H20 holds 624 of the 782 blocks MiniMax-M2.7 needs) writes the ids past its own stride differently. In a reviewer's measurement honest answers from such a card sit from nothing (English text) to about 1.2 points (Arabic) further off the winner. The thresholds absorb this with the other differences between nodes; the validator keeps the one layout rather than a per-card table.

### 4.3 Flips

For each position: is the answer's token the winner of `logprob + noise` among the candidates the replay returned? If another candidate has a larger sum, the position is a flip.

- A token the validator's sampler masked out (top-k, top-p, grammar) counts as a flip.
- At temperature 0 there is no noise: the token must be the most likely one. vLLM clamps a temperature under 0.01 to 0.01, noise included, and so does the check.

The check also records the largest margin by which a flipped token lost (`max_gap`). It is logged, not judged: the gap is in the units of processed logprobs and grows as 1/T, and between nodes that render a prompt or apply a grammar differently a few positions sit tens of units off while the share of flips stays where it is. Over 224 honest answers of one engine at temperatures 0 to 1, a bound of 7 on the gap fails 70; the share alone fails 5.

### 4.4 Verdict

An honest executor also flips: hardware and quantization shift the logprobs a little, and a near tie goes the other way. The honest count over `n` positions is taken as `Binomial(n, p0)`, and the flip-rate uses the following approximate 99.5 % cutoff:

    flips ≤ p0·n + 2.576·sqrt(n·p0·(1 − p0)) + 0.5

`p0` is the configured flip-rate parameter of the model. It is set above the honest share measured for the model, to leave room for nodes that were not measured:

| model | `p0` | honest share measured |
| --- | --- | --- |
| DeepSeek-V4-Flash-0731 | 0.08 | FP8 on B300 and 2×H200: 3.4–4.1 % (512 answers); NVFP4 on B300: 4.3–6.0 % at temperatures 0 to 1 (1074 answers) |
| MiniMax-M2.7 | 0.08 | FP8: 1.7–4.6 % |
| GLM-5.3-Flash | 0.09 | B300 executors → B300 validator: 2.1–2.3 %; 8×H200 executors on the same image: 7.5–8.3 % |
| testnet Qwen models | 0.02 | one RTX 3090: 0.3–1.2 % |
| Qwen3-8B, Qwen3-4B-Thinking-2507 | 0.05 | not measured; set for the devnet |

At DeepSeek's 0.08 an answer under another seed is 20 % off the winner, and 70–76 % of such answers are flagged in two runs (§8). An answer of a checkpoint with half the experts pruned is 18 % off.

### 4.5 End of the answer

The share of flips cannot see an answer cut short: every token it keeps is on the tape, and the cut is one position. So the token that ends the answer is judged on its own.

Where the answer ends is read from the validator's replay, not from the stored `finish_reason`:

- the engine stops on the answer's own last token (`end=token`); or
- the answer carries no end token and the engine closes it with its own (`end=appended`); or
- the replay runs to the token limit, and there is no end to judge.

In the first two cases the answer fails when the ending token is more than `end_gap_limit = 10` logits behind the winner of its position, or when the validator's sampler masked it out. The gap is multiplied by the temperature, because processed logprobs are logits over the temperature.

Qwen3-0.6B on one RTX 3090, executor and validator on one engine. Of 592 honest answers 515 end on an end token, and it is at most 0.10 behind. Over 648 answers cut at 64 tokens under a sampler with no top-k or top-p it is 9 to 48 behind, three of them under the limit. Under top-k or top-p the sampler does not hold the end token at the cut at all (432 of 432 flagged). The logprob comparison accepted all 1,080 cut answers.

### 4.6 What the tape does not judge

The comparison's verdict stands when the tape cannot judge an answer:

- the chain is on raw logprobs;
- the request does not sample by the seed: beam search, tokens forced by the request itself, a seed that is not a whole non-negative number (the gateway passes none of these);
- the model has no threshold;
- the stored answer carries no tokens;
- there is no replay response: the comparison failed before the replay, or passed on the engine's 4xx;
- the replay is shorter than the answer or returns another token.

## 5. What it catches, what it does not

Catches:

- sampling under another seed, or without the seed;
- another model: other weights, pruning;
- answers cut short.

Does not catch:

- **very short answers** — at a share of 0.08 an answer of one token always passes, and one of ten tokens passes with three flips;
- a 4-bit quantization of DeepSeek, MiniMax or GLM at the shipped shares: 0–5 % of answers in our runs;
- an answer cut at a position where its end token happens to be within the end limit;
- anything in §4.6, which keeps the comparison's verdict.

Speculative decoding on an executor puts its answers off the seed's sampling, so they are flagged though the weights are honest.

Each answer is judged on its own, so the other hosts of a challenge recompute the vote from the answer alone.

## 6. Modes, settings, log

### Modes

`DEVSHARD_TAPE_VALIDATION`:

| value | vote |
| --- | --- |
| `vote` (default) | the tape, in place of the logprob distance |
| `shadow` | the logprob comparison; the tape is only logged |
| `off` | the logprob comparison alone |

In `vote` the tape replaces only the distance verdict. A rejection for usage, `min_tokens`, a stop token or an output check stays final, and an answer the tape cannot judge (§4.6) keeps the comparison's verdict.

### Settings

The threshold table above is built in. An operator sets other models, or other values for the ones in it, in one variable — a JSON object by model name. The join compose files pass it to `versiond`, so it goes in `config.env`:

    DEVSHARD_TAPE_MODELS='{"Qwen/Qwen3-8B":{"flip_rate":0.05},"Qwen/Qwen3-4B-Thinking-2507":{"flip_rate":0.05}}'

| field | value |
| --- | --- |
| `flip_rate` | the share `p0` of the model (§4.4) |
| `end_gap_limit` | the end limit of the model, in logits |

A field left out keeps the built-in value. A model is judged when it has a share, built in or set. A field the check does not know is refused at start.

The chain carries the same two values in a model's record: `Model.tape_flip_rate` and `Model.tape_end_gap_limit`, set by `MsgRegisterModel`. devshard reads them from the epoch's model snapshot, where it reads `validation_threshold`, once an epoch. A read that fails is retried once; if it fails again, a validation in `vote` is deferred and retried, so that the validator does not vote on other values than the chain's. The operator's variable comes first, then the chain, then the built-in table. So a model registered with a share is judged on the same value by every validator that does not set the variable, with no new binary. A validator that sets it votes on its own value.

### Log

Every mode but `off` writes one `tape validation` line per validation: `mode`, `comparison` (the comparison's verdict), `tape` (`pass`, `fail`, `end`, `unjudged`, `error`), `steps`, `count` (flips), `max_gap`, `masked`, the request's `temperature` / `top_p` / `top_k` / `grammar`, `finish`, `replay_past`, `end`, `end_gap`, `voted` (the vote). In `shadow` this line is how a host compares the two verdicts on its own traffic.

## 7. Why it works

For one position of the answer:

- `X`: the token the executor returned.
- `L_i`: the logprob of token `i` on the executor's side.
- `Y_i`: the logprob of token `i` on the validator's side.
- `G_i`: the noise of token `i`. It is computed from the seed.
- `δ_i = L_i − Y_i`, the difference between the two logprobs of token `i`; hence `L_i = Y_i + δ_i`.  (\*)

**Step 1. The executor samples.** `X = argmax_i (L_i + G_i)`. This is how vLLM samples a seeded request ([reference](https://huggingface.co/blog/cxdu/fastsampling)).

**Step 2. The validator computes.** `S_i = Y_i + G_i`, logprob plus noise for token `i`; `A = argmax_i S_i`, the token the validator would choose. The position is a flip if `X ≠ A`. `M = S_A − S_X` is how far `X` is behind `A` on the validator's side.

**Step 3. What a flip implies.** Suppose the executor returned `X` and not `A`. On the executor's side, by (\*), `L_i + G_i = S_i + δ_i`. By Step 1 the sum for `X` is not lower than for any other token, `A` included:

    S_X + δ_X ≥ S_A + δ_A        (**)

Hence

    δ_X − δ_A ≥ S_A − S_X = M

**Step 4. The honest executor.** An honest executor's logprobs are almost the same as the validator's; the difference comes from GPU nondeterminism, hardware and quantization. So take a bound `ε` such that for any tokens `i`, `j`: `|δ_i − δ_j| ≤ ε`. In processed logprobs this bound grows as 1/T, because the logits are divided by the temperature. With Step 3:

    M ≤ δ_X − δ_A ≤ ε

An honest executor can flip only where `M ≤ ε` — where two candidates are within `ε` of each other. On ordinary requests such positions are a few percent of an answer: that is the honest share `p0`. Another seed, another model or a cut change the winner at positions that are not near ties, and far more often.

If the executor's noise `G′_i` differs from the validator's `G_i` in the last bits (torch's fast-math logarithm, §4.2), the same argument gives `M ≤ ε + D`, where `D` bounds `|(G′_X − G_X) − (G′_A − G_A)|`. For the ids a smaller card draws on other noise the bound does not hold; their effect on the share is measured in §4.2.

`ε` would be the border between honest and dishonest flips. The check does not use it yet: it counts the flips, and applies a bound on the margin only at the end of the answer (§9).

**Proof of (\*\*).**

    L_X + G_X ≥ L_A + G_A            token X was chosen
    Y_X + δ_X + G_X ≥ Y_A + δ_A + G_A   since L = Y + δ, by (*)
    S_X + δ_X ≥ S_A + δ_A            since S_i = Y_i + G_i

## 8. Measurements

### Old validation against the new, on the same answers

Each answer was judged twice: by the logprob distance (old, threshold 0.900) and by the tape (new, threshold `p0 = 0.08`). DeepSeek-V4-Flash-0731; validator on NVFP4, one B300; executor on the same node, the pruned checkpoint is REAP-145B in FP8.

| what the executor does | answers | old rejects | new rejects |
| --- | --- | --- | --- |
| samples under another seed | 128 | 0 % | 70 % (90) |
| serves the model with half the experts pruned | 160 | 59 % (94) | 81 % (123 of 152 judged) |
| honest, for reference | 308 | 0.6 % (2) | 1.3 % (4 of 306 judged) |

Another seed is invisible to the distance check and is caught by the tape on seven answers in ten. A pruned checkpoint is caught by both, by the tape more often. The honest rejection rate is about one in a hundred for both.

### Tape alone, per setup

DeepSeek-V4-Flash-0731 on live engines through the Go path (executor: `ModifyRequestBody`, the engine, `ExecutorResponseProcessor`; validator: `ExecuteValidationWithPolicy`, then `TapeOfReplay`), threshold 0.08. A separate run from the table above, on other answers:

| executor → validator | answers | off the winner | flagged |
| --- | --- | --- | --- |
| honest, NVFP4 on one B300 → the same node | 684 | 4.8–5.4 % | 10 (1.5 %) |
| honest, FP8 on 4×H100 → NVFP4 on B300 | 976 | 3.7–4.7 % | 3 (0.3 %) |
| honest, FP8 on 4×H100 → FP8 on 4×H100 | 496 | 2.2–3.0 % | 0 |
| the same B300 sampling under another seed | 128 | 20.2 % | 97 (76 %) |
| REAP-145B (128 of 256 experts) served as the model | 149 | 18.0 % | 122 (82 %) |

The honest requests cover temperatures 0 to 1, top-p, top-k, a frequency penalty, `json_object`, tool calls, stop strings, thinking off, answers up to 8192 tokens and prompts up to 84k tokens.

## 9. Known gaps and next steps

The first two were raised in review of #2273 and left out of it on purpose: each moves the honest share of every model, so they come together with a new measurement of all thresholds.

- **Tolerance on the flip margin.** At a temperature near 0 the share off the winner follows the share of positions whose two best candidates are within a fraction of a logit; a prompt built to guess at every position (random digits, hex, a UUID) does not pass — in a reviewer's measurement on a Qwen2.5-0.5B proxy such honest answers were 8–19 % off the winner at T = 0–0.05, against under 2 % on normal text. The logprob comparison has the same exposure on the same processed logprobs. Counting a position only when the winner beats the answer's token by more than `tol/T` cures it, but also hides another seed at low temperature, so `flip_rate` has to be recalibrated with it.
- **Limit on flips far behind the winner.** The proof bounds an honest flip by its margin (`M ≤ ε + D`), but the verdict is the count alone: at 0.08 a 300-position answer with 15 honest flips can carry about 20 more positions tens of logits behind. `max_gap` is logged so that shadow logs can set an allowance; a count of flips past a logit limit, scaled as the end gap is, is the natural next signal.

Other open points:

- **Card layout of the noise.** The validator keeps the full launch's layout. A card with fewer resident blocks (H20 for MiniMax-M2.7: 624 of 782) samples about 20 % of the vocabulary on other noise; in a reviewer's measurement the honest share of such hosts moves from 6.2–6.8 % to up to 8.0 % (Arabic text), which is equal to `p0` and so still inside the bound. Deriving the stride from the resident block count would fix it on the validator, but makes the stride a table of cards that every validator has to ship, and the validator cannot know which card answered — so the layout stays one and the difference is carried by the calibration. The clean fix is card-independent noise in the executor's sampler, outside this check.
- **GLM-5.3-Flash on 8×H200**: see the table in §4.4; unexplained, about 10 % of their answers are flagged.
- **The end limit** (10 logits) was set on Qwen3-0.6B only. An answer whose stream stopped without a finish reason is judged as one that carries no end token, and fails.
- **Replay under concurrent load.** The fork's enforced replay could lose its place in the answer under load; fixed in the fork (gonka-ai/vllm#132, "index the enforced token by the request's output position"). Without it the replay returns other tokens and the tape abstains.
- **Thresholds on chain.** devshard reads the shares from the model's record (#2409); the chain side that carries them is in review (#2408).
- **Accumulation.** Each answer is judged on its own; accumulation over a participant's answers is left to the chain's statistics of validated and invalidated inferences.
