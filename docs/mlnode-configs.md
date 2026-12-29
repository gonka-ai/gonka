# MLNode PoC configuration

The presets are in `deploy/join/`. Choose one for your model and GPUs. Changing a preset requires an MLNode restart. Set the environment
variables below in the `.env` used by `deploy/join/docker-compose.mlnode.yml`.

## MLNode with vLLM 0.36

An image built from `mlnode/packages/api/Dockerfile` runs vLLM 0.36. The published
`4.0.0-sigma5` runs vLLM 0.30. The differences for a host:

- vLLM 0.36 runs DECODE PoC only. A PREFILL request gets an error and the node mines
  nothing, so use this image only when the chain runs DECODE. `POC_BATCH_SIZE_DEFAULT`
  and `POC_WORKER_MINING` have no effect.
- GLM-5.3-Flash needs `--language-model-only`, as in its presets. Without this flag vLLM
  does not start: image input needs a frontend that has no PoC routes.
- Keep DeepSeek-V4-Flash on `4.0.0-sigma5`. vLLM 0.36 puts the tool definitions after the
  system message and joins text blocks with an empty line. The model then reads another
  prompt than on vLLM 0.30, and validators on the other version can vote against the answer.
- DECODE artifacts of the two images validate each other.

## PREFILL batch size

`POC_BATCH_SIZE_DEFAULT` sets the number of nonces per PREFILL batch for both
mining and validation. It defaults to 32. With the current 1024-token input,
`batch × 1024` must fit `--max-num-batched-tokens`. An oversized batch can fail
with zero nonces.

These values apply to PREFILL work, including when it runs on a `decode-max` preset:

- GLM-5.3-Flash: 16 on 8×H100 (8 with `decode-max`), 16 on H200, 32 on B200/B300
  (16 with `decode-max`). A batch of 64 crashes the model.
- DeepSeek-V4-Flash: 16 on 4×H100.
- Other configurations: 32.

## DECODE batch size

DECODE does not use `POC_BATCH_SIZE_DEFAULT`. DAPI omits `batch_size`; MLNode
sends `batch_size=0` to request automatic sizing. The backend uses
`poc_max_batch_size` from `--additional-config` when set, otherwise
`--max-num-seqs`. vLLM schedules those nonces within its sequence and KV-cache
limits.

The current DECODE recipe uses 256 input tokens and 256 decode steps per nonce,
producing 257 artifact points.

## GLM-5.3-Flash FlashKDA buffer

GLM-5.3-Flash prefill uses a FlashKDA buffer sized from `--max-num-seqs` and
`--max-num-batched-tokens`. With the chain's `--max-model-len 400000`, vLLM locks its
workspace at about 2015 MiB on TP2 before that buffer is reserved, so a larger buffer
fails the first prefill (`Workspace is locked`) and the node mines no nonces. On TP2,
256 sequences with 32768 tokens and 384 sequences with 16384 tokens fit; 256 with
65536 and 1024 with 32768 do not. TP4 halves the buffer: on H200, 768 sequences with
16384 tokens fit. Check this before raising either value.

## DeepSeek-V4-Flash on 2×H200

Set `VLLM_MEMORY_PROFILER_ESTIMATE_CUDAGRAPHS=0`. Otherwise, vLLM 0.30 subtracts its
6.7 GiB CUDA-graph estimate from the KV cache, leaving insufficient room for
1024 DECODE PoC requests of 512 tokens each. Requests are then preempted, reducing
mining throughput from approximately 640 to 383 nonces/minute. This setting must
be an integer.
