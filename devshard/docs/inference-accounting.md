# Inference accounting (issue #1992)

This change builds on the Assigned accounting in #2288. It reuses `HostStats.Assigned`, protobuf field `assigned = 11`, snapshots, replay, settlement encoding and the shared chain hash. Fields 9 and 10 remain available for the separate cancellation and failure counters.

## Runtime

For v7+ and named protocols, a successfully applied `StartInference` reserves its token cost and charges one `FeePerNonce`. The existing Assigned update counts that Start once. The mutation journal rolls these writes back together after rejected transactions, failed root checks and previews. A committed preview or persistence retry does not charge twice.

Under inference accounting, quiet settle, heartbeats, receipt/Finish flushes, timeout votes and finalization do not pay an inference fee. A later Start carrying a previous inference's receipt and Finish pays once for the new Start. Ghost burns that commit a Start count and pay once, following the v7 protocol decision; they are not legal host skips.

Numeric protocol majors below 7 retain the legacy fee: one `FeePerNonce` per active diff, charged after its transactions. The finalize diff and later rounds remain free. Strict apply, best-effort composition and journal recovery use the same version rule so existing signed roots remain reproducible.

The nonce remains the diff sequence and inference ID. Executor routing, creation fees and token payments keep their existing rules. Assigned survives sealing and recovery through the implementation supplied by #2288.

## Chain verification

Escrow creation, runtime bind and settlement verification share `devshardfees.Resolve`: a zero create fee or per-Start fee means the canonical default (10,000 or 1,000), not a free operation. New escrows snapshot the effective values. Settlement resolves zeros in older escrows by the same rule, without changing stored state or signed history; later governance updates do not change an escrow's fees.

The chain reuses `devshardversion.UsesAssignedCount` to select accounting rules. Numeric protocol majors below 7 retain legacy accounting; v7+, named development builds and test builds use signed assignments. The approved-version allowlist remains enforced. Existing named protocols must be checked before deploying this default.

For inference accounting, settlement must contain each slot exactly once and satisfy `fees = create_devshard_fee + sum(assigned) * fee_per_nonce`, with checked arithmetic. Existing routing bounds, missed/invalid bounds, Finished checks, pass-count policies, hashes and signature verification remain in force. Host-stat hashing uses the upstream schema, including Assigned at field 11, without a separate version argument.

The pure `types.ValidateDevshardSettlementAccounting` shares slot coverage, assignment bounds, missed/invalid bounds, fee identity and total-debit checks between the chain verifier and gateway. Before signing or recording a broadcast intent, the gateway reads frozen escrow terms from the chain and validates the same protobuf mapping it will encode. Invalid accounting and unavailable escrow data abort the transaction locally, including for manually loaded settlement files.

## Gateway accounting

For v7+ and named protocols, the gateway exposes the shared Assigned value as `assigned_inferences` to distinguish it from the existing `assigned_nonces` diff count. `inference_fee` reports its fees and `service_fee` is zero. Numeric protocol majors below 7 retain the legacy `service_fee` calculation and use nonce assignments for protocol miss and invalid findings; their inference fields remain zero. For a participant spanning both kinds, findings sum the per-session assignment denominators. A zero Assigned counter never selects legacy rules.

The gateway persists Assigned in `accounting_host_stats.assigned`, and stores the protocol tag and first finalize nonce in `accounting_escrows`. The accounting schema version advances to 12; opening an older accounting database follows the existing store policy and discards its cached ledger because it lacks the protocol information needed to select these rules.

## Rollout

Deploy the matching chain support before enabling the new gateway/devshardd binaries. The initial release protocol name is `v7`; development and test labels follow the same new accounting rules. Existing sessions stay on their original binaries and protocol history. Do not relabel or resume prototype v7 history that lacks Assigned.
