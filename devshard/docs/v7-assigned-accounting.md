# Exact inference accounting in v7

A nonce identifies a diff. It can carry a start, a finish, a timeout, a heartbeat, or other service work. Counting every nonce as an inference overstates workload and changes the missed/inference ratio.

The chain uses `devshardversion.UsesAssignedCount` to select signed assignment accounting for numeric protocol majors v7 and later and named tags such as `dev`, `testapp` and `mainnet-canary`. Older numeric protocols retain legacy chain accounting and run on their matching binaries. The v7 gateway and host runtime serve only their matching protocol.

The v7 runtime unconditionally increments each slot's cumulative `HostStats.Assigned` for successfully applied `MsgStartInference` messages. The executor is selected by the existing `inference_id % slot_count` routing rule. Rejected transactions and speculative previews do not change the committed count. Confirmations, finishes, timeouts, heartbeats and empty drain diffs do not increment it. Sealing an inference does not subtract it.

The counter is part of the host-stats hash (protobuf field 11), snapshots, journal replay, gateway settlement JSON and the settlement transaction. All hosts sign the same state root covering it. Host-stat hashing uses the same schema for every protocol name; omitted zero counters preserve legacy hashes. For signed assignment accounting, the chain requires every slot exactly once, checks the routing-derived nonce count as an upper bound, and validates `missed <= assigned`, `invalid <= assigned - missed` and `finished <= assigned - missed`. A zero Assigned counter means zero work; it never falls back to the nonce count.

Participant epoch accounting under this rule uses:

- `InferenceCount += assigned - missed`;
- `MissedRequests += missed`;
- `InvalidatedInferences += invalid`;
- `ValidatedInferences += assigned - missed - invalid`.

These rules do not change sampled pass policies. `Finished` and `Validated` remain distinct existing counters. Nonce ordering, max-nonce limits, the settlement RPC and signature envelope remain unchanged.

## Inference fees

For protocols using signed assignment accounting, the runtime charges one `FeePerNonce` for each successfully applied Start. Quiet settle, confirmations, receipts, Finish, timeouts, heartbeats and finalization add no inference fee. Token reservations, the fee and the Assigned update roll back together when application fails. Service diffs still advance the nonce. Older sessions stay on their original binaries; the v7 runtime does not replay legacy fee histories. See [Inference accounting](inference-accounting.md) for preview, persistence and gateway accounting details.

For v7+ and named tags, the chain verifies `fees = create_devshard_fee + sum(assigned) * fee_per_nonce` with checked arithmetic. Numeric protocol majors below 7 retain legacy chain settlement rules.

Escrow creation, runtime bind and settlement verification share `devshardfees.Resolve`: a zero create fee or per-Start fee means the canonical default of 10,000 or 1,000. New escrows store the effective values; settlement resolves zeros in older escrows by the same rule without rewriting stored state or signed history. Later governance changes do not alter an escrow's fees.

## Deployment and compatibility

Deploy matching chain support before enabling the new host and gateway binaries and permitting their settlements. On chain, the escrow's frozen state-root/protocol tag selects settlement accounting through `UsesAssignedCount`; named tags use the same new rules as v7+. The image release tag is not the protocol tag. Configure and approve the intended protocol tag through the existing release process; the approved-version allowlist remains enforced.

Start new escrows with these binaries. Existing sessions stay on their original binaries and protocol history. Do not continue an earlier v7 prototype escrow whose history lacks Assigned: its old signed roots cannot be backfilled without changing them. Snapshot validation applies the same assignment checks to every restored state and rejects missing counters when nonempty live or sealed inference history reveals the inconsistency. There is no migration that guesses counts from nonce.

Numeric pre-v7 escrows keep Assigned at zero and retain legacy chain accounting. Their zero Assigned values preserve the legacy host-stats hash under the shared schema. Never relabel an existing escrow as v7. Snapshots written by matching binaries and replayed diffs retain the counter; runtime persistence adds no new database column or table. Mixed old/new binaries within an escrow using signed assignment accounting will disagree on state roots after the first Start, so deploy matching hosts and gateways before creating new escrows.

The chain schema also includes the runtime's existing `Validated` (field 7) and `Finished` (field 8) protobuf fields. These counters are covered by the root but do not introduce a new sampling policy.
