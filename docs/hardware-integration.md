# Integrating a new accelerator

This document describes how support for a new class of accelerator is brought to release: from a bare
server to a host that serves a release model, mines PoC and is validated by hosts on other hardware. It is
written from the integration of Intel Gaudi 2 with
[`deepseek-ai/DeepSeek-V4-Flash-0731`](https://huggingface.co/deepseek-ai/DeepSeek-V4-Flash-0731), which is
used as the worked example throughout. The stages, their order and their exit criteria apply to any device
that PyTorch can address.

The description of the PoC schemes themselves is in [`gonka_poc.md`](gonka_poc.md) and, for the decode
scheme, in `docs/gonka_poc_decode.md` on `upgrade-v0.2.17`. Integration of the PoC into another inference
engine is covered by
[`notes/poc-decode-integration.md`](https://github.com/gonka-ai/vllm/blob/docs/poc-decode-integration-notes/notes/poc-decode-integration.md)
in the vLLM fork. This document is about another device under the same engine.

## What "supported" means

A device is supported when all of the following hold for at least one release model:

1. The Gonka vLLM fork serves the model on the device and returns the reference answer on reference prompts.
2. PoC artifacts computed on the device, in both the prefill and the decode scheme, pass the statistical
   test against artifacts computed on CUDA, and the other way round. The references are the golden files
   under `mlnode/packages/benchmarks/scripts/poc_validation/artifacts/` and the thresholds are the chain's.
3. Inference computed on the device passes inference validation by a CUDA validator, and the other way
   round.
4. Throughput is measured: nonces per minute in both schemes and tokens per second under serving load.
   These numbers feed the model coefficients (`proposals/multi-model-poc/dynamic-coeff-init.md`).
5. An MLNode image and a node config for the device exist, and `skills/mlnode-validate` passes on them.

Items 2 and 3 are consensus requirements: the chain has one threshold per model, not per device. A device
whose honest artifacts sit close to a threshold needs work on the device side, not a second threshold.

## Branches

All work lives on branches of the Gonka repositories. Nothing below is merged; there are no open pull
requests for these branches.

| Repository | Branch | Head | Contents |
|---|---|---|---|
| `gonka-ai/vllm` | `release/v0.30-decode-int` | `6ce0d6bf85` | Release line the work is based on (vLLM 0.30 with decode PoC). |
| `gonka-ai/vllm` | `feat/gaudi2` | `0c991914e0` | Stock model runner on the device: `HPUTorchWorker`, attention in plain torch (`torch_paged_attn`), tensor parallelism over the device's own backend, batch buckets for a compiled forward. Device support without a model. |
| `gonka-ai/vllm` | `feat/gaudi2-deepseek` | `0e4cdf7ee0` | The release model on the device: `vllm/models/deepseek_v4/hpu/`, static graphs, the device's MoE kernel, KV cache layout, and the speed work of stage 6. Contains `feat/gaudi2` up to `62e153d380`. This is the branch to run. |
| `gonka-ai/vllm` | `feat/gaudi2-deepseek-async` | `7a21d1d118` | Async scheduling on the device. Works, not adopted: a decode step is 8 % shorter, a PoC round is longer (see stage 6). |
| `gonka-ai/vllm` | `docs/poc-decode-integration-notes` | `7b6b3a32f0` | The PoC integration notes referred to above. |
| `gonka-ai/gonka-vllm-plugins` | `decode/vlm030` | `0b2bb11` | Release line of the PoC plugin (`gonka-poc` 0.2.2). |
| `gonka-ai/gonka-vllm-plugins` | `feat/gaudi2` | `86107fd` | Seeded derivations on a device without exact integers: `host_random.py`, `int32_random.py`. |
| `gonka-ai/gonka-vllm-plugins` | `feat/gaudi2-deepseek` | `88b8594` | On top of `feat/gaudi2`: a block range per KV cache group, seeded routes of all layers in one pass, prefill inputs derived on the device. This is the branch to run. |
| `gonka-ai/gonka` | `docs/hardware-integration` | this PR | This document. |

The device branches fork from the release lines at `92aa868134` (vLLM) and `gonka-poc` 0.2.1 (plugin). Both
lines have moved since; stage 10 starts with a rebase.

Naming used here and recommended for the next device: `feat/<device>` for what does not depend on a model,
`feat/<device>-<model>` for the model port, the same names in the fork and in the plugin.

## Status of the worked example

Intel Gaudi 2 (HL-225, 96 GB, 8 cards per server), Intel Gaudi software 1.24.2, DeepSeek-V4-Flash-0731 FP8
at tensor parallelism 4, so one server runs two independent instances.

| Stage | Status |
|---|---|
| 1. Host | Done. |
| 2. Engine with a small model | Done: Qwen3-0.6B through the stock runner, greedy output at tensor parallelism 2 equal to 1. |
| 3. PoC arithmetic on the device | Done: both schemes cross-validated against a CUDA card in both directions. |
| 4. Release model | Done: the reference prompt returns the reference tokens, 17 of 17. |
| 5. PoC on the release model | Done: both golden references pass (numbers below). |
| 6. Speed | Done for PoC: prefill 229–231 and decode 225–228 nonces per minute per 4 cards. |
| 7. Inference validation | Not started. The seeded sampler has to reproduce CUDA's noise on the device. |
| 8. Serving benchmarks | Measured before stage 6 only: 207.7 output tokens per second per card at 512 concurrent requests, 24.7–34.8 on an agent-shaped load. |
| 9. MLNode image and node config | Not started. |
| 10. Release | Not started. |

Golden references on the build of stage 6, 200 nonces each, the references' own parameters:

| Scheme | Reference | Result |
|---|---|---|
| Prefill, `seq_len` 1024 | `deepseek-ai-deepseek-v4-flash-0731.json`, `dist_threshold` 0.41, `p_mismatch` 0.10 | 2 of 200 over the threshold, p-value 1.0, no fraud. |
| Decode, 256 + 256 steps | `deepseek-ai-deepseek-v4-flash-0731-decode.json` (on `upgrade-v0.2.17`), threshold 0.05 | 0 of 200 over. 6.8–7.0 % of the steps differ; largest margin per nonce: median 0.013, maximum 0.038–0.046. At the chain's tolerance of 0.027: 5 of 200 over; the test reports fraud from 31. |

## Workflow

Each stage ends with a check that does not depend on the next one. Do not start a stage before the previous
check passes: every later failure is otherwise ambiguous between the device, the engine, the model port and
the PoC.

### Stage 0. Fix the frame

- Take the current release lines, not the newest branches: the vLLM fork line that the shipped MLNode image
  is built from, and the plugin line pinned by that image. Create `feat/<device>` in each repository.
- Reserve a CUDA node with the same lines as the reference side. Every cross-check below is run against it.
- Pick a small model that has a golden reference (`qwen-qwen3-0.6b.json`) and the release model.
- Record device, driver, vendor software and PyTorch versions; they go into the release evidence.

### Stage 1. Host

- Install the vendor driver, container runtime and the vendor's PyTorch container. Use the vendor's
  supported path first; check the vendor's current download locations rather than a cached recipe (for
  Gaudi the installer and packages moved to `repositories.intel.com/gaudisw`, images to Docker Hub).
- Download model weights on the node itself and verify every file by sha256 against the Hugging Face
  listing. A partially written shard loads and produces plausible garbage.
- Run the vendor's own serving stack on the small model once. It gives the floor of the platform and tells
  later whether a slow step is ours.

Check: the vendor stack answers a chat request on the small model.

### Stage 2. The engine on the device, small model

Use the stock runner of the fork, not the vendor's runner. The PoC plugin, the seeded sampler and inference
validation hook into the stock runner; a vendor runner would need each of them ported again.

- A worker class that sets the device and replaces what the device does not have: on Gaudi this is
  `vllm/v1/worker/hpu_torch_worker.py`, a subclass of the stock worker and runner in the way the CPU pair
  is. No CUDA graphs, no Triton kernels, no CUDA streams or events.
- An attention backend in plain torch over the engine's paged KV cache (`torch_paged_attn.py`), with all
  index building on the device and no read back to the host inside a step.
- Tensor parallelism over the device's communication backend.
- If the device compiles graphs only for static shapes, pad a step to a few sizes.

Check: the stock runner answers chat requests on the device, and greedy output at tensor parallelism 2
equals that at 1. Compare a few greedy answers with the CUDA node's as well.

### Stage 3. PoC arithmetic on the device

The PoC derives inputs, reflections, expert routes and coordinate picks from seeds with integer hashing and
relies on a few behaviours of CUDA. Audit the device before running any PoC:

| What to probe | Why it matters | Found on Gaudi 2 |
|---|---|---|
| Integer width and overflow | Seeds are murmur3 hashes in int64 lanes holding uint32 values. | int64 is computed in 32 bits, signed, and addition saturates: every hash differs. |
| Order of `torch.topk(sorted=False)` | The coordinate picks read that order; the network's order is CUDA's: the k − 1 best by ascending index, then the k-th. | Different order. |
| Device random generator | The sampler's noise in inference validation is CUDA's Philox stream. | Different stream. |
| Rounding of casts and of compiled arithmetic | FP8 and FP4 images of activations must match the reference. | The cast to FP8 rounds a tie away from zero; two graphs of the same formula can differ in the last bit. |
| Missing operations and dtypes | They surface as errors far from the call. | No bool `index_fill_`, no int64 `gather`, no uint64 tensors. |
| Shapes the compiler accepts | Decides between dynamic graphs and padding. | Static shapes only. |

Fix what the audit finds in the plugin, as separate modules that leave the reference code untouched and
check themselves at start. On Gaudi: `host_random.py` runs the reference derivations on the CPU and returns
picks in CUDA order; `int32_random.py` computes the per-step derivations on the device in 32-bit arithmetic
and is installed only after it reproduces the reference (`int32_agrees`, `normal_agrees`).

Check: on the small model, the device validates 32 nonces mined on CUDA and CUDA validates 32 nonces mined
on the device, in both schemes, with no nonce over the threshold.

### Stage 4. The release model

- Start from the model's reference math in plain torch and verify it on the CPU against the reference
  implementation, quantizers element for element.
- Replace the heavy parts with what the device offers natively. On Gaudi the routed experts stay packed as
  in the checkpoint and run in the device's MoE kernel; the rest of a step runs as compiled static graphs.
- Lay out the KV cache through the engine's block manager so that prefix caching keeps working.
- Verify in a ladder, each rung against the previous one: every operation on the device against the CPU;
  every compiled graph against the function it was compiled from over changing shapes; the engine against
  the reference on prompts; repeated and prefix-sharing prompts for the cache.

Check: the reference prompt returns the reference tokens through the engine at the release tensor
parallelism.

### Stage 5. PoC on the release model

Before an MLNode image exists, send the golden reference straight to the PoC route of the vLLM server
(`POST /api/v1/pow/generate` with `validation.artifacts` and the reference's `stat_test`); it is the same
request `validate.py` makes through MLNode. Run 200 nonces of each scheme. For the decode scheme also count
the nonces over the chain's tolerance for the model, not only over the reference's.

Check: both references pass. Keep the full responses; stage 6 compares against them after every change.

### Stage 6. Speed

Measure before changing anything. Three measurements were enough on Gaudi:

- Time of every step by the number of rows in it. A decode round is a prefill phase followed by decode
  steps, and their costs are unrelated; a mean over all steps hides both.
- The share of each part of a step, by switching parts off on a warm instance according to a plan counted
  in forwards, so that every tensor-parallel rank switches at the same forward. The outputs of such a step
  are garbage; only the step time is read.
- Every compiled graph alone on one device at the real sizes, to compare rewrites.

Then take the levers in order of size and re-run stage 5 after each one:

| Lever | Effect on Gaudi 2, nonces per minute per 4 cards |
|---|---|
| Decode batch up to the KV cache limit (256 → 1024 rows; the limit is 1024) | 87 → 173 |
| Bit-exact rewrites of the slow graphs (FP8/FP4 rounding of activations, RoPE) | 173 → 198; prefill 150 → 190 |
| Derivations that ran on the host moved to the device (prefill inputs) | prefill 190 → 229 |
| Larger prefill chunk (`--max-num-batched-tokens` 4096 → 16384) | 198 → 225–228 |

What the measurements showed on this device and may show on another: half of a decode step is the vendor's
MoE kernel, whose time depends on the number of experts touched and not on the number of rows, so the batch
is the main lever and the KV cache sets its limit; two instances on one server do not slow each other; the
first round after a start is about 40 % slower because graphs compile on first use, so rates are read from
the third round.

Async scheduling was implemented for the device (`feat/gaudi2-deepseek-async`) and is not adopted: a decode
step of 1024 rows takes 640 ms instead of 696, but a round takes 292 s instead of 269 because the prefill
phase is admitted in smaller portions.

Check: stage 5 passes on the final build, and the rates are recorded with the settings that produced them.

### Stage 7. Inference validation

- Replay: requests served on the device are replayed with enforced tokens on a CUDA validator and the other
  way round, with `mlnode/packages/benchmarks/scripts/inference_validation/`. The similarity must clear the
  model's `validation_threshold` with the margin the CUDA-to-CUDA pairs have.
- Sampler: validation of the sampling seed recomputes CUDA's noise. On a device with another generator the
  sampler has to compute that stream explicitly.
- Run the same matrix with reasoning on and off, tool calls, and streamed and non-streamed responses.

Check: every directed pair between the device and each CUDA family passes.

### Stage 8. Serving benchmarks

Measure output tokens per second at several concurrencies, time to first token, and an agent-shaped load
with long shared prefixes. Record KV cache occupancy; on Gaudi a decoding request with a context of a few
hundred tokens holds about 35 MB, which bounds concurrency before compute does.

### Stage 9. MLNode image and node config

- An MLNode image on the vendor's base image with the fork and the plugin at pinned commits, built the way
  `mlnode/Makefile` builds the CUDA images, and tagged as a variant of the same MLNode release.
- `deploy/join/node-config-<model>-<device>.json` with the settings of stage 6.
- Driver and vendor software versions, cold start time and the cold start allowance.
- `skills/mlnode-validate` on the image: deployment, throughput and the golden reference through MLNode.
- Lifecycle on the image: inference, PoC, stop, inference, twice; PoC under chat load; restart.

### Stage 10. Release

1. Rebase the device branches onto the current release lines and repeat stages 5 and 7.
2. Pull requests into the release lines of the fork and of the plugin, the device-independent branch first.
3. A pull request to this repository with the node config, the image digests and the evidence, in the form
   of [`release-candidate-gpu-profile.md`](release-candidate-gpu-profile.md).
4. Report nonces per minute per 8 devices next to the classes of
   `proposals/multi-model-poc/dynamic-coeff-init.md`. Whether the class enters the coefficient bounds is a
   governance decision; a device does not get thresholds of its own.
5. Rehearse a full epoch with mixed old and new hosts on a test network before hosts are told the device is
   supported.

## Commands of the worked example

The server of stages 5 and 6 on four Gaudi 2 cards:

```text
VLLM_SKIP_WARMUP=true GONKA_POC_FUSED=0 OMP_NUM_THREADS=8 PT_HPU_ENABLE_EAGER_CACHE=true \
python -m vllm.entrypoints.openai.api_server \
  --model <path to DeepSeek-V4-Flash-0731> --served-model-name deepseek \
  --worker-cls vllm.v1.worker.hpu_torch_worker.HPUTorchWorker --enforce-eager --no-async-scheduling \
  --tensor-parallel-size 4 --gpu-memory-utilization 0.9 --block-size 256 --max-model-len 16384 \
  --max-num-seqs 1024 --max-num-batched-tokens 16384 \
  --worker-extension-cls gonka_poc.worker.PoCWorkerExtension --scheduling-policy priority
```

The vLLM fork is installed from `feat/gaudi2-deepseek` and `gonka-poc` from the plugin branch of the same
name, inside Intel's PyTorch container for Gaudi software 1.24.2 with the `vllm-gaudi` platform plugin
0.30.0; only its platform registration is used, not its runner.

Mining, `n` nonces in one request:

```text
POST /api/v1/pow/generate
{"block_hash": "...", "block_height": 1, "public_key": "...", "node_id": 0, "node_count": 1,
 "nonces": [0, ..., n-1], "batch_size": n, "wait": true,
 "params": {"model": "deepseek", "seq_len": 1024, "scheme": "prefill"}}
```

For the decode scheme `params` is
`{"model": "deepseek", "seq_len": 256, "scheme": "decode", "decode": true, "max_tokens": 256}`.

Validation of a golden reference adds `"validation": {"artifacts": [...]}` with the reference's artifacts
and `"stat_test"` with its parameters; the response carries `n_mismatch`, `p_value`, `fraud_detected` and
the per-nonce distances or margins.
