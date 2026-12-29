# PoC Validation Scripts

This folder contains the data collection pipeline for PoC (Proof-of-Computation) vector validation against already running vLLM servers with PoC support.

The goal is to verify that PoC vector generation is consistent across different GPUs, vLLM versions, and model configurations -- and to detect fraud (e.g., a node running INT4 instead of FP8).

## Two flows in this folder

End-to-end validation (deploy + throughput + golden-artifact check) is the
`validate.py` flow under "End-to-end validation" below. It is what the
`mlnode-validate` skill runs.

The original cross-version L2 comparison flow (`collect_data.py` +
`poc_l2_histogram.py`) is unchanged and lives below "Cross-run comparison".
Use it when you want to compare two collection runs (e.g. two vLLM versions)
rather than validate against a fixed reference.

## End-to-end validation

```
validate.py        Deploy a model on the MLNode, measure full-system PoC
                   throughput, send the golden reference vectors for
                   validation, write a JSON + text report.
make_artifact.py   Bake a new golden reference from a trusted, locally
                   deployed MLNode (so the same flow works for any
                   model, e.g. local Qwen3-0.6B experiments).
artifacts/         Golden reference vectors -- committed in the repo. One
                   JSON per (model, deploy variant). Default lookup is
                   <sanitized model>.json; variants take an explicit
                   --reference path. Currently shipped:
                   - qwen-qwen3-0.6b.json                                 (local dev, single GPU; 32 nonces)
                   - qwen-qwen3-235b-a22b-instruct-2507-fp8.json          (qwen235b default: tp=4, FlashInfer; 32 nonces)
                   - qwen-qwen3-235b-a22b-instruct-2507-fp8-deepgemm.json (qwen235b extended: tp=2, DeepGEMM MoE; 2000 nonces)
```

For Qwen3-235B run validate.py against both qwen235b references in
separate runs (the default lookup picks the 32-nonce one; pass
`--reference <path>` for the deepgemm variant).

### Decode scheme

`--scheme decode` validates the decode PoC scheme against
`artifacts/<sanitized model>-decode.json`. A decode reference holds, per
nonce, the point chosen at each of its 257 steps (`k_points`, one hex digit
per step); the MLNode teacher-forces that trajectory and counts a nonce as a
mismatch when its claimed margin exceeds `dist_threshold` (the decode tau).
The throughput phase mines the decode scheme. Shipped:

```
deepseek-ai-deepseek-v4-flash-0731-decode.json  (2xB200 tp=2 FP8; 200 nonces; tau 0.05)
minimaxai-minimax-m2.7-decode.json              (2xB200 tp=2 triton; 200 nonces; tau 0.05)
zai-org-glm-5.3-flash-decode.json               (4xB200 tp=4; 200 nonces; tau 0.025)
```

An MLNode with vLLM 0.36 runs only this scheme: pass `--scheme decode`.

Each is one validation request of 200 nonces, the sample the chain
validates; a request of many more can outlast MLNode's 60 s backend
timeout. `make_artifact.py --scheme decode --num-nonces 200` bakes a new one;
add the network's `stat_test` block to it as in the shipped references,
or the server defaults (p_mismatch 0.001) fail an honest node on another
GPU type over a few near-ties.

Per-run output goes to
`mlnode/packages/benchmarks/data/experiments/<exp_name>_<YYYY-MM-DD_HHMMSS>/`,
matching the layout in `mlnode/packages/benchmarks/scripts/README.md`.
Each experiment directory holds `validate_config.json`,
`validate_report.json`, and `validate_report.txt`.

Quickstart (vLLM already up, validate against the 235B reference):

```bash
python3 validate.py \
  --mlnode-url http://127.0.0.1:8080 \
  --model      Qwen/Qwen3-235B-A22B-Instruct-2507-FP8 \
  --skip-download --skip-deploy
```

`validate.py` looks the reference up by model id; pass
`--reference <path>` (legacy alias: `--artifact`) to override that
lookup. See `skills/mlnode-validate/SKILL.md` for the full procedure
and the agent-facing contract.

## Cross-run comparison (legacy)

```
1. collect_data.py          Collect PoC vectors from one or more servers
2. poc_l2_histogram.py      Compare two runs by L2 distance (scripts/analysis/)
```

## What These Scripts Do

### `collect_data.py`

- Reads server list and model params from `config.json`.
- Calls `/api/v1/pow/generate` on each server with a block hash, public key, and nonce range.
- Decodes returned base64 FP16 vectors to FP32.
- Saves per-server artifact files and a run config with vLLM runtime probe.
- Supports `--continue` to resume interrupted collection.

### `scripts/analysis/poc_l2_histogram.py`

- Takes two collection runs and matches vectors by nonce.
- Computes L2 (Euclidean) distance between paired vectors.
- Plots a histogram with a configurable percentile threshold line (default p98).
- When server names differ across runs (e.g., cross-version comparison), automatically cross-compares the first server from each.

## Config Schema

`config.json` controls which servers to collect from and with what parameters:

```json
{
  "model": "Qwen/Qwen3-0.6B",
  "seq_len": 1024,
  "k_dim": 12,
  "block_hash": "TEST_BLOCK",
  "public_key": "test_pub_key",
  "block_height": 100,
  "batch_size": 64,
  "nonce_count": 500,
  "servers": {
    "my_server": "http://127.0.0.1:8000"
  }
}
```

- `model`: Model name (must match what the server is serving).
- `seq_len`: Sequence length for PoC generation.
- `k_dim`: Output vector dimension (default 12).
- `block_hash` / `public_key`: Deterministic seeds. Can also use `block_hashes` / `public_keys` arrays for multi-seed mode.
- `batch_size`: How many nonces to process per batch.
- `nonce_count`: Total nonces to generate (0..N-1).
- `servers`: Map of `name → URL`. One artifact file is saved per server.

## Artifact Structure

Artifacts are created under:

`benchmarks/data/poc_calidation/<EXP_NAME>_<YYYY-MM-DD_HHMMSS>/`

Each experiment folder contains:

- `run_config.json` — input config, vLLM runtime probe, CLI args
- `artifacts_<server_name>.json` — per-server results (single-seed mode)
- `artifacts_<server>_<hash>_<pubkey>.json` — per-server results (multi-seed mode)

Each artifact JSON includes:

- `server_name`, `server_url`, `block_hash`, `public_key`
- `nonces` — list of nonce integers
- `vectors` — list of decoded float arrays (or null on failure)
- `artifacts` — raw server response with base64 vectors
- `encoding` — `{dtype, k_dim, endian}`
- `timing` — `{started_at, finished_at, elapsed_seconds, measured_nonce_count, post_boundary_nonces, nonces_per_min}`.
  `nonces_per_min` rates `measured_nonce_count` — the nonces delivered inside the
  measured interval — against `elapsed_seconds`. Nonces delivered while `pow/stop`
  drains arrive after the interval closed and are reported separately as
  `post_boundary_nonces`; `artifacts` still holds all of them.

## Usage

Run from `benchmarks/` directory (or adjust paths).

### 1) Collect Data

Edit `config.json` to point at your server(s), then run:

```bash
python scripts/poc_validation/collect_data.py
```

To compare two servers or two vLLM versions, run collection twice with different server configs. For example:

```bash
# Run 1: collect from vLLM v0.9.1
# (edit config.json: servers → {"vllm_091": "http://127.0.0.1:8001"})
python scripts/poc_validation/collect_data.py

# Run 2: collect from vLLM PS (v0.15.1)
# (edit config.json: servers → {"vllm_ps": "http://127.0.0.1:8000"})
python scripts/poc_validation/collect_data.py
```

Optional flags:

- `--config <path>` — path to config file (default: `config.json` in this folder)
- `--continue` — resume from latest run, skipping already-completed tasks

### 2) Compare Runs

```bash
# Auto-detect two most recent runs:
python scripts/analysis/poc_l2_histogram.py

# Compare specific runs:
python scripts/analysis/poc_l2_histogram.py \
  --run-a data/poc_calidation/tinyllama_091_2026-02-25_235406 \
  --run-b data/poc_calidation/tinyllama_ps_2026-02-26_000537
```

Optional flags:

- `--percentile <N>` — threshold percentile (default: 98)
- `--out <dir>` — output directory for plots (default: `data/plots/`)
- `--server <name>` — only compare this server (default: all common servers)

Output: histogram PNG in `data/plots/` and summary stats printed to stdout.

## Typical Experiment Scenarios

### Cross-version (honest pair)

Collect from two vLLM versions with the same model and precision. Expect L2 distances near zero (mean ~0.001).

### Cross-GPU (honest pair)

Collect from same vLLM version on different GPUs (e.g., A100 vs H100). FP8 kernels differ across GPU architectures, so distances will be small but non-zero.

### Fraud detection (FP8 vs INT4)

Collect from an honest FP8 server and a fraudulent INT4 server. The L2 distances should be significantly larger (mean ~0.2+), forming a clearly separated distribution from the honest pairs.

## Important Notes

- `VLLM_ATTENTION_BACKEND` must match across runs for meaningful comparison. Different attention backends (FlashInfer vs FlashAttention) produce numerically different results, leading to inflated distances.
- The `EXP_NAME` is hardcoded in the script as `"poc_validation"`. Rename output folders after collection if you want descriptive names.
- These scripts call the vLLM PoC endpoint directly (`/api/v1/pow/generate`), not the MLNode proxy path (`/api/v1/inference/pow/generate`).
