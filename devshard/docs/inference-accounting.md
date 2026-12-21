# Inference accounting (issue #1992)

This change builds on the Assigned accounting in #2288. It reuses `HostStats.Assigned`, protobuf field `assigned = 11`, snapshots, replay, settlement encoding and the shared chain hash. Fields 9 and 10 remain available for the separate cancellation and failure counters.

## Runtime

In the v7 runtime, a successfully applied `StartInference` reserves its token cost and charges one `FeePerNonce`. The existing Assigned update counts that Start once. The mutation journal rolls these writes back together after rejected transactions, failed root checks and previews. A committed preview or persistence retry does not charge twice.

Under inference accounting, quiet settle, heartbeats, receipt/Finish flushes, timeout votes and finalization do not pay an inference fee. A later Start carrying a previous inference's receipt and Finish pays once for the new Start. Ghost burns that commit a Start count and pay once, following the v7 protocol decision; they are not legal host skips.

The v7 runtime serves only its matching protocol. Older sessions remain on their matching gateway and host binaries; this release does not replay their legacy fee rules.

The nonce remains the diff sequence and inference ID. Executor routing, creation fees and token payments keep their existing rules. Assigned survives sealing and recovery through the implementation supplied by #2288.

## Chain verification

Escrow creation, runtime bind and settlement verification share `devshardfees.Resolve`: a zero create fee or per-Start fee means the canonical default (10,000 or 1,000), not a free operation. New escrows snapshot the effective values. Settlement resolves zeros in older escrows by the same rule, without changing stored state or signed history; later governance updates do not change an escrow's fees.

The chain reuses `devshardversion.UsesAssignedCount` to select accounting rules. Recognized numeric protocol majors v7 and later use signed assignments; older numeric, named, empty and unparseable tags retain legacy chain accounting. The approved-version allowlist remains enforced.

For inference accounting, settlement must contain each slot exactly once and satisfy `fees = create_devshard_fee + sum(assigned) * fee_per_nonce`, with checked arithmetic. Existing routing bounds, missed/invalid bounds, Finished checks, pass-count policies, hashes and signature verification remain in force. Host-stat hashing uses the upstream schema, including Assigned at field 11, without a separate version argument.

The pure `types.ValidateDevshardSettlementAccounting` shares slot coverage, assignment bounds, missed/invalid bounds, fee identity and total-debit checks between the chain verifier and gateway. Before signing or recording a broadcast intent, the gateway reuses previously read frozen escrow terms, or queries them when absent, and builds one protobuf message for validation and encoding. Invalid accounting and unavailable escrow data abort the gateway transaction locally.

## Gateway accounting

The v7 gateway serves its matching protocol and exposes the signed Assigned value as `assigned_inferences`, separately from the `assigned_nonces` diff count. `inference_fee` reports Start fees. Protocol miss and invalid findings use signed Start counts. A zero Assigned counter means zero Starts and never falls back to nonce assignments.

Slot fees and aggregated fees use checked uint64 arithmetic. If a fee overflows, the report omits its numeric `inference_fee` and sets `inference_fee_overflow: true`; the flag propagates to participant and epoch totals. Reports always include `assigned_inferences`, and representable fees always include `inference_fee`, including explicit zeros for service-only sessions.

The gateway persists Assigned in `accounting_host_stats.assigned`, and stores the first finalize nonce in `accounting_escrows`. The accounting schema version is 11; opening a database with an incompatible version or missing required columns follows the existing store policy and discards its cached ledger.

## Rollout

Deploy the matching chain support before enabling the new gateway/devshardd binaries. The initial release protocol name is `v7`; development and test deployments that submit these settlements must use the same approved protocol tag. Existing sessions stay on their original binaries and protocol history. Do not relabel or resume prototype v7 history that lacks Assigned.
