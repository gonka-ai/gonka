# Inference lifecycle and state-leaning design

Design-decisions summary. The corresponding implementation plans live
in the two companion documents and are not repeated here:

- [remove-reveal-seed.md](./remove-reveal-seed.md) — RevealSeed removal.
- [inferences-pruning.md](./inferences-pruning.md) — in-memory and
  state-root pruning of inference records.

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
  populated when signed diffs are applied; see
  [validation-observability-diff-apply.md](./validation-observability-diff-apply.md).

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

A validator that fetches a payload after the epoch partition has been dropped receives an HTTP 404 from the executor and **skips silently**: no `MsgValidation`, no challenge, no failure record. While the executor should still hold the payload (until the chain is more than one epoch past the escrow's), a 404 is an "invalid" result instead, unless `DEVSHARD_VALIDATION_VOTE_FALSE_ON_FETCH_FAILURE` is set to false.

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
- `applyTimeoutInference` flipping to `TimedOut`.

### Trigger B — settlement entry

`PhaseFinalizing → PhaseSettlement` transitions (deadline-only after
§1). At that point no further `MsgValidation`, `MsgChallenge`, or
`MsgValidationVote` will be accepted by the state machine. The host
seals every inference still in `StatusFinished` or `StatusChallenged`.

### Trigger C — stale-finished grace (temporary)

An inference that finished during the Active phase but was never
touched by a validation, challenge, or timeout. The host seals it
only when **both** of:

- enough nonces have passed since `MsgFinishInference`
  (`InferenceSealGraceNonces`, governance-pinned at session create, default
  `10 * len(group)` with floor 20), and
- enough wall-clock time has passed since the host observed that
  finish (`InferenceSealGraceSeconds`, governance-pinned at session
  create, default `3600` seconds / 1 hour).

A two-gate is needed because nonce growth is traffic-dependent — at
high throughput a nonce-only gate collapses to near-zero wall-clock
time, which is unsafe in the face of late validators or
challenge-induced voting that may still need the payload to verify.
A wall-clock-only gate is unsafe in the opposite direction at low
traffic. Both must pass.

**Trigger C is explicitly a temporary measure.** It is the only
trigger that seals an inference whose validation outcome is still
formally undecided. It is justified today only because the chain
does not act on missed validations (§1) and the validation protocol
treats every host's verdict as advisory. The intent is to **redesign
the validation protocol** so that an inference's live-state retention
requirement is bounded by a protocol-visible event (e.g. an explicit
"validation window closed" message or an on-chain commitment), at
which point Trigger C disappears.

Under v2 composition, **Trigger A** waits only for the nonce gate before sealing post-terminal inferences (delayed seal after terminal); the clock gate applies to Finished ones. The grace values are frozen in
`SessionConfig` at session create (from chain `DevshardEscrowParams`
via `GetEscrow`) and do not feed into the state root, so adjusting
governance defaults only affects newly created sessions.

### On-demand validation

The escrow owner can ask any host except the executor to validate a Finished answer, sampled or not (`SessionService.RequestValidation`). The host answers `TAKEN` or the rule that refuses it, and a taken validation runs through the same queue and publishes the same `MsgValidation` as a sampled one. State rules, signed bytes and roots do not change.

| Answer | Meaning |
|---|---|
| `TAKEN` | Queued. This promises an attempt, not a result; the result appears in the host's mempool. The same call sent again answers `ALREADY_VALIDATED` while the attempt runs and `CANNOT_VALIDATE` once it has ended without a verdict, and never counts toward the limit a second time |
| `NOT_FINISHED` | Not live here, or not Finished: still running, vote open, resolved or sealed |
| `OWN_ANSWER` | One of this address's slots executed it |
| `ALREADY_VALIDATED` | This address has validated it, or is validating it now. Also the answer to a repeated call whose first reply was lost |
| `TOO_LATE` | The state clock is past `max(ConfirmedAt, StartedAt) + ExecutionTimeout + InferenceSealGraceSeconds/2`, the session is not Active, or fewer than 32 nonces are left before the active limit |
| `CANNOT_VALIDATE` | This host cannot judge this answer: it took the validation earlier and the attempt ended without a verdict, or its own sampled validation found that the answer cannot be compared |
| `UNAVAILABLE` | The host does not validate, is stopping, has requests disabled or has a full queue |
| `NO_CREDIT` | No validation credit for the model, the model is not served here, or the answer is a video and the host is validating another one |
| `QUOTA` | This host's share of the limit is used up, see [attacks.md](attacks.md), "On-demand validation" |

A "valid" result adds valid weight and leaves the record Finished, so another host can be asked about the same answer. An "invalid" result moves it to Challenged and the usual vote decides. Two cases are treated more carefully than in a sampled validation, see [attacks.md](attacks.md), "On-demand validation".

**A vote that opens after a valid majority.** Opening a vote does not count the tallies. If "valid" weight is already above `VoteThreshold` when the "invalid" result arrives, the record stays Challenged until one more host votes. With the threshold at half of the slots, that vote closes it as Validated whichever way it goes. If no host is left to vote, the record stays Challenged until the final drain and the executor stays paid.

## 5. Cross-cutting consequences

- **Validator behavior on missing payload.** While the payload is still due, a 404 from the executor is an "invalid" result by default (§3). After that it is mapped to a sentinel skip both at the validator side and at the host's `validateAsync` loop, so the host produces no `MsgValidation` and the validator does not retry the same id.
- **Diff replay on recovery.** The diff log is canonical and is
  replayed on cold start. Tier A and B seals naturally re-fire on
  the same terminal transitions and settlement entry. Tier C's
  bookkeeping is host-local and not persisted, so inferences that
  finished before a snapshot are not Tier-C-eligible after recovery
  from that snapshot — Tier A, Tier B, and the epoch partition drop
  remain the backstops.
- **Storage layering.** Four independent retention paths:
  - **devshardd payload storage** (`common/storage/payloads`) — epoch
    partition drop on new block (`DropEpoch` at `currentEpoch - 3`).
  - **dapi payload storage** (`decentralized-api/payloadstorage/`) —
    mainnet executor payloads; `ManagedStorage` epoch prune only.
  - **devshard session storage** (`devshard/storage/`) — diffs,
    signatures, and the sealed `inferences` index. Sealing writes
    one row to the index and removes the live `Mutable.Inferences`
    entry from future snapshots; payload bytes are untouched.
  - **devshardd videos** (`<data-dir>/videos`) — files on the replica that
    made them, removed 24 hours after the last change of their job
    ([video-generation.md](./video-generation.md)).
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

The gateway starts a miss only when the attempt saw that terminal
error (`errorTerminal`) and it holds a signed `MsgFinishInference`.
A retriable capability error does not set `errorTerminal`. An error
stream with no finish artifact is logged as `error_miss_skipped`
(`no_finish_artifact`) and is not a miss; if the nonce is still open,
the ordinary timeout path runs instead. A probe, a phase-transition
abort, or an escrow-state block also skips the vote. Content before
the error does not by itself suppress the miss.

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
`not_error_body`; `completeness` is `cancelled` / `drift` /
`truncated`). Alert only on `{cause=hash_mismatch,completeness=drift}`.

## 7. A refused request finishes at zero cost

A request that no host can run is not the executor's fault: an image the model cannot decode, a prompt over the context length, a malformed body. An executor without a finish for it would be charged a miss at the execution timeout.

The executor signs a finish with zero input and output tokens in three cases:

- **Its ML node refused the request.** The whole stored response is an error object with `code` 400 or 422 and no choices, as a JSON body or as a stream. Tokens the error body reports are ignored. Any other code (401, 404, 429, 5xx) is the host's own failure and still leaves no finish, except in the next case.
- **The engine of its ML node failed on a request with files**, a picture, a clip or audio: an ML node answered with a 5xx other than 502, 503 or 504, no other node served the request, and there is still time. An engine can answer 500 for a file it cannot decode, so the executor cannot tell a bad file from a bad node. The host stores one fixed error object with code 500 and never the engine's text. 502, 503 and 504 are what the ML node's proxy sends when it has no engine to ask. They stay a miss, like a refused connection, a timeout, a stream that breaks off, a 500 inside a 200 answer and any 5xx on a text request.
- **The request fails a check every host makes** before the ML node is called: the body does not parse as a chat request, its `model` is not the one the inference is signed for, `stop_token_ids` holds an id outside the model's vocabulary, or a message part links to media ([attacks.md](./attacks.md#media-links-in-a-request)). The host answers with the same 400 error body and asks no ML node. When the vocabulary size is unknown the check cannot be made, and the execution fails.

The executor makes these checks on the canonical prompt, which is the form it stores and validators read. A key that is escaped or given twice in the raw body therefore means the same to both.

The wire format, the state root and settlement do not change, and the user gets the whole reservation back. The refusal is stored and hashed as the single error object, also when the ML node sent it as a stream. `IsTerminalErrorResponse` accepts only a streamed body, so a refusal cannot become `MsgErrorMiss` (§6). A stream that carried content before the error is no refusal and can still become a miss.

vLLM 0.25.1 sends the 400 inside the stream for what its engine checks only once the stream is open, such as a `logit_bias` id outside the vocabulary or a structured-output request its grammar backend rejects. A prompt over the context length fails before the stream opens.

A validator that samples a refusal or an engine failure repeats the request instead of comparing logprobs:

| What the validator finds | Vote |
| --- | --- |
| The finish claims any tokens | invalid |
| Its own check refuses the request, or its ML node answers 400 or 422 | valid |
| The finish is an engine failure, the request has files, and the engine of its own ML node fails too | valid |
| Its ML node generates an answer | invalid |
| Its ML node fails in another way, also with an error inside a 200 or a stream that breaks off | none, the validation is retried |

The vote's log line carries `validation_reason`: `refusal_claims_tokens`, `refused_request_is_servable`, or `linked_media_was_served` for an answer to a request with a media link.

The replay is the body the executor's ML node got, without a forced `stream` and without enforced tokens, because a request can be refused for exactly those fields.

The gateway and every host of a group run one version, so executor and validators always apply the same checks. A build without the engine-failure case votes invalid on such a finish without asking its ML node when it votes on payload faults, so the two must not run under one version name.

An engine failure costs the executor nothing unless a validator samples it. A sampled one is invalid when a majority of the group can serve the request, even if the executor's node failed only for a moment.

A video request has rules of its own: every failure is a finish at zero cost, and validators check the tokens it claims, with the reason `false_video_claim`, and one step of the video on their own ML node, which gives a valid vote or none, and an invalid one when the executor does not open its video ([video-generation.md](./video-generation.md)).

## 8. A restarted executor rebuilds a lost finish

A signed finish waits in the executor's memory until a diff carries it. A restart loses it, while the response stays in payload storage.

An execution-timeout vote challenges the executor once, with no payload and no diffs, and reads the mempool of that one answer. The executor therefore rebuilds the finish before it answers. The stored prompt must match the inference's prompt hash; the response hash, the served hash and the tokens come from the stored bytes, so they are those of the lost finish. The model does not run. The voter checks the finish like any other, rejects the timeout and returns the finish to the user, who sequences it.

- It works the same for chats and videos. A stored video failure or engine failure (§7) gives its finish at zero cost.
- It also works while the executor has not applied the `MsgConfirmStart` of the inference, because the voter checks the finish against its own record.
- With nothing stored the answer has no finish and the timeout stands. The same holds when storage fails three reads in a row or the rebuild takes longer than a minute.
- A challenge does not wait for a run that a request with the prompt started, because that run may take as long as the model needs.

[attacks.md](./attacks.md#challenges-that-make-a-host-read-storage) states how much storage work a peer can cause.
