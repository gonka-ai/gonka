# devshardd

`devshardd` is the standalone devshard host process. `versiond` starts it with `--port <N>` and `--data-dir <PATH>`; everything else comes from environment variables. It verifies, executes and validates for the escrows it holds a slot in.

| Package | Purpose | Rules to read before changing it |
| --- | --- | --- |
| `.` | startup, shutdown, HTTP surface, HA guard, host-event warm-up | [devshardd.md](../../docs/devshardd.md) |
| [`session`](session/README.md) | per-escrow sessions, recovery, payload serving, validation retry | [devshardd-sessions.md](../../docs/devshardd-sessions.md) |
| [`inference`](inference/README.md) | execution, node acquisition, payload fetch, verdicts, leases | [devshardd-inference.md](../../docs/devshardd-inference.md) |
| [`bridge`](bridge/README.md) | chain queries, escrow cache, warm keys | [chain bridge](../../docs/devshardd.md#chain-bridge) |
| [`events`](events/README.md) | CometBFT event listener | [chain events](../../docs/devshardd.md#chain-events) |
| `tx` | dispute transactions | [dispute transactions](../../docs/devshardd.md#dispute-transactions) |

The end-to-end host in `../devshard-host` is described under [devshard-host](../../docs/devshardd.md#devshard-host). See also [high availability](../../docs/high-availability-architecture.md) and [parameter flow](../../docs/params-dataflow.md).
