# Inference lifecycle and state-leaning design

Design-decisions summary for two changes: the removal of RevealSeed, and the in-memory and state-root pruning of inference records.

These changes share one underlying observation: once the commit-reveal
phase is gone, the chain no longer needs devshard to keep inference
state alive past the moment the local validation window closes. We can
therefore stop carrying inference records in RAM, stop hashing them
into the state root, and rely on epoch-scoped payload retention instead
of per-inference payload deletes.

## 1. Remove the RevealSeed phase

### What changes

`MsgRevealSeed`, `state.RevealedSeeds`, `recomputeCompliance`,
`penalizeUnrevealedSeeds`, and `allUniqueAddressesRevealed` are
removed from devshard's runtime. The `MsgRevealSeed` proto message
and its oneof slot are kept on the wire as a deprecated, inert tx so
that persisted diffs and stale-binary gossip still decode cleanly.
`PhaseFinalizing → PhaseSettlement` becomes deadline-only:

```
deadlinePassed := LatestNonce >= FinalizeNonce + uint64(len(group))
```

The `DeriveSeed` / `ShouldValidate(ownSeed, …)` path is **kept**: each
host still picks its own subset of inferences to validate using a
locally derived seed. Only the *reveal* half goes away.

### Why this is safe

The reveal path fed two settlement fields on
`DevshardSettlementHostStats` — `RequiredValidations` and
`CompletedValidations`. These propagate into `DevshardHostEpochStats`
on the chain side and are **never read** by any chain code: no
slashing, no reward adjustment, no downtime check, no eviction. The
chain's slashing logic uses `MissedRequests` (executor failures) and
participant status. So the entire commit-reveal cycle was bookkeeping
that cost gas on every session and changed nothing observable
on chain.

Both fields stay on `HostStats`/`HostStatsProto` and are sent as
zero, keeping the wire format bit-identical with
`DevshardSettlementHostStats`. No chain code changes.

### Operational consequences

- Coordinated upgrade, not rolling. Mixed binaries in one group
  diverge on state root and fail to assemble a settlement quorum.
- Sessions are not resumable across the cutover: removing
  `RevealedSeeds` from the state hash preimage changes the state
  root, and pre-upgrade persisted snapshots
  (`storage.SaveSnapshot` from `storage-design.md`) are not
  forward-compatible. New sessions only.
- Loss of compliance observability: the existing chain query keeps
  returning `RequiredValidations` / `CompletedValidations` constantly
  at zero.
- Host-local **validation observability** (outside the state root, exposed
  on `GET /devshard/stats/shards/{escrow_id}` — prefer the versionless path;
  legacy `/devshard/{version}/stats/shards/...` is rewritten internally) is
  populated when signed diffs are applied.

## 2. Drop inference records from RAM and state

### What changes

`Mutable.Inferences` no longer accumulates records for the lifetime of
a session. A record is evicted from RAM the moment the host seals that
inference (see §4 for the seal triggers). The diff log remains the
canonical source of truth, so any record can be rematerialized from disk
if a late, post-eviction tx legitimately needs it.

A small, durable per-inference index is maintained for the *only*
protocol path that may legitimately fire after eviction: the dedup /
verdict update in `applyValidation` for a late `MsgValidation`. This
index is a new `inferences` table inside the existing devshard
**session storage** (`devshard/storage/`, partitioned by `epoch_id`
alongside diffs and signatures — see
[storage-design.md](./storage-design.md)). It is host-local
bookkeeping derived from the diff log, not part of the state root.
Every other apply path resolves a missing record from a 32-byte
in-memory commit-hash discriminator (which doubles as the input to
the state-root hash) and either continues, rejects, or no-ops
without touching disk.

This is delivered in two phases:

- **Phase 0** — host-local. RAM is pruned. The per-inference durable
  index is added. The state root is **byte-identical** to today,
  because the same record content is fed into the inference hash via
  the commit-hash cache. No session-version bump.
- **Phase 1** — chain-coordinated. The inference hash composition is
  changed so it is computed from a rolling sealed accumulator plus
  the (now bounded) live set, instead of a full materialization of
  every record ever issued. Late `MsgValidation` becomes a
  deterministic reject. Requires a session-version bump and
  governance allowlisting of the new binary.

### Why this is safe

After an inference reaches a terminal status
(`StatusValidated` / `StatusInvalidated` / `StatusTimedOut`), the
only remaining protocol use of its in-memory record is `applyValidation`'s
late-dedup. Late `MsgValidationVote` is already a silent no-op.
Validation throughput is bounded by `ValidationRate`, and
post-terminal arrivals are even rarer (gossip catch-up only), so
hydrating that one cold-path tx from disk is acceptable.

Phase 0 keeps the state root unchanged by feeding the same
`InferenceRecord` bytes (via 32-byte commits) into the same hash
composition. Phase 1 changes the composition deliberately, under a
new version tag, with the chain treating `rest_hash` as opaque and
relying on the 2/3+1 host signature over `state_root` for
authenticity.

### Operational consequences

- Steady-state RAM is bounded by the **live** set (in-flight +
  in-grace), not by the lifetime inference count. State-root
  recomputation also walks only the live set plus a 32-byte commit
  per ever-issued id.
- Recovery treats the durable index as derived data: cold start
  truncates and rebuilds it from the diff log; snapshot-based recovery
  loads the live set and trusts the index for sealed rows.
- Phase 1 requires a coordinated rollout (binary version v2 plus
  chain-side allowlist) and pins composition per-binary, not
  per-session.

### Live-set commitment

The live records that remain in the state root are committed as a sum, not as a list. `liveEntrySum` is the 32-byte encoding of one Ristretto255 point per framed record. Insert adds the point, delete subtracts it, and a replace does both. The same bytes are left alone. The total does not depend on order, so a diff updates one record in constant time.

XOR of `sha256(frame)` is the same commutative shape and a weak commitment. Those digests form a vector space with a public basis. A participant who can choose two variants of each record solves, with about 257 records, which variant to keep so two different sequences share the state root. The work is linear algebra, not a 2^85 search. The point sum keeps the update rule and moves it into a prime-order group, where that subset is a discrete-log problem rather than a linear system.

The commitment is a checksum wherever hosts replay signed diffs. The diffs are the source of truth on those paths, so a weak checksum would not let them accept a different sequence.

It is load-bearing for catch-up from a snapshot. The snapshot carries the records and not the running total. Restore recomputes the sum and accepts the snapshot when it matches the root being caught up to. A malware feeder can supply a snapshot whose inference sequence was fabricated to match that root. Settlement funds do not move: the honest majority still has the signed diffs. The participant who restored the snapshot is bricked, excluded from the devshard, until they catch up again from an honest party.

## 3. Payload retention is epoch-scoped, not per-inference

### What changes

Devshard executor payloads (prompt / response bytes) live in
`common/storage/payloads` inside **devshardd**, keyed by
`(escrow_id, inference_id, epoch_id)`.

**Single versiond / local dev:** when `PGHOST` is unset, payloads are stored as
files under `{data-dir}/payloads` (same policy as `decentralized-api/payloadstorage`
on `devshard-0.2.13-v2-r2`).

**Multi versiond / rolling overlap:** shared Postgres is required; see
`devshard/docs/storage-design.md` (payload storage section).
`(escrow_id, inference_id, epoch_id)`. There is **no** per-inference
delete when an inference is sealed. Payloads are reclaimed only when
devshardd drops an entire epoch partition on a new block:

```
expiredPayloadEpoch := currentEpoch - 3   // retain last 3 epochs
payloadStore.DropEpoch(expiredPayloadEpoch)
```

Sealing an inference (§4) updates session storage (`InsertSealedInference`)
and evicts the live RAM record, but leaves payload bytes in place until
the epoch partition is dropped.

Mainnet executor payloads in **decentralized-api**
(`decentralized-api/payloadstorage/`) are a separate subsystem with its
own epoch `PruneEpoch` / `ManagedStorage` retention policy. It is not
coupled to devshard host sealing.

A validator that fetches a payload after the epoch partition has been
dropped receives an HTTP 404 from the executor and **skips silently**:
no `MsgValidation`, no challenge, no failure record. See [Payload check](#payload-check) for how a CPU verifier handles a missing body.

### Why this is safe

Validation feedback is invisible to the chain after the RevealSeed
removal (§1). A validator that arrives too late to find the payload
has no on-chain consequence whether it fails, retries, or skips, so
"skip and log" is the cheapest correct behavior. Three epochs of
retention is enough for normal validation catch-up; the partition drop
is deterministic from the chain epoch counter, not from host-local
seal timing.

### Operational consequences

- Payload disk / Postgres pressure scales with epoch throughput, not
  with per-inference seal timing. Worst-case retention is roughly
  three chain epochs of executor traffic.
- No proto bumps, no new chain txs, no state-root impact from payload
  cleanup. Epoch drops run in devshardd on every new block once
  `currentEpoch >= 4`.

## 4. Seal triggers — when an inference leaves live RAM

The same set of triggers drives in-RAM eviction and the durable sealed
index write. They are evaluated inside the state machine (`autoSealLocked`
during `ApplyDiff`) and persisted by the host in `applyAndPersist` after
the diff has been applied.

### Trigger A — terminal status

An applied diff transitions an inference to
`StatusValidated`, `StatusInvalidated`, or `StatusTimedOut`. There is
no further protocol path that needs the live inference record. Fired by:

- `applyValidation` flipping `Status` from `Finished` / `Challenged`
  to `Validated` / `Invalidated`,
- an applied CPU usage challenge batch making a `Finished` inference terminal, with sealing still subject to the nonce gate,
- `applyTimeoutInference` flipping to `TimedOut`.

### Trigger B — settlement entry

`PhaseFinalizing → PhaseSettlement` transitions (deadline-only after
§1). At that point no further `MsgValidation`, `MsgChallenge`, or
`MsgValidationVote` will be accepted by the state machine. The host
seals every inference still in `StatusFinished` or `StatusChallenged`.

See [CPU challenge states](#cpu-challenge-states) for the effect on an open dispute.

### Trigger C — stale-finished grace (temporary)

The active-phase sweep can seal a `Finished` record even with a CPU dispute open. It requires both gates.

- The sweep nonce must reach the inference ID plus `InferenceSealGraceNonces` (default `10 * len(group)` with a floor of 20). A late Finish does not restart this interval.
- The carried state clock must be known and reach the confirmation time plus `ExecutionTimeout` and `InferenceSealGraceSeconds` (default grace 3600 seconds). Missing confirmation time prevents this sweep from sealing the record.

A two-gate is needed because nonce growth is traffic-dependent — at high throughput a nonce-only gate collapses to near-zero elapsed time on the carried state clock, which is unsafe in the face of late validators or challenge-induced voting that may still need the payload to verify. A gate based only on the carried state clock is unsafe in the opposite direction at low traffic. Both must pass.

**Trigger C is explicitly a temporary measure.** It is the only
trigger that seals an inference whose validation outcome is still
formally undecided. It is justified today only because the chain
does not act on missed validations (§1) and the validation protocol
treats every host's verdict as advisory. The intent is to **redesign
the validation protocol** so that an inference's live-state retention
requirement is bounded by a protocol-visible event (e.g. an explicit
"validation window closed" message or an on-chain commitment), at
which point Trigger C disappears.

For **Trigger A**, a terminal record passes the same nonce gate and skips the clock gate. The grace values are frozen in `SessionConfig` at session create (from chain `DevshardEscrowParams` via `GetEscrow`) and do not feed into the state root, so adjusting governance defaults only affects newly created sessions.

## 5. Cross-cutting consequences

- **Validator behavior on missing payload.** A 404 after the epoch
  partition was dropped is a skip: no `MsgValidation`. The host
  releases the lease, so while the id is still owed it comes up again
  after the 30 s `validationCooldown`. A 404 while the payload should
  still be stored (the validator's phase is at most one epoch past the
  escrow's) votes `Valid:false` with reason
  `executor_payload_unavailable` (classified as `payload_not_found`),
  unless `DEVSHARD_VALIDATION_VOTE_FALSE_ON_FETCH_FAILURE` is off.
- **Diff replay on recovery.** The diff log is canonical and is
  replayed on cold start. Tier A and B seals naturally re-fire on
  the same terminal transitions and settlement entry. Tier C's
  bookkeeping is host-local and not persisted, so inferences that
  finished before a snapshot are not Tier-C-eligible after recovery
  from that snapshot — Tier A, Tier B, and the epoch partition drop
  remain the backstops.
- **Storage layering.** Three independent retention paths:
  - **devshardd payload storage** (`common/storage/payloads`) — epoch
    partition drop on new block (`DropEpoch` at `currentEpoch - 3`).
  - **dapi payload storage** (`decentralized-api/payloadstorage/`) —
    mainnet executor payloads; `ManagedStorage` epoch prune only.
  - **devshard session storage** (`devshard/storage/`) — diffs,
    signatures, and the sealed `inferences` index. Sealing writes
    one row to the index and removes the live `Mutable.Inferences`
    entry from future snapshots; payload bytes are untouched.
  Epoch-level partition drops in payload storage and `PruneEpoch` in
  session storage remain the long-tail reclamation path for everything
  else.
- **Wire compatibility.** No proto field is renumbered, removed, or
  reinterpreted by §1. §2 Phase 1 is gated by a binary
  version tag that the chain allowlists; v1 and v2 share the same
  opaque-`rest_hash` settlement shape, so chain code does not branch
  on the tag.

## 6. Streamed inference errors become a miss (`MsgErrorMiss`)

A host that returns HTTP 200 `text/event-stream` whose body contains a
non-retriable OpenAI error envelope still signs `MsgFinishInference`.
`ResponseHash` is the SHA-256 of the serialized SSE events
(`SerializedStreamedResponse`). `OutputTokens` on that finish is not
part of the miss check: a non-zero usage still verifies. `ServedHash`
is the hash of the body the gateway actually held; verification
accepts a payload that matches either hash.

Without `MsgErrorMiss`, the record stays `StatusFinished`. The client
was shown the host error, the executor was credited `ActualCost`, and
the record is eligible for validation.

The gateway starts a miss only when the attempt saw that terminal error (`errorTerminal`), it holds a signed `MsgFinishInference`, and the payload it would send proves the error (`streamevidence.ProvesErrorMiss` in `devshard/gatewayprotocol/streamevidence`, the rule `VerifyErrorMiss` applies and both gateways share). A retriable capability error does not set `errorTerminal`. An error stream with no finish artifact is logged as `error_miss_skipped` (`no_finish_artifact`), and one whose payload does not prove the error as `error_miss_skipped` (`no_error_proof`); in both cases the hold on the attempt's Finish is released at once. Neither is a miss; if the nonce is still open, the ordinary timeout path runs instead. A probe, a phase-transition abort, or an escrow-state block also skips the vote. Content before the error does not by itself suppress the miss.

`VerifyErrorMiss` is local. It accepts only when the record exists and
is `StatusStarted` or `StatusFinished`, the finish matches the
inference id, escrow, and executor slot, and the proposer signature
verifies. A record that is already `StatusFinished` must carry the
same `ResponseHash` as the finish. The payload must be non-empty, its
SHA-256 must equal the finish `ResponseHash` or `ServedHash`, and
`IsTerminalErrorResponse` must accept it. Reject causes are
`no_finish_tx`, `sig`, `no_payload`, `hash_mismatch`, and
`not_error_body`.

`applyErrorMiss` requires `StatusFinished` and accept votes whose
slot-weighted count is greater than `VoteThreshold`. The pending
finish stays pinned so Finish and ErrorMiss compose in one diff,
Finish first:

```
StatusStarted
  → applyFinishInference → StatusFinished (host Cost += ActualCost; Balance += ReservedCost - ActualCost)
  → applyErrorMiss       → StatusTimedOut (host Cost -= ActualCost; Balance += ActualCost; Missed++)
```

Net ledger: the `ReservedCost` taken at start is returned in full, the
executor's host `Cost` is unwound to zero, and the executor takes one
`Missed`. `StatusTimedOut` is not in the owed-validation set
(`StatusFinished` and `StatusChallenged` only) and is seal-eligible.

The caller still receives `hostApplicationError`. The miss changes
accounting, not that response.

Observability: stage `error_miss` (`inference_id`/`nonce`, `host`,
`error_type`, `error_code`, `response_hash`, `votes`, `accepted`)
and `devshard_inference_timeouts_total{reason="error"}` when the miss
lands. Rejected verifier votes increment
`devshard_gateway_error_miss_verify_rejects_total{cause,completeness}`
(`cause` is `no_finish_tx` / `no_payload` / `sig` / `hash_mismatch` /
`not_error_body`, `unknown` for a blank cause and `other` for any
other cause a verifier returns; `completeness` is `cancelled` / `drift` /
`truncated`). Alert only on `{cause=hash_mismatch,completeness=drift}`.

## 7. CPU usage challenges

An executor is paid for the token counts it signs in `MsgFinishInference`, up to the reservation. The gateway can dispute a Finish based on the received stream and [byte bounds](#token-count-verification). CPU verifiers, hosts of the escrow other than the executor, settle the dispute. They inspect the executor's stored body and count its tokens on the CPU of their own MLNode, without running the model.

A dispute can cost the executor its payment when the body is unavailable, fails verification, lacks logprob positions for choice 0 (except for a terminal error with both token counts zero), or shows an inflated claim. CPU checks establish upper bounds on usage. Sampled ML replay can check output similarity and look for inflated counts when replay usage is available.

The gateway pairs the committed Finish with the facts from the attempt on the same nonce, in either order. The attempt reports those facts even if the race has already ended. If dispatch returns no reply after a receipt, the attempt still reports its facts for a late Finish. A Finish can also arrive before the stream ends. In that case the attempt can report a cut when it hits the [streaming backstop](../cmd/gateway/docs/race.md#escalation).

### Opening a dispute

```mermaid
flowchart TD
    Start["Attempt and committed Finish"] --> Receipt{"Receipt and no PoC abort?"}
    Receipt -->|No| Skip["Skip"]
    Receipt -->|Yes| Error{"Executor error bound to Finish?"}
    Error -->|Yes| Miss["Leave to error-miss path"]
    Error -->|No| Reason{"Opening reason found?"}
    Reason -->|No| Skip
    Reason -->|Yes| Gate{"Opening gates pass?"}
    Gate -->|No| Skip
    Gate -->|Yes| Zero{"EMPTY_STREAM with zero output?"}
    Zero -->|Yes| PoC{"PoC ruled out and still eligible?"}
    PoC -->|No or unknown| Skip
    PoC -->|Yes| Queue["Queue opening"]
    Zero -->|No| Queue
```

The gateway tests the [opening reasons](#token-count-verification) in order.

A hash can match either `ResponseHash` or `ServedHash`. A cut stream may have no comparable hash. An unmeasured stream cannot establish emptiness. An attempt in a profile that counts empty answers as token burns uses positive stream completion usage to rule out `EMPTY_STREAM`.

Race scoring samples generation at launch and report time under the configured PoC mode. The dispute decision reads generation directly after catch-up and again at completion, even in off mode. A receipted attempt that starts outside generation and ends during generation skips the dispute unless the nonce has an applied or ready Finish or the attempt has a classified stream error. Measuring a partial tail on a failed dispatch preserves the original score.

For an empty stream with zero declared output tokens, the phase observer waits for two successful phase reads that started after the attempt ended. A start of epoch or confirmation PoC generation observed after the attempt started explains the empty stream. Otherwise the observer checks the executor's generating flag in the open PoC challenge query. It retries query errors on its poll interval. If the check times out or the observer is unavailable, the gateway skips the opening. It also checks the record again before queuing the transaction.

Every reason requires an Active v7 session, a live `Finished` record with no applied ML vote or prior CPU opening, and at least one eligible verifier. The gateway needs a live schedule lane, a vote hold, and room for another diff under the [nonce and fee limits](../cmd/gateway/docs/gateway-timeouts.md#nonce-and-fee-limits). The state machine needs a known floor time and the previous diff's state root to apply the opening. The gateway holds the transaction while the floor time is unknown.

An escrow created before the gateway upgrades to v7 stays below v7. The gateway stores its own version route in every escrow it creates and opens that escrow's session at the stored version, so an upgraded gateway keeps running v6 sessions with v7 code. A host runs a separate `versiond` child per approved version, and its v6 child does not know `MsgUsageChallenge`: it rejects the diff with the opening and every later diff of that session. In a session below v7 the gateway skips the opening with outcome `version_unsupported`, and the state machine rejects the transaction. A host needs no such check, since each child serves only sessions of its own version.

`MsgUsageChallenge` carries the inference ID and reason. The gateway stages it after the Finish commits and orders it before pending ML votes. The composer can defer those votes for one diff when the attempt already supplies a reason, an eligible verifier exists, and the lane, session and floor allow opening without waiting for the PoC check.

The state machine checks the reason code and record state when it applies the opening. It has no opening deadline measured from the Finish. A gateway can therefore open a dispute after the executor goes offline. The opening carries no stream evidence. Verifiers inspect the executor's stored body, which cannot establish what bytes reached the gateway.

### Verifier admission and messages

The public verifier queue uses the state root committed by the previous diff and the inference ID. Recovery reads `DiffStateHash` for the latest nonce and uses the snapshot's `LastDiffRoot` when the journal lacks that hash. A failed read or disagreement between the two roots fails recovery. When neither source provides a root, the state machine reconstructs it from the restored state.

The queue selects addresses by slot weight. It uses the hash of the derived seed and ID modulo the remaining sorted slot count, then removes all slots of the selected address. It uses the same hash for each draw and selects up to four distinct addresses in a deterministic order (`devshard/state/validation.go`, `usageChallengeQueue` and `maxUsageChallengeVerifiers`). The gateway asks them in turn. If one reports a violation or the queue runs out, the whole eligible group can vote (`devshard/state/usage_challenge_step.go`, `NextUsageChallengeStep`). All slots of the executor's address are excluded from both stages.

Openings, ordinary votes and batches require an active session and cannot share a diff with finalization. The ML-closed history batch is exempt. The opening records the carried floor time. That time starts the first verifier's window. Each next window starts where the previous one ends, including an early yield. Until the group is admitted, an address whose mark has passed can still answer unless it already signed a yield. A late assigned reply received after group admission goes into the group batch at ordinary slot weight.

The gateway sends an owner-authorized peer `VerifyUsageChallenge` RPC with a signed envelope. The call can carry catch-up diffs and earlier RPC failure reports. The receiver bounds both lists before decoding them. The call uses the same peer weight as `VerifyTimeout` and `VerifyErrorMiss`. A reported `Unimplemented` or `InvalidArgument` can advance the queue if the reported floor point is recoverable from the applied prefix. A report for nonce N requires the opening nonce < N ≤ the current nonce and a floor time at N at or after the reported verifier’s mark. Individual requests and votes carry only preceding failures, in queue order. The gateway reports these failures without a verifier signature, and they carry no vote weight. A report without a recoverable point cannot shorten a window.

The sequence shows a check that reaches the group. See [Gateway timeouts](../cmd/gateway/docs/gateway-timeouts.md#cpu-usage-challenges) for the windows, retries and batch submission rule.

```mermaid
sequenceDiagram
    participant E as Executor
    participant G as Gateway
    participant S as Session state
    participant C as Assigned verifier
    participant P as Eligible group
    E-->>G: Signed Finish
    G->>S: Apply MsgFinishInference
    Note over G,S: Match attempt facts to Finish and select reason
    G->>S: Apply MsgUsageChallenge in a later diff
    S-->>G: Queue and opening floor time
    G->>C: VerifyUsageChallenge
    C->>E: GetPayload
    E-->>C: Stored payload and signature
    Note over C: Verify body and check token counts
    C-->>G: Signed VIOLATION
    G->>S: Apply MsgUsageChallengeVote
    G->>P: VerifyUsageChallenge in parallel
    P-->>G: Signed CPU answers
    G->>S: Apply MsgUsageChallengeVotes
```

### CPU challenge states

The labels show the CPU stage within an inference record. The record remains `Finished` during both stages. See [Collusion in a CPU usage challenge](attacks.md#collusion-in-a-cpu-usage-challenge) for a verifier that sides with the executor.

```mermaid
stateDiagram-v2
    state "Finished" as Finish
    state "Finished with assigned checks" as Assigned
    state "Finished with group checks" as Group
    state "CPU closed, charge kept" as Kept
    state "Invalidated, charge refunded" as Refunded
    state "CPU closed by ML" as ML
    state "Sealed, charge kept" as Sealed
    [*] --> Finish: Apply Finish
    Finish --> Assigned: Apply opening
    Assigned --> Assigned: Verifier yields and queue continues
    Assigned --> Group: VIOLATION or queue exhausted
    Assigned --> Kept: VALID or INCONCLUSIVE_RECORD
    Group --> Kept: Batch at or below threshold
    Group --> Refunded: Batch above threshold
    Assigned --> ML: ML vote applies first
    Group --> ML: ML vote applies first
    Assigned --> Sealed: Seal before decision
    Group --> Sealed: Seal before decision
```

A signed `INCONCLUSIVE_VERIFIER` yields at the current floor. If an RPC failure already advanced that verifier, the signed yield keeps the earlier time. Only the group can invalidate on CPU evidence. A batch needs a signed answer and rejects duplicate addresses and reports that also carry a vote from the same address. See [Host signature verification](signature-verification.md#2-the-preimage-layer).

Once the group's invalidation is committed, the gateway removes the reply it cached for that inference. An identical request can still resume a live stream or use another cached reply. Otherwise it starts a new race if admitted. See [Removing an entry](../cmd/gateway/api/README.md#removing-an-entry).

### Payload check

The verifier uses the ML validation payload retrieval path on the CPU. It fetches the stored prompt and response, verifies the executor signature and the prompt, response and served-view hashes, then checks the response for logprob positions in choice 0. CPU checks run outside the [ML validation credit budget](validation-credits.md). The payload read cap scales with the declared output count up to 512 MiB. See [Payload fetch timing](../cmd/gateway/docs/gateway-timeouts.md#payload-fetch-timing).

| Evidence or result | Verifier result |
|---|---|
| Verified response with logprob positions in choice 0 | Continue to [Token-count verification](#token-count-verification). |
| Verified response without those positions | `VIOLATION` / `EMPTY_STREAM`, except for the terminal-error case below |
| Both Finish counts zero and the error-miss predicate recognizes a terminal error, even with malformed choice data. A positive token count disables this exception. | `INCONCLUSIVE_RECORD` / `TERMINAL_ERROR` |
| Signature or hash mismatch, or malformed payload outside the verified terminal-error exception | `VIOLATION` / `HASH_MISMATCH` or `MALFORMED_PAYLOAD` |
| Executor-attributed temporary availability failure, including a repeated rate limit, still unresolved at the check cutoff | `VIOLATION` / `PAYLOAD_UNAVAILABLE` at the cutoff |
| Oversized payload or `GetPayload` reports not found within the epoch window | `VIOLATION` / `PAYLOAD_UNAVAILABLE` immediately |
| `GetPayload` reports not found and the verifier's phase is more than one epoch past the requested epoch | `INCONCLUSIVE_RECORD` / `PAYLOAD_EXPIRED` |
| The reply reserve starts without a verdict | `INCONCLUSIVE_VERIFIER` with the last [classified failure](#verifier-counts-and-answers). The default is `VERIFIER_FETCH` when no failure has been classified. |

The executor stores payloads by phase epoch. Its phase advances at PoC start, while the roster epoch advances when the new validators take over. A lookup also checks the next partition to cover that gap. A not-found reply within the epoch window establishes a final missing-payload fault. A peer-readiness timeout can also count as a retryable availability fault after that window. The [payload retention](#3-payload-retention-is-epoch-scoped-not-per-inference) lasts longer than the access window. Once the executor knows its current roster epoch, new `Attach` calls and unbound `GetPayload` calls are limited to escrows from that epoch and the previous one.

The verifier retries executor-attributed availability failures until the check cutoff, then signs `PAYLOAD_UNAVAILABLE` if the latest fetch still establishes that the executor has not served the payload. A successful retry checks the retrieved evidence in the usual way. A cutoff during payload retrieval can retain an earlier executor refusal or rate limit, including one from a completed attempt in the same check. A verifier-side failure supersedes earlier availability evidence. Conclusive signature, hash, malformed-body, not-found and size results remain final as soon as they are established, including at the cutoff. A check admitted with only the reply reserve left can sign `VERIFIER_FETCH` without fetching. An expired outer RPC context returns no answer to the caller. See [Host-side CPU challenge checks](../cmd/gateway/docs/configuration.md#host-side-cpu-challenge-checks) for the setting that controls attribution.

The verifier stores its signed answer before returning it. Repeated polls reuse the [stored reply](storage-design.md#cpu-usage-challenge-replies) while it is retained, including after a restart.

### Token-count verification

#### Gateway byte bounds

The gateway measures choice 0 on each attempt's stream. A non-streaming winner can use the folded reply instead after a successful write. The dispatch adapter reads request terms from the prepared upstream body and supplies the comparison. The shared `user` session runs the comparison when it has both the stream facts and the signed Finish, in time to [order an opening before pending ML votes](#opening-a-dispute) when the opening gates pass. It takes the first applicable reason in this table. It leaves a proved error bound to the Finish to the error-miss path and skips the byte checks for other proved errors.

| Opening reason | Gateway observation |
|---|---|
| `EMPTY_STREAM` | The stream measurement succeeded, neither `delta` nor `message` carried anything renderable for choice 0, and the attempt has no tokens-burned exemption. |
| `STREAM_UNBOUND` | No received hash matches the Finish. |
| `UNMEASURED` | A hash matches and the gateway lost data needed for measurement, for example to an incomplete SSE event, a decode error or a size limit. |
| `OUTPUT_ABOVE_BYTES` | The measurement succeeded, the upstream request had `stream: true`, and signed output exceeds the positive output bound below. |
| `INPUT_ABOVE_BYTES` | The measurement succeeded, the model has an allowance, the request is text-only, and signed input exceeds the input bound below. |

| Term or bound | Value |
|---|---|
| Answer bytes | UTF-8 bytes of content, reasoning (`reasoning_content` if `reasoning` is empty), function names and arguments. The gateway measures the [chunks sent to a streaming client or the folded reply](../cmd/gateway/engine/README.md#classification-and-reassembly), including the bytes of arguments sent as an object. |
| Tool markup | `named calls × ToolCallHeader + top-level keys in string arguments × ArgumentHeader`. The gateway tracks calls by index up to the fold limit (`filters.MaxIndexedElements`, currently 256). Exceeding it loses the measurement. |
| Stop bytes | Byte length of the longest request `stop` string, or zero. |
| Output bound | `2 × (answer bytes + ServiceTokens + stop bytes + tool markup)`, capped by the inference record's `MaxTokens` when positive. Without a model allowance, only a positive effective `max_tokens` limits the output claim. |
| Input bound | `2 × (InputLength + PromptTemplate)`. `InputLength` is the normalized request body's byte length saved in the inference record. |

Text tokens contribute at least one byte once a character is complete. For the input bound, message content must be a string, null or a list of text parts. An assistant message with a call may omit content. A complete bound stream with counts within the applicable bounds can still carry inflated usage. See [Token allowances for a new model](upgrade.md#token-allowances-for-a-new-model) for the epoch snapshot and built-in defaults. If both attempts to read the model's allowance from the chain fail when a routing session opens, [`readEscrowUsageAllowance`](../cmd/gateway/app/devshards_sessions.go) returns an empty allowance even for a model in the built-in table. See [Usage challenges](../cmd/gateway/docs/observability.md#usage-challenges) for the warning and trigger fields.

#### Verifier counts and answers

Assigned and group verifiers run the same checks for every opening reason. The executor checks the signed request with `VerifyPayloadForSession` before signing a receipt. A non-empty `logit_bias` or `bad_words`, any `allowed_token_ids` or `truncate_prompt_tokens`, or `include_reasoning: false` causes a refusal. Verifiers repeat that check on a refusal claim. Execution, sampled ML replay and CPU counting use the signed values of these fields.

After payload verification, the verifier follows these steps.

1. Apply the terminal error rule in [Payload check](#payload-check). Reconstruct choice 0 from the stored completion's `message` or from each SSE event's `delta` or `message`. When both are present in an event, count the visible content, reasoning and tool calls once if they agree. By default, a difference gives `VIOLATION` / `MALFORMED_PAYLOAD`. With fetch blame disabled it gives `INCONCLUSIVE_VERIFIER` / `FETCH_BLAME_DISABLED`. The same rule applies to a negative tool call index or a non-string `function.arguments` value such as an object. The verifier applies no separate limit on the number of calls. Count logprob positions and apply the empty-answer rule.
2. Compare signed output with the position count, then with the effective output cap. Reject a claim more than three tokens above the positions or above a positive cap. The three-token slack also applies in ML validation. Read `max_tokens` first, then `max_completion_tokens`, with the executor's 5,000-token default when neither supplies a number. Require the arguments of every tool call before the last to form a complete JSON object.
3. Read the epoch's model allowance. Concurrent checks share a read for the same epoch and model. The allowance resolver keeps each successful result across epoch changes and can retry a failed read. If the read succeeds but the model has no allowance, the verifier skips render and keeps the result of the preceding checks. Sampled ML validation can still check both usage claims.
4. For eligible output, render the history with an empty assistant turn, then with the reconstructed turn. Send both requests to `POST /v1/chat/completions/render` on the verifier's MLNode. Check that each `token_ids` array contains only unsigned 64-bit integers. Count the IDs in each reply and subtract the empty count, with a floor of zero. Compare signed output with the output render bound below.
5. For a text-only request, render the prompt and compare signed input with the input render bound below. The verifier renders each request with the model's chat template and tokenizer on the CPU, without generating tokens or running the model on the GPU.

```mermaid
flowchart TD
    Body["Verified body"] --> Early["Check positions, cap and earlier calls"]
    Early -->|Early verdict| Sign["Sign and store reply"]
    Early -->|Continue| Plan["Load allowance and plan renders"]
    Plan -->|Output eligible| Output["Render empty and full turns"]
    Plan -->|Skip output| Input{"Input render planned?"}
    Output -->|Continue| Input
    Output -->|Violation| Sign
    Input -->|Yes| Prompt["Render prompt and check input"]
    Input -->|No| Verdict["Choose verdict"]
    Prompt --> Verdict
    Verdict --> Sign
    Plan -->|Lookup error| Failure["Handle verifier failure"]
    Output -->|Render error| Failure
    Prompt -->|Render error| Failure
    Failure -->|Retry| Early
    Failure -->|Inconclusive| Sign
```

| Check | Bound |
|---|---|
| Output render | `max(0, min_tokens) + 2 × rendered output + ServiceTokens + stop bytes + (tool calls × ToolCallHeader)`. If the request has tools and the answer has no call, add one `ToolCallHeader` and the byte length of the longest function name in the request. For `finish_reason: length`, subtract up to three trailing logprob positions without visible text from the claim before comparing. Any visible text ends that run of positions, even in an event without logprobs. A cut can leave an unfinished UTF-8 character. |
| Input render | `rendered input + InputSpread`. |

The verifier drops streaming settings, generation limits and `logprobs_mode` from the render copy. For the output pair it disables the generation prompt and clears `continue_final_message`. If the model has a `ThinkingKwarg`, the verifier sets it to `true` for the prompt, and for the output pair if the stored answer includes reasoning. It treats missing or null `chat_template_kwargs` as an empty object and preserves an explicitly set option or any other non-object value. Without the option, an ML node that does not reason by default would drop the reasoning of earlier turns from its count.

For the output pair, the verifier acquires one MLNode lease and shares up to 10 seconds across acquisition and both requests. Prompt render has its own lease and budget. The node's proxy can choose a different vLLM process for each HTTP request. Each render response has a 32 MiB read cap. The verifier attempts to release each acquired lease once even after cancellation, with up to five seconds on a separate context. It [logs a release failure](../cmd/gateway/docs/observability.md#usage-challenges) and keeps the check result.

The output multiplier of two gives room for different token splits. Synthetic answers that split 25% of multibyte tokens into bytes gave claim-to-render ratios of 1.76–1.94. At 50% the ratios were 2.49–2.66. Bytewise guided JSON gave 2.67–3.08. The verifier skips output render for requests with any of these constraints.

- `response_format.type` is `json_object`, `json_schema` or `structural_tag`.
- `structured_outputs.json_object` is `true`, or `structured_outputs` has a non-null `json`, `regex`, `choice`, `grammar` or `structural_tag` field.
- `tool_choice` is `required` or names a function.

The earlier checks and eligible input render still apply. See [Usage challenges](../cmd/gateway/docs/observability.md#usage-challenges) for measuring how often sampled answers approach the bounds.

Tool parsers can buffer an unfinished object, number or nullable string. The generated tokens then contribute to the claim even when the parser omits the argument. DeepSeek-V4 can close the JSON after dropping the unfinished argument and report `tool_calls` both for a cut and for a complete call.

The verifier can repair an open string in the last call only when the top-level property's `type` is `"string"` or a type array containing `"string"` and no other type except `"null"`. A union with another type or an `anyOf` alone does not qualify. To match the partial JSON parser, the verifier drops a dangling backslash and checks for incomplete `\u`, `\U` and `\x` escapes in that order. It preserves trailing string whitespace and the spelling and order of completed fields, then closes the string and its object. It checks that the result parses as JSON because vLLM parses the arguments before applying the template. This changes only the render copy. An ineligible or failed repair of an incomplete last call leaves the output check inconclusive when output render applies and the other checks pass.

A parser serves nothing of a call until its name is complete. An answer cut before that has counted tokens and no tool call. The bound for a request with tools therefore leaves room for the markup and the name of one call.

| Check result | Signed answer |
|---|---|
| A position, cap or input claim exceeds its bound, output without tool calls exceeds its render bound, or an earlier tool call lacks a complete JSON object for its arguments | `VIOLATION` / `USAGE_INFLATED` |
| Output with tool calls exceeds its render bound, or a request eligible for output render has a last call the verifier cannot prepare, and the other checks pass | `INCONCLUSIVE_RECORD` / `TRUNCATED_TOOL_ARGUMENT`. The record remains marked and eligible for sampled ML validation. |
| The verifier has no MLNode client, its node returns the missing-route HTTP 404 (`detail: "Not Found"` without an error object) or the disabled scale-out HTTP 403 (`PermissionDeniedError` with the vLLM scale-out message), or a successful capacity poll found no node serving the model | Immediate `INCONCLUSIVE_VERIFIER` / `NO_RENDER`. A failed or unsupported capacity poll still permits a lease attempt. |
| A retryable failure occurs | Retry within the [verifier window](../cmd/gateway/docs/gateway-timeouts.md#payload-fetch-timing), reusing the verified body. If the window runs out, sign `INCONCLUSIVE_VERIFIER` with the last classified reason below. |
| All applicable checks pass and no exception above applies | `VALID` |

| Retryable failure | Reason |
|---|---|
| The chain allowance read failed. | `ALLOWANCE_UNAVAILABLE` |
| The node manager reported no free node during acquisition (`ErrNoNodesAvailable` or gRPC `ResourceExhausted`). | `RENDER_BUSY` |
| The node manager was unavailable during acquisition (`ErrUnavailable` or gRPC `Unavailable`). | `RENDER_UNAVAILABLE` |
| HTTP 403 or 404 matched none of the recognized replies. | `RENDER_AMBIGUOUS` |
| Other acquisition or render failure, including a timeout during the operation, transport or read error, HTTP 404 rejecting the model (`NotFoundError` with `param: "model"`), other HTTP errors such as 502 or 503, oversized body, invalid JSON or invalid `token_ids`. | `RENDER_FAILED` |

Running out of time before a new acquisition begins preserves the last classified failure. See [Usage challenges](../cmd/gateway/docs/observability.md#usage-challenges) for the warnings and recovery steps.

For `USAGE_INFLATED`, signed `deviation` is the claim minus the measured count or effective output cap, whichever tripped the check. It uses the full claim even when the render comparison discounts trailing positions. For incomplete earlier arguments the baseline is zero. The difference saturates at the largest signed 64-bit integer. An input claim of 109 against a render count of 12 and `InputSpread` of 96 is one token above the bound and has `deviation` of 97. The vote counts as a violation. Its weight and the amount returned on invalidation are independent of `deviation`.

See [CPU challenge states](#cpu-challenge-states) for assigned yields and closure, and [Batch and payment](../cmd/gateway/docs/gateway-timeouts.md#batch-and-payment) for how group votes can return the charge to escrow.

### ML closure and signed history

An applied `MsgValidation` shows that v7's own ML validation has taken up the record. The network trusts that validation more than the CPU check, so the CPU check stops instead of running a second check of the same record next to it. Only the CPU dispute ends. The ML path does not change: a positive vote adds its weight and leaves the record `Finished`, and a negative vote from any other validator still moves it to `Challenged`, where `VoteThreshold` decides. As on v7's own ML path, the state machine cannot tell whether the sender was sampled: each host samples with its own secret seed, and v7 no longer reveals the seeds ([Remove the RevealSeed phase](#1-remove-the-revealseed-phase)). See [Collusion in a CPU usage challenge](attacks.md#collusion-in-a-cpu-usage-challenge).

The first applied `MsgValidation` closes an open CPU dispute. A positive ML result leaves the record `Finished`. A negative one follows the usual ML path to `Challenged`. The gateway cancels CPU collection and queues any signed answers already collected in a `MsgUsageChallengeVotes` batch with `closed_by_ml` set. The batch authenticates the answers and records history while the record is live. Before a temporary session closes, the gateway tries to send pending history (`devshard/user/usage_challenge_lifecycle.go`, `FlushUsageChallengeHistory`). A fresh active diff carrying history consumes a nonce and its fee. History preserves the ML verdict and the executor payment. Already applied CPU answers stay in their signed diffs.
