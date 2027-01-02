# Inference lifecycle and state-leaning design

Design-decisions summary for two changes: the removal of RevealSeed, and the in-memory and state-root pruning of inference records.

These changes share one underlying observation: once the commit-reveal phase is gone, the chain no longer needs devshard to keep inference state alive past the moment the local validation window closes. We can therefore stop carrying inference records in RAM, stop hashing them into the state root, and rely on epoch-scoped payload retention instead of per-inference payload deletes.

## 1. Remove the RevealSeed phase

### What changes

`MsgRevealSeed`, `state.RevealedSeeds`, `recomputeCompliance`, `penalizeUnrevealedSeeds`, and `allUniqueAddressesRevealed` are removed from devshard's runtime. The `MsgRevealSeed` proto message and its oneof slot are kept on the wire as a deprecated, inert tx so that persisted diffs and stale-binary gossip still decode cleanly. `PhaseFinalizing → PhaseSettlement` becomes deadline-only:

```
deadlinePassed := LatestNonce >= FinalizeNonce + uint64(len(group))
```

The `DeriveSeed` / `ShouldValidate(ownSeed, …)` path is **kept**: each host still picks its own subset of inferences to validate using a locally derived seed. Only the *reveal* half goes away.

### Why this is safe

The reveal path fed two settlement fields on `DevshardSettlementHostStats` — `RequiredValidations` and `CompletedValidations`. These propagate into `DevshardHostEpochStats` on the chain side and are **never read** by any chain code: no slashing, no reward adjustment, no downtime check, no eviction. The chain's slashing logic uses `MissedRequests` (executor failures) and participant status. So the entire commit-reveal cycle was bookkeeping that cost gas on every session and changed nothing observable on chain.

Both fields stay on `HostStats`/`HostStatsProto` and are sent as zero, keeping the wire format bit-identical with `DevshardSettlementHostStats`. No chain code changes.

### Operational consequences

- Coordinated upgrade, not rolling. Mixed binaries in one group diverge on state root and fail to assemble a settlement quorum.
- Sessions are not resumable across the cutover: removing `RevealedSeeds` from the state hash preimage changes the state root, and pre-upgrade persisted snapshots (`storage.SaveSnapshot` from `storage-design.md`) are not forward-compatible. New sessions only.
- Loss of compliance observability: the existing chain query keeps returning `RequiredValidations` / `CompletedValidations` constantly at zero.
- Host-local **validation observability** (outside the state root, exposed on `GET /devshard/stats/shards/{escrow_id}` — prefer the versionless path; legacy `/devshard/{version}/stats/shards/...` is rewritten internally) is populated when signed diffs are applied.

## 2. Drop inference records from RAM and state

### What changes

`Mutable.Inferences` no longer accumulates records for the lifetime of a session. A record is evicted from RAM the moment the host seals that inference (see §4 for the seal triggers). The diff log remains the canonical source of truth, so any record can be rematerialized from disk if a late, post-eviction tx legitimately needs it.

A small, durable per-inference index is maintained for the *only* protocol path that may legitimately fire after eviction: the dedup / verdict update in `applyValidation` for a late `MsgValidation`. This index is a new `inferences` table inside the existing devshard **session storage** (`devshard/storage/`, partitioned by `epoch_id` alongside diffs and signatures — see [storage-design.md](./storage-design.md)). It is host-local bookkeeping derived from the diff log, not part of the state root. Every other apply path resolves a missing record from a 32-byte in-memory commit-hash discriminator (which doubles as the input to the state-root hash) and either continues, rejects, or no-ops without touching disk.

This is delivered in two phases:

- **Phase 0** — host-local. RAM is pruned. The per-inference durable index is added. The state root is **byte-identical** to today, because the same record content is fed into the inference hash via the commit-hash cache. No session-version bump.
- **Phase 1** — chain-coordinated. The inference hash composition is changed so it is computed from a rolling sealed accumulator plus the (now bounded) live set, instead of a full materialization of every record ever issued. Late `MsgValidation` becomes a deterministic reject. Requires a session-version bump and governance allowlisting of the new binary.

### Why this is safe

After an inference reaches a terminal status (`StatusValidated` / `StatusInvalidated` / `StatusTimedOut`), the only remaining protocol use of its in-memory record is `applyValidation`'s late-dedup. Late `MsgValidationVote` is already a silent no-op. Validation throughput is bounded by `ValidationRate`, and post-terminal arrivals are even rarer (gossip catch-up only), so hydrating that one cold-path tx from disk is acceptable.

Phase 0 keeps the state root unchanged by feeding the same `InferenceRecord` bytes (via 32-byte commits) into the same hash composition. Phase 1 changes the composition deliberately, under a new version tag, with the chain treating `rest_hash` as opaque and relying on the 2/3+1 host signature over `state_root` for authenticity.

### Operational consequences

- Steady-state RAM is bounded by the **live** set (in-flight + in-grace), not by the lifetime inference count. State-root recomputation also walks only the live set plus a 32-byte commit per ever-issued id.
- Recovery treats the durable index as derived data: cold start truncates and rebuilds it from the diff log; snapshot-based recovery loads the live set and trusts the index for sealed rows.
- Phase 1 requires a coordinated rollout (binary version v2 plus chain-side allowlist) and pins composition per-binary, not per-session.

### Live-set commitment

The live records that remain in the state root are committed as a sum, not as a list. `liveEntrySum` is the 32-byte encoding of one Ristretto255 point per framed record. Insert adds the point, delete subtracts it, and a replace does both. The same bytes are left alone. The total does not depend on order, so a diff updates one record in constant time.

XOR of `sha256(frame)` is the same commutative shape and a weak commitment. Those digests form a vector space with a public basis. A participant who can choose two variants of each record solves, with about 257 records, which variant to keep so two different sequences share the state root. The work is linear algebra, not a 2^85 search. The point sum keeps the update rule and moves it into a prime-order group, where that subset is a discrete-log problem rather than a linear system.

The commitment is a checksum wherever hosts replay signed diffs. The diffs are the source of truth on those paths, so a weak checksum would not let them accept a different sequence.

It is load-bearing for catch-up from a snapshot. The snapshot carries the records and not the running total. Restore recomputes the sum and accepts the snapshot when it matches the root being caught up to. A malware feeder can supply a snapshot whose inference sequence was fabricated to match that root. Settlement funds do not move: the honest majority still has the signed diffs. The participant who restored the snapshot is bricked, excluded from the devshard, until they catch up again from an honest party.

## 3. Payload retention is epoch-scoped, not per-inference

### What changes

Devshard executor payloads (prompt / response bytes) live in `common/storage/payloads` inside **devshardd**, keyed by `(escrow_id, inference_id, epoch_id)`.

**Single versiond / local dev:** when `PGHOST` is unset, payloads are stored as files under `{data-dir}/payloads` (same policy as `decentralized-api/payloadstorage` on `devshard-0.2.13-v2-r2`).

**Multi versiond / rolling overlap:** shared Postgres is required; see `devshard/docs/storage-design.md` (payload storage section). `(escrow_id, inference_id, epoch_id)`. There is **no** per-inference delete when an inference is sealed. Payloads are reclaimed only when devshardd drops an entire epoch partition on a new block:

```
expiredPayloadEpoch := currentEpoch - 3   // retain last 3 epochs
payloadStore.DropEpoch(expiredPayloadEpoch)
```

Sealing an inference (§4) updates session storage (`InsertSealedInference`) and evicts the live RAM record, but leaves payload bytes in place until the epoch partition is dropped.

Mainnet executor payloads in **decentralized-api** (`decentralized-api/payloadstorage/`) are a separate subsystem with its own epoch `PruneEpoch` / `ManagedStorage` retention policy. It is not coupled to devshard host sealing.

A validator that fetches a payload after the epoch partition has been dropped receives an HTTP 404 from the executor and **skips silently**: no `MsgValidation`, no challenge, no failure record.

### Why this is safe

Validation feedback is invisible to the chain after the RevealSeed removal (§1). A validator that arrives too late to find the payload has no on-chain consequence whether it fails, retries, or skips, so "skip and log" is the cheapest correct behavior. Three epochs of retention is enough for normal validation catch-up; the partition drop is deterministic from the chain epoch counter, not from host-local seal timing.

### Operational consequences

- Payload disk / Postgres pressure scales with epoch throughput, not with per-inference seal timing. Worst-case retention is roughly three chain epochs of executor traffic.
- No proto bumps, no new chain txs, no state-root impact from payload cleanup. Epoch drops run in devshardd on every new block once `currentEpoch >= 4`.

## 4. Seal triggers — when an inference leaves live RAM

The same set of triggers drives in-RAM eviction and the durable sealed index write. They are evaluated inside the state machine while a diff is applied, before the state root is computed, so the signed post-state root commits to every seal. Every replica decides them from the diffs alone.

### Trigger A — terminal status

An applied diff transitions an inference to `StatusValidated`, `StatusInvalidated`, or `StatusTimedOut`. There is no further protocol path that needs the live inference record. Fired by:

- `applyValidation` flipping `Status` from `Finished` / `Challenged` to `Validated` / `Invalidated`,
- `applyTimeout` flipping to `TimedOut`.

### Trigger B — settlement entry

`PhaseFinalizing → PhaseSettlement` transitions (deadline-only after §1). At that point no further `MsgValidation` or `MsgValidationVote` will be accepted by the state machine, and every record still live is drained into the sealed accumulator. How pending and started records are settled there is in [state-machine.md](./state-machine.md#finalization-and-settlement).

### Trigger C — stale-finished grace (temporary)

An inference that finished during the Active phase but was never touched by a validation, challenge, or timeout. It is sealed only when **both** of:

- the nonce gate: the seal nonce is at least the inference id plus `InferenceSealGraceNonces` (pinned at session create from the escrow, which the chain fills from its `DefaultInferenceSealGraceNonces` parameter, 160 by default, or `10 * len(group)` with floor 20 when that is zero; an escrow without a value gets `len(group)` with floor 20), and
- the clock gate: the carried block time of the floor point four blocks behind the floor is at least `InferenceSealGraceSeconds + ExecutionTimeout` after the confirm stamp time (the grace is pinned at session create, default `3600` seconds). The execution timeout keeps a full grace window after the latest legal finish.

The sweep runs every `AutoSealEveryNNonces` applied nonces in the active phase (default 150).

A two-gate is needed because nonce growth is traffic-dependent — at high throughput a nonce-only gate collapses to near-zero wall-clock time, which is unsafe in the face of late validators or challenge-induced voting that may still need the payload to verify. A wall-clock-only gate is unsafe in the opposite direction at low traffic. Both must pass.

**Trigger C is explicitly a temporary measure.** It is the only trigger that seals an inference whose validation outcome is still formally undecided. It is justified today only because the chain does not act on missed validations (§1) and the validation protocol treats every host's verdict as advisory. The intent is to **redesign the validation protocol** so that an inference's live-state retention requirement is bounded by a protocol-visible event (e.g. an explicit "validation window closed" message or an on-chain commitment), at which point Trigger C disappears.

Terminal records (Trigger A) are sealed by the same sweep once the nonce gate clears; they do not wait for the clock gate. The grace values are frozen in `SessionConfig` at session create (from chain `DevshardEscrowParams` via `GetEscrow`), so adjusting governance defaults only affects newly created sessions.

## 5. Cross-cutting consequences

- **Validator behavior on missing payload.** A 404 after the epoch partition was dropped is a skip: no `MsgValidation`. The host releases the lease, so while the id is still owed it comes up again after the 30 s `validationCooldown`. A 404 while the payload should still be stored (the validator's phase is at most one epoch past the escrow's) votes `Valid:false` with reason `executor_payload_unavailable` (classified as `payload_not_found`), unless `DEVSHARD_VALIDATION_VOTE_FALSE_ON_FETCH_FAILURE` is off.
- **Diff replay on recovery.** The diff log is canonical and is replayed on cold start. Every seal is a function of the diffs, so it re-fires at the same nonce on replay.
- **Storage layering.** Three independent retention paths:
  - **devshardd payload storage** (`common/storage/payloads`) — epoch partition drop on new block (`DropEpoch` at `currentEpoch - 3`).
  - **dapi payload storage** (`decentralized-api/payloadstorage/`) — mainnet executor payloads; `ManagedStorage` epoch prune only.
  - **devshard session storage** (`devshard/storage/`) — diffs, signatures, and the sealed `inferences` index. Sealing writes one row to the index and removes the live `Mutable.Inferences` entry from future snapshots; payload bytes are untouched. Epoch-level partition drops in payload storage and `PruneEpoch` in session storage remain the long-tail reclamation path for everything else.
- **Wire compatibility.** No proto field is renumbered, removed, or reinterpreted by §1. §2 Phase 1 is gated by a binary version tag that the chain allowlists; v1 and v2 share the same opaque-`rest_hash` settlement shape, so chain code does not branch on the tag.

## 6. Streamed inference errors become a miss (`MsgErrorMiss`)

A host that returns HTTP 200 `text/event-stream` whose body contains a non-retriable OpenAI error envelope still signs `MsgFinishInference`. `ResponseHash` is the SHA-256 of the serialized SSE events (`SerializedStreamedResponse`). `OutputTokens` on that finish is not part of the miss check: a non-zero usage still verifies. `ServedHash` is the hash of the body the gateway actually held; verification accepts a payload that matches either hash.

Without `MsgErrorMiss`, the record stays `StatusFinished`. The client was shown the host error, the executor was credited `ActualCost`, and the record is eligible for validation.

The gateway starts a miss only when the attempt ended in that terminal error (`TerminalErrorStream`), it holds a signed `MsgFinishInference`, and the payload it would send proves the error (`streamevidence.ProvesErrorMiss` in `devshard/gatewayprotocol/streamevidence`, the same rule `VerifyErrorMiss` applies). A retriable capability error ends as `TerminalCapabilityRefused` and claims no miss. When the payload does not prove the error, the hold on the attempt's Finish is released at once. Without both a signed Finish and a payload that proves the error there is no miss; if the nonce is still open, the ordinary timeout path runs instead. A warmup probe never claims a miss: an unfinished one gets the ordinary timeout vote. A phase transition does not hold a miss back: an attempt that carries an error envelope is never counted as aborted by the phase, and `timeoutSkipReason` looks for a miss claim before any skip reason. An attempt the phase did abort has no error to claim, and its ordinary timeout vote is skipped. A diverged escrow state skips no vote. Content before the error does not by itself suppress the miss.

`VerifyErrorMiss` is local. It accepts only when the record exists and is `StatusStarted` or `StatusFinished`, the finish matches the inference id, escrow, and executor slot, and the proposer signature verifies. A record that is already `StatusFinished` must carry the same `ResponseHash` as the finish. The payload must be non-empty, its SHA-256 must equal the finish `ResponseHash` or `ServedHash`, and `IsTerminalErrorResponse` must accept it. Reject causes are `no_finish_tx`, `sig`, `no_payload`, `hash_mismatch`, and `not_error_body`.

`applyErrorMiss` requires `StatusFinished` and accept votes whose slot-weighted count is greater than `VoteThreshold`. The pending finish stays pinned so Finish and ErrorMiss compose in one diff, Finish first:

```
StatusStarted
  → applyFinishInference → StatusFinished (host Cost += ActualCost; Balance += ReservedCost - ActualCost)
  → applyErrorMiss       → StatusTimedOut (host Cost -= ActualCost; Balance += ActualCost; Missed++)
```

Net ledger: the `ReservedCost` taken at start is returned in full, the executor's host `Cost` is unwound to zero, and the executor takes one `Missed`. `StatusTimedOut` is not in the owed-validation set (`StatusFinished` and `StatusChallenged` only) and is seal-eligible.

The caller still receives `HostApplicationError`. The miss changes accounting, not that response.

Observability: the state machine logs `inference -> timed_out` with `reason=error_miss` at debug level when the miss lands, and the gateway counts its vote actions in `devshard_gateway_timeout_actions_total{kind="error_miss"}`. Rejected verifier votes increment `devshard_gateway_error_miss_verify_rejects_total{cause,completeness}` (`cause` is `no_finish_tx` / `no_payload` / `sig` / `hash_mismatch` / `not_error_body`, `unknown` for a blank cause and `other` for any other cause a verifier returns; `completeness` is `whole` / `partial` / `truncated`, and `unknown` when the claim carried no proof). Alert only on `{cause=hash_mismatch,completeness=whole}`: the gateway offered the complete error stream and the verifier still computed another hash.
