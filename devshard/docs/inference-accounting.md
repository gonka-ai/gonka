# Inference accounting (issue #1992)

This runtime implements inference accounting unconditionally. Its release protocol name is `v7`; the name binds and routes sessions, rather than toggling features inside the runtime. Local and test build labels use the same accounting rules. Build the gateway with `GATEWAY_VERSION=v7` and devshardd with `DEVSHARD_VERSION=v7`.

Old sessions continue on their old approved binaries. This runtime must not be published under an old protocol name or used to replay old-protocol journals. The rollout assumes `v7` has not yet been finalized/approved with different consensus rules. If it has, allocate the next protocol name before release.

## State transition

A successfully applied `StartInference` reserves its token cost, deducts one `FeePerNonce` and increments the executor slot's cumulative `AssignedInferences`. The existing fee parameter keeps its wire name. These writes share the mutation journal: invalid transactions, failed root checks, previews and failed persistence cannot leave a partial charge or assignment. A committed preview installs the same writes exactly once.

Diff nonce remains the log sequence and inference ID. Routing still uses `inference_id % group_size`. A retry, speculative attempt or ghost that creates a Start counts as an inference attempt, regardless of the HTTP request outcome.

Quiet settle, heartbeats, acks, timeout votes, receipt/Finish flushes and finalization do not pay an inference fee. A new Start carrying a previous inference's Finish pays once for the new Start. The one-time creation fee and token payments retain their existing rules.

Per-slot assignments survive sealing and finalization. Snapshots encode them as `HostStatsProto.assigned_inferences = 9`; journal replay rebuilds them from Starts.

## Settlement compatibility

The outer settlement message, state-root formula, signature preimage and nonce meaning are unchanged. Host stats add `assigned_inferences = 9`. The chain also defines existing runtime counters `validated = 7` and `finished = 8` so the new protocol can reconstruct all fields included by the runtime's host-stats hash. The binary settlement encoder and JSON settlement CLI preserve all three fields.

For numeric protocol majors 7 and above and named builds such as `dev` and `testapp`, chain verification hashes fields 1–9, requires every slot's stats exactly once, checks assignments against that slot's nonce-derived upper bound and checks missed/invalid counts against the actual assignments. Total fees must equal `create_devshard_fee + sum(assigned_inferences) * fee_per_nonce`, with overflow checks. Current-epoch inference statistics use these signed assignments as their denominator.

Only tags with a numeric major below 7, such as `v6` and `v4.1r5`, retain the existing chain hash over fields 1–6 and the nonce-derived assigned upper bound. A nonzero new assigned field is rejected for those tags. Named builds use inference accounting; an empty tag is still rejected by settlement validation, and the approved-version allowlist remains enforced. Older named protocols must be audited before deploying this default. This intentionally does not retrofit the pre-existing runtime (fields 1–8) versus chain (fields 1–6) mismatch for older numeric tags.

Deploy chain support first, retaining approval and old runtimes for sessions that need to settle. Then approve `v7` and route new bindings to its binaries. No existing escrow or stored session is migrated to the new protocol.

## Gateway accounting

`assigned_nonces`, `service_nonces` and nonce classification remain log observability. `assigned_inferences` reports signed Starts, `inference_fee` reports their fees and `service_fee` is zero. Protocol miss and invalid-rate findings use the actual inference denominator. The ledger saves per-slot assignments in an additional SQLite column. No protocol-name gate or per-session feature switch is needed in the gateway.
