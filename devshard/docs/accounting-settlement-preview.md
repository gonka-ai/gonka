# What a settlement would record, before settling

A settlement submits `MsgSettleDevshardEscrow`, and the part of it that concerns a host is one `host_stats` entry per slot: `slot_id`, `missed`, `invalid`, `cost`, `required_validations`, `completed_validations`, `validated`, `finished`, and (v7+) `assigned`.

The gateway exposes participant accounting at these endpoints.

```
GET /api/v1/epochs/{epoch}/participants
GET /api/v1/epochs/{epoch}/participants/{participant}
```

## Where each number comes from

| Settlement field | Gateway participant record |
|---|---|
| `missed` | `protocol_misses` |
| `invalid` | `protocol_invalid` |
| `required_validations` | `required_validations` |
| `completed_validations` | `completed_validations` |
| `cost` | `chain_cost` |

The admin endpoint `GET /devshard/{id}/v1/debug/state` exposes the raw per-slot host statistics, including `Validated`, `Finished` and `Assigned`. The settlement field `assigned` counts accepted inference starts. The participant field `assigned_nonces` measures the slot's share of all nonces.

The state machine records a miss when a timeout applies to the executor slot and an invalid inference when an ML or CPU dispute overturns the charge. A successful sampled replay increases `validated`, a first negative ML vote can decrease it, and rejecting the challenge adds one. The host's reward for serving inferences accumulates in `cost`. See [Batch and payment](../cmd/gateway/docs/gateway-timeouts.md#batch-and-payment) for CPU invalidations.

## Reading it against our own count

The record also carries what this gateway believes, so the two can be compared before either is final:

- `dispositions` — what became of each nonce the gateway sent, by outcome.
- `timeout_outcomes` — how many timeouts were applied, skipped or failed.
- `cross_checks` — the two sides side by side: applied timeouts against chain misses, recorded invalid against chain invalid, and `error_count` as the sum of absolute timeout–miss differences per escrow slot plus overcounted nonces.

Drift can persist after settlement. `ledger_disagrees_with_chain` flags a gap between applied timeouts and chain misses once the assignment count reaches the minimum. See [accounting-findings.md](./accounting-findings.md).

See [Accounting findings](accounting-findings.md) for interpreting a CPU invalidation in the ledger cross-check.

## What predicts a future penalty

`invalid` is a verdict already reached. Two findings anticipate one that has not:

- `logprobs_not_token_ids` — the host answered with logprob tokens named by text instead of by id. A validator replays from those ids and cannot replay text, so it votes the inference invalid. Expect `protocol_invalid` to follow.
- `clock_drift` — the host's signed receipt stamps a deadline the chain measures from, so a drifted clock can get a nonce voted timed out while the answer is still being written. Expect `protocol_misses` to follow.

Both are visible per host long before a settlement records the consequence.

The signed v7 count is also available in snapshots and settlement JSON. [v7 Assigned accounting](./v7-assigned-accounting.md)
