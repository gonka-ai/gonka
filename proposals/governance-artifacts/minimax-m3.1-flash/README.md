# MiniMax-M3.1-Flash

Release material for `MiniMaxAI/MiniMax-M3.1-Flash` at revision
`ce7f4df87d2e05262f5775f373dac4772f134041`. Decode PoC needs the v0.2.17 chain and API.

## MLNode image

The presets need vLLM 0.33. Set in the `.env` used by `deploy/join/docker-compose.mlnode.yml`:

```dotenv
MLNODE_IMAGE=ghcr.io/gonka-ai/mlnode:4.0.1-rc1@sha256:0bca554674f49f92f778133ad3db4aeb3473b5599479417c5fbcaf9447bce251
```

## Presets

`deploy/join/node-config-minimaxm31flash-<GPU>.json`, one MLNode per preset:

| Preset | GPUs | KV cache |
| --- | --- | --- |
| `B300` | 2×B300, TP2 | NVFP4 |
| `B200` | 4×B200, TP4 | NVFP4 |
| `H200` | 4×H200, TP4 | FP8, NVFP4 experts on Marlin |
| `H100` | 8×H100, TP8 | FP8, NVFP4 experts on Marlin |

All cap the context at 262144 tokens and run 1024 sequences, which is also the decode PoC batch.

## Decode reference

`mlnode/packages/benchmarks/scripts/poc_validation/artifacts/minimaxai-minimax-m3.1-flash-decode.json`:
200 honest nonces recorded on 2×B300 (TP2) with the image above, for `validate.py --scheme decode`
(v0.2.17).

## Chain PoC parameters

[`poc-model-config.json`](poc-model-config.json) is the `poc_params.models` entry: one DECODE block
with the v0.2.17 recipe (256 prompt tokens, 256 decode steps).

| Parameter | Value |
| --- | --- |
| `dist_threshold` (decode tau) | 0.06 |
| `p_mismatch` | 0.1 |
| `p_value_threshold` | 0.01 |

`p_mismatch` and `p_value_threshold` are the values v0.2.17 sets on every decode block. With them,
a 200-nonce sample is judged fraud at 31 or more mismatches (15.5%).

A nonce is a mismatch when its claimed margin exceeds tau. Measured on vLLM 0.33 at commit
b46907cce0, in the image above and in an earlier build of the same commit:

| Artifacts → validator | Nonces above 0.06 |
| --- | --- |
| Honest, all pairs (B300 TP1 and TP2, H200 TP4, H100 TP8; batch 1 to 2048; 3,712 nonces) | 0.28% pooled, 3.1% worst pair |
| Pruned checkpoint (REAP), validated on B300, H200 and H100 | 100% (median margin 0.137) |
| Constant-point forgery (codebook index 8 at every step) | 100% |

An INT8 W8A8 checkpoint stays within the honest margins and is not separated by decode PoC.

## Not included

- `dynamic_coefficient`: the bounds and relative difficulty follow
  [`dynamic-coeff-init.md`](../../multi-model-poc/dynamic-coeff-init.md) and need MiniMax-M2.7
  decode throughput on the same hardware. MiniMax-M3.1-Flash decode throughput, nonces per minute
  per 8 GPUs at batch 1024:

  | H100 | H200 | B200 | B300 |
  | --- | --- | --- | --- |
  | 2093 (TP8) | 3321 (2×TP4, context 32768) | 8852 (2×TP4) | 14024 (4×TP2) |

  B200 and B300 are one measured instance (4×B200 TP4: 4426, 2×B300 TP2: 3506) times the
  instances per 8 GPUs.

- A PREFILL block: PREFILL PoC was not measured for this model.
