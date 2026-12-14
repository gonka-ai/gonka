# Integrating a new accelerator

This guide is for the owner or vendor of an accelerator that Gonka hosts do not run on yet. It says what
has to exist before a host with that hardware can join the network, in which order to build it, and how to
check each step. It was written from the integration of Intel Gaudi 2, which is the worked example in
[Appendix A](#appendix-a-worked-example-intel-gaudi-2).

## Background

Gonka is a network of hosts that serve LLM inference. Three facts about it shape the integration:

- **A host runs MLNode.** MLNode is a service around the Gonka fork of vLLM
  ([`gonka-ai/vllm`](https://github.com/gonka-ai/vllm)) with the PoC plugin `gonka-poc`
  ([`gonka-ai/gonka-vllm-plugins`](https://github.com/gonka-ai/gonka-vllm-plugins)). The models a host may
  serve, their pinned weights and their startup arguments are fixed on the chain.
- **Hosts prove their compute with the model itself.** Once per epoch every host runs Proof of Compute
  (PoC). In the decode scheme one unit of work, a *nonce*, is 256 synthetic prompt tokens followed by 256
  decode steps through the served model; after every step the hidden state is snapped to one of 16 points,
  and the sequence of points is the artifact. Other hosts recompute a sample of 200 nonces. A nonce is a
  *mismatch* when the validator disagrees with a claimed point by more than the model's tolerance τ, and a
  binomial test over the sample decides whether the host is honest. A host's weight in the network grows
  with the number of valid nonces it computes in the PoC window. The scheme is described in
  `docs/gonka_poc_decode.md` on the `upgrade-v0.2.17` branch.
- **Served inference is spot-checked.** Another host replays a response through its own model with the
  response's tokens enforced. Since devshard v6.1 the vote is cast by the seeded-sampling check, "the
  tape": devshard pins the sampling seed of every request, the validator recomputes the sampling noise of
  that seed and counts the positions where the response's token is not the winner of log-probability plus
  noise. The share of such positions has to stay under the model's `flip_rate`, and the token that ends the
  response is judged on its own. The earlier check, the distance between stored and replayed
  log-probabilities against the model's `validation_threshold`, remains where the tape cannot judge. See
  `devshard/docs/proposals/tape-validation.md` on `devshard-0.2.x-v6.1.0`.

The chain does not know hardware. Thresholds are per model, not per device, and the validator of a nonce
may run on any hardware. A device can take part when its results agree with CUDA within those thresholds,
and it earns in proportion to how fast it computes nonces. Integration is therefore software and evidence:
no chain parameter is added for a device.

One part of this is not about the model's arithmetic. The noise of the tape is what PyTorch draws on CUDA
for a seeded request: exponential values from a Philox4x32-10 generator in a fixed layout. A device whose
seeded sampler draws from another generator returns tokens that are off the tape at many positions, as a
response under another seed is, and fails the check with a correct model. On such a device the sampler has
to compute that stream itself.

## What has to exist

1. The vLLM fork serves a network model on the device with that model's release arguments.
2. Decode PoC artifacts computed on the device are accepted by a CUDA validator, and the device accepts
   artifacts computed on CUDA, at the chain's τ for the model.
3. Inference served on the device passes the seeded-sampling check of devshard v6.1 on a CUDA validator,
   and the device serves the replay that validates CUDA hosts.
4. Measured throughput: nonces per minute and tokens per second, with the settings that produce them.
5. An MLNode image and a node config for the device.

## Before you start

- **Device.** It must be addressable from PyTorch, and the group of devices one vLLM instance uses must
  hold a network model. DeepSeek-V4-Flash-0731 in FP8 is a 156 GB checkpoint and its release profile serves
  a 400 000-token context (`deploy/join/node-config-deepseekv4flash0731-*.json`).
- **Work.** This is engine work in Python and PyTorch, not configuration. For Gaudi 2 it was about 2 400
  lines in 12 files of the vLLM fork (a worker for the device, an attention backend, a device variant of
  the model) and 500 lines in 10 files of the plugin.
- **Versions.** Build on what the current MLNode image uses, not on the newest branches:
  `mlnode/packages/api/Dockerfile` on the release branch names the fork build in `VLLM_BASE_IMAGE` and the
  plugin in `GONKA_POC_REF`.
- **A CUDA side.** Any single CUDA GPU that runs `Qwen/Qwen3-0.6B` is enough for stages 2 and 3. For the
  network model the PoC reference is committed in this repository, so stage 5 needs no CUDA server. Stage 7
  needs a CUDA host that serves the network model; arrange it with the maintainers if you have none.
- **Where to ask.** Open a GitHub Discussion in this repository before investing in the port
  ([`CONTRIBUTING.md`](../CONTRIBUTING.md)).

## Workflow

Each stage ends with a check that does not depend on the next one. Finish the check before moving on: a
later failure is otherwise ambiguous between the device, the engine, the model port and the PoC.

### Stage 1. Host

Install the vendor's driver, container runtime and PyTorch container by the vendor's supported path.
Download the model weights on the node and verify every file by sha256 against the Hugging Face listing; a
partially written shard loads and produces plausible garbage. Run the vendor's own serving stack on a small
model once: it shows what the platform can do and tells later whether a slow step is yours.

Check: the vendor stack answers a chat request on `Qwen/Qwen3-0.6B`.

### Stage 2. The engine on the device

Port the fork's stock model runner to the device. Do not start from the vendor's runner: the PoC plugin and
inference validation hook into the stock runner and would have to be ported again for another one.

- A worker class that selects the device and replaces what the device lacks (CUDA graphs, Triton kernels,
  CUDA streams and events).
- An attention backend in plain PyTorch over the engine's paged KV cache, with all indices built on the
  device and nothing read back to the host inside a step.
- Tensor parallelism over the device's own communication backend.
- If the device compiles graphs for fixed shapes only, pad every step to one of a few sizes.

```text
# in a checkout of the fork, inside the vendor's PyTorch container; builds no CUDA extension
VLLM_TARGET_DEVICE=empty pip install --no-build-isolation -e .
python -m vllm.entrypoints.openai.api_server --model Qwen/Qwen3-0.6B \
  --worker-cls <your worker class> --enforce-eager
```

Check: chat requests are answered through the stock runner, and greedy output at tensor parallelism 2
equals that at 1. Compare a few greedy answers with a CUDA GPU.

### Stage 3. PoC arithmetic on the device

The PoC derives its inputs, per-layer reflections, expert routes and coordinate picks from seeds by integer
hashing, and relies on a few behaviours of CUDA. Every host must derive the same values, so probe the
device before running PoC:

| Probe | Why it matters | Found on Gaudi 2 |
|---|---|---|
| Integer width and overflow | Seeds are murmur3 hashes held as uint32 values in int64 tensors. | int64 is computed in 32 bits, signed, and addition saturates: every hash differed. |
| Order returned by `torch.topk(sorted=False)` | The coordinate picks use that order. The network's order is CUDA's: the k − 1 best by ascending index, then the k-th. | A different order. |
| Rounding of casts and of compiled arithmetic | Quantized activations must match the reference bit for bit. | The cast to FP8 rounds a tie away from zero; two graphs of one formula can differ in the last bit. |
| Missing operations and dtypes | They surface as errors far from the call. | No bool `index_fill_`, no int64 `gather`, no uint64 tensors. |
| Generator behind the seeded sampler | Inference validation recomputes CUDA's Philox noise from the pinned seed (stage 7). | Another stream: no token sampled under a seed matched CUDA's. |
| Shapes the graph compiler accepts | Decides between dynamic graphs and padding. | Fixed shapes only. |

Fix what the probes find inside the plugin, in separate modules that leave the reference code untouched and
verify themselves against the CPU when the server starts. Then install the plugin and start the server with
it:

```text
pip install --no-deps -e .                         # in a checkout of the plugin
python -m vllm.entrypoints.openai.api_server ... \
  --worker-extension-cls gonka_poc.worker.PoCWorkerExtension --scheduling-policy priority
```

Check: on `Qwen/Qwen3-0.6B`, the device validates 32 nonces computed on the CUDA GPU and the CUDA GPU
validates 32 nonces computed on the device, with no mismatch. [Appendix B](#appendix-b-checking-a-reference-without-mlnode)
shows the request.

### Stage 4. The network model

- Write the model's reference math in plain PyTorch and verify it on the CPU against the reference
  implementation of the checkpoint, quantizers element for element.
- Replace the heavy parts with what the device offers natively, and compile the rest if single operations
  are expensive on the device.
- Keep the KV cache under the engine's block manager so that prefix caching keeps working.
- Verify in a ladder, each rung against the previous one: every operation on the device against the CPU;
  every compiled graph against the function it was compiled from; the engine against the reference on
  prompts; repeated and prefix-sharing prompts for the cache.

Check: a reference prompt returns the reference tokens through the engine, with the tensor parallelism and
the arguments of the release profile.

### Stage 5. PoC on the network model

Validate the committed decode reference of the model on the device: 200 nonces computed on CUDA
(`mlnode/packages/benchmarks/scripts/poc_validation/artifacts/<model>-decode.json` on `upgrade-v0.2.17`).
Count the mismatches at the chain's τ for the model (`decodePoCTemplates` in
`inference-chain/app/upgrades/v0_2_17/poc_decode.go` on the same branch), not only at the tolerance stored
in the reference.
With 200 nonces the test reports fraud from 31 mismatches; an honest device should be far below that.

Check: the reference passes. Keep the full response; stage 6 repeats this check after every change.

### Stage 6. Speed

A host on the device earns by nonces per minute, so measure before changing anything:

- the time of every engine step together with the number of rows in it — a PoC round is a prefill phase
  followed by decode steps, and their costs are unrelated;
- the share of each part of a step, by switching parts off on a warm server;
- every compiled graph alone on one device at the real sizes, to compare rewrites.

Then take the levers in order of size, and repeat stage 5 after each: the decode batch up to what the KV
cache holds, the number of prompt tokens per step, rewrites of the slow graphs that keep results bit for
bit, and derivations that run on the host moved to the device. Read rates from a warm server; on a device
that compiles graphs on first use the first rounds are slower.

Check: stage 5 passes on the final build; the rates are recorded with the settings that produce them.

### Stage 7. Inference validation

The check is devshard's and runs on the validator; `devshard/docs/proposals/tape-validation.md` describes
it and lists the honest shares measured per model. A device takes part on both sides.

As the executor, the device has to sample a seeded request on CUDA's noise:

- vLLM samples a request that carries a `seed` as the argmax of probability over an exponential draw per
  token. Make the sampler on the device take those draws from the Philox4x32-10 stream in the layout the
  tape document gives, not from the device's own generator.
- Compare first on the small model: over many requests of one token (`max_tokens` 1) with the same prompts
  and seeds at temperature 1, the device and the CUDA GPU return the same token in almost every request.
  Longer responses part ways at the first near tie, so they are compared by the tape, not token by token.

As the validator, the device only serves the replay with enforced tokens and the processed
log-probabilities of the response's token and of the five most likely ones; devshard computes the noise.

Then count flips on the network model, in both directions: answers served on the device and replayed on
CUDA, and answers served on CUDA and replayed on the device. A position is a flip when the answer's token
is not the winner of log-probability plus noise among the candidates the replay returns; the measure is
flips over positions. For the end of the answer, record how far the real end token is behind the winner of
its position. devshard computes both from a stored answer and its replay (`TapeOfReplay` in
`common/validation/tape.go`) and writes them as `steps`, `count`, `end` and `end_gap` in its
`tape validation` log line. Cover what the tape document covers: temperatures 0 to 1, top-p and top-k,
tool calls, `json_object`, reasoning off, long answers and long prompts.

The earlier comparison can be run without devshard, for the cases where the tape does not judge:

```text
python3 mlnode/packages/benchmarks/scripts/inference_validation/inference.py \
  --exp-name device_to_cuda --url http://<device host>:<port>
python3 mlnode/packages/benchmarks/scripts/inference_validation/validation.py \
  --inference-artifact <experiment dir>/inference_results.jsonl --validation-url http://<cuda host>:<port>
```

Check: in both directions the share of flips is in the honest range the tape document gives for the model
and under its `flip_rate`, real end tokens are inside `end_gap_limit`, and the earlier comparison stays
above `validation_threshold`.

### Stage 8. Serving benchmarks

Measure output tokens per second at several concurrencies, time to first token, and a load with long
shared prefixes, with the context length of the release profile. Record how much KV cache a request holds:
it can bound concurrency before compute does.

### Stage 9. MLNode image and node config

- An MLNode image on the vendor's base image with the fork and the plugin at pinned commits, following
  `mlnode/packages/api/Dockerfile`.
- `deploy/join/node-config-<model>-<device>.json` with the settings of stage 6.
- Driver and vendor software versions, the cold start time.
- The end-to-end check through MLNode, `skills/mlnode-validate` (the decode option is on
  `upgrade-v0.2.17`):

```text
python3 mlnode/packages/benchmarks/scripts/poc_validation/validate.py \
  --mlnode-url http://<mlnode>:8080 --model <model id> --scheme decode
```

- Lifecycle on the image: inference, PoC, stop, inference, twice in a row; PoC under chat load; a restart.

### Stage 10. Release

| Step | Who |
|---|---|
| Rebase the device branches onto the current release versions; repeat stages 5 and 7. | Integrator |
| Pull requests to the fork and to the plugin, the part that does not depend on a model first. | Integrator; maintainers review |
| Pull request to this repository: node config, image, and the evidence of stages 5 to 9 in the form of [`release-candidate-gpu-profile.md`](release-candidate-gpu-profile.md). | Integrator; maintainers review |
| Build and publish the MLNode image. | Maintainers |
| A full epoch on a test network with hosts on the device next to CUDA hosts. | Maintainers with the integrator |

No governance vote is needed for a device. Its throughput per 8 devices can be reported next to the GPU
classes in `proposals/multi-model-poc/dynamic-coeff-init.md`; whether it enters the model coefficients is a
governance decision.

## Appendix A. Worked example: Intel Gaudi 2

Intel Gaudi 2 (HL-225, 96 GB, 8 cards per server), Intel Gaudi software 1.24.2, the `vllm-gaudi` platform
plugin 0.30.0 for device registration only. Model: DeepSeek-V4-Flash-0731 FP8 at tensor parallelism 4, two
instances per server.

### Code

None of these branches is merged and none has a pull request yet. They fork from the fork's
`release/v0.30-decode-int` at `92aa868134` and from the plugin's `decode/vlm030` at `gonka-poc` 0.2.1.

| Repository | Branch | Head | Contents |
|---|---|---|---|
| `gonka-ai/vllm` | [`feat/gaudi2`](https://github.com/gonka-ai/vllm/tree/feat/gaudi2) | `0c991914e0` | Stage 2: `vllm/v1/worker/hpu_torch_worker.py`, `vllm/v1/attention/backends/torch_paged_attn.py`, tensor parallelism, batch buckets. |
| `gonka-ai/vllm` | [`feat/gaudi2-deepseek`](https://github.com/gonka-ai/vllm/tree/feat/gaudi2-deepseek) | `0e4cdf7ee0` | Stages 4 and 6: `vllm/models/deepseek_v4/hpu/`. The branch to run. |
| `gonka-ai/vllm` | [`feat/gaudi2-deepseek-async`](https://github.com/gonka-ai/vllm/tree/feat/gaudi2-deepseek-async) | `7a21d1d118` | Async scheduling on the device. It works, but a PoC round is slower with it, so it is not part of the branch to run. |
| `gonka-ai/gonka-vllm-plugins` | [`feat/gaudi2`](https://github.com/gonka-ai/gonka-vllm-plugins/tree/feat/gaudi2) | `86107fd` | Stage 3: `host_random.py`, `int32_random.py`. |
| `gonka-ai/gonka-vllm-plugins` | [`feat/gaudi2-deepseek`](https://github.com/gonka-ai/gonka-vllm-plugins/tree/feat/gaudi2-deepseek) | `88b8594` | Stages 5 and 6 on top of `feat/gaudi2`. The branch to run. |

### State

| Stage | State |
|---|---|
| 1–3 | Done. Qwen3-0.6B: tensor parallelism 2 equals 1; 32 nonces validated in both directions against a CUDA GPU with no mismatch. |
| 4 | Done with a 16 384-token context: the reference prompt returns the reference tokens, 17 of 17. The 400 000-token context and the parser arguments of the release profile were not exercised. |
| 5 | Done. Decode reference, 200 nonces: 0 over the reference's tolerance of 0.05; 5 over the chain's τ of 0.027 (fraud from 31). 6.8–7.0 % of the steps differ; largest margin per nonce: median 0.013, maximum 0.038–0.046. |
| 6 | Done. 225–228 nonces per minute per instance of 4 cards. |
| 7 | Not started. The card's generator gives another stream than CUDA's, so the seeded sampler has to compute the Philox draws itself before the check can pass. |
| 8 | Measured before stage 6 only: 207.7 output tokens per second per card at 512 concurrent requests, 24.7–34.8 on a load with long shared prefixes. |
| 9, 10 | Not started. |

### Speed

| Lever | Nonces per minute per 4 cards |
|---|---|
| Starting point, decode batch 256 | 87 |
| Decode batch 1024, the KV cache limit | 173 |
| Bit-exact rewrites of activation rounding and RoPE | 198 |
| 16 384 prompt tokens per step instead of 4096 | 225–228 |

Half of a decode step is the vendor's MoE kernel, whose time depends on the number of experts touched and
not on the number of rows, which is why the batch is the largest lever. For comparison, the release
profiles of the same model on CUDA are in [`release-candidate-gpu-profile.md`](release-candidate-gpu-profile.md).
These are measurements on a test server, not admission limits or calibrated weights.

### Server command

```text
VLLM_SKIP_WARMUP=true GONKA_POC_FUSED=0 OMP_NUM_THREADS=8 PT_HPU_ENABLE_EAGER_CACHE=true \
python -m vllm.entrypoints.openai.api_server \
  --model <path to DeepSeek-V4-Flash-0731> --served-model-name deepseek \
  --worker-cls vllm.v1.worker.hpu_torch_worker.HPUTorchWorker --enforce-eager --no-async-scheduling \
  --tensor-parallel-size 4 --gpu-memory-utilization 0.9 --block-size 256 --max-model-len 16384 \
  --max-num-seqs 1024 --max-num-batched-tokens 16384 \
  --worker-extension-cls gonka_poc.worker.PoCWorkerExtension --scheduling-policy priority
```

## Appendix B. Checking a reference without MLNode

Before an MLNode image exists for the device, send the reference to the PoC route of the vLLM server. It is
the request `validate.py` makes through MLNode.

```python
import json, sys, urllib.request

url, served_model, reference = sys.argv[1], sys.argv[2], json.load(open(sys.argv[3]))
entries = reference["artifacts"][:200]
artifacts = [{"nonce": int(a["nonce"]), "vector_b64": "",
              "k_points_steps": [int(c, 16) for c in a["k_points"]]} for a in entries]
body = {
    "block_hash": reference["block_hash"], "block_height": int(reference.get("block_height", 100)),
    "public_key": reference["public_key"],
    "node_id": int(reference.get("node_id", 0)), "node_count": int(reference.get("node_count", 1)),
    "nonces": [a["nonce"] for a in artifacts], "batch_size": 100, "wait": True,
    "params": {"model": served_model, "seq_len": int(reference["seq_len"]), "k_dim": int(reference["k_dim"]),
               "decode": True, "max_tokens": int(reference["max_tokens"])},
    "validation": {"artifacts": artifacts},
    # the chain's tau for the model and the chain's significance level
    "stat_test": dict(reference["stat_test"], dist_threshold=float(sys.argv[4]), fraud_threshold=0.01),
}
request = urllib.request.Request(url + "/api/v1/pow/generate", json.dumps(body).encode(),
                                 {"Content-Type": "application/json"})
result = json.loads(urllib.request.urlopen(request, timeout=7200).read())
print({k: result[k] for k in ("n_total", "n_mismatch", "p_value", "fraud_detected")})
```

```text
python3 check_reference.py http://127.0.0.1:8000 deepseek deepseek-ai-deepseek-v4-flash-0731-decode.json 0.027
```

To compute nonces instead of validating them, send the same body without `validation` and `stat_test`; the
response carries the artifacts.
