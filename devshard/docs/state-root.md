# State root, sealing and the mismatch report

Edge cases of the commitment computed by `devshard/state`. Every byte described here is consensus: a change needs a new protocol version and a matching change on the chain side, which recomputes the root at settlement.

## Root layout

```
state_root       = sha256(host_stats_hash || fees_be || rest_hash || version_hash || phase_byte)
host_stats_hash  = sha256(proto(host stats sorted by slot id))
rest_hash        = sha256(balance_be || inferences_hash || warm_keys_hash || height_sync_hash)
inferences_hash  = sha256(sealed_acc || live_inferences_hash)
version_hash     = sha256(protocol version tag)
warm_keys_hash   = sha256 over slots in ascending order of slot_id_be(4) || len_be(4) || address
```

`fees_be` and `balance_be` are 8-byte big-endian. `phase_byte` is 0x00 active, 0x01 finalizing, 0x02 settlement; the chain fixes it to 0x02 and so rejects any earlier state. Every component has a fixed length, so the concatenation needs no length prefixes. A component of variable length would.

Test: `ComputeStateRoot_Deterministic`, `ComputeHostStatsHash_GoldenValueWithValidated`, `Phase_StateRootDiffersPerPhase`.

## What an inference entry contains

`marshalInferenceEntry` is the canonical protobuf of one record. It includes the wall-clock `StartedAt` and `ConfirmedAt`, which the legacy timeout mode reads, and the stamp heights and hashes. It must never include `StartedAtTimeMs` or `ConfirmedAtTimeMs`: they stay in the live record for the seal and drain clocks, and leaving them out keeps replicas whose header maps differ on the same root. A record decoded from an entry therefore has no stamp times, so clocks read the live record or the floor, not a decoded entry.

Test: `CanonicalInferenceEntryOmitsHeaderTimes`, `V7_CanonicalInferenceEntryOmitsStampTimes`, `StateRootIgnoresHeaderMapDifferences`.

## Live set

`live_inferences_hash` is the sum, in the Ristretto255 group, of one point per live record: the entry framed as protowire tag 1, varint length, bytes, then hashed to the curve with RFC 9380 `ristretto255_XMD:SHA-512`. The domain separation tag `liveSetDST` is part of consensus. An empty set is the identity, 32 zero bytes. The reason for a group sum rather than an XOR of hashes is in [inference-lifecycle.md](./inference-lifecycle.md#live-set-commitment).

The sum is kept as a point (`liveEntrySum`) and updated when an entry in `committedEntries` is inserted, replaced or removed, so computing a root hashes no records. Two rules follow:

- A record and its bytes in `committedEntries` change together. Every apply that writes `Inferences` must update or delete the entry.
- Only ids written by the current apply are re-checked (`checkTouchedLiveCommittedLocked`: present in both maps or neither, and bytes equal). Edit records only inside an apply. The full key-set audit (`auditLiveCommittedLocked`) runs on restore; it catches an id swap that keeps the sizes equal.

`applyCommittedMapDiffLocked` adds and subtracts only entries whose bytes differ. `rebuildCommittedEntriesLocked` is the recovery path and recomputes the total from the new map.

`RestoreCommittedEntries` re-marshals every live id over the snapshot's blobs and audits the key sets before touching the sum. On a mismatch it returns an error and leaves what `RestoreStateWithFloor` built. With an empty snapshot map it rebuilds from the records; if that rebuild cannot cover every live id the machine is dirty and the caller must discard it.

Test: `LiveSumRejectsXORCollision`, `ExpandMessageXMD_RFC9380SHA256`, `LiveSumFoldsOnlyChangedEntries`, `LiveHashJournalRejectsEqualSizeCommittedSwap`, `RestoreCommittedEntriesRejectsKeyMismatch`.

## Sealing

Sealing folds a record into the accumulator, `sha256(acc || seal_nonce_be || inference_id_be || entry)`, removes it from `Inferences` and `committedEntries` together, and remembers its seal nonce in `sealedNonces`. When a record may seal is specified in [inference-lifecycle.md](./inference-lifecycle.md#4-seal-triggers--when-an-inference-leaves-live-ram).

The sweep (`autoSealLocked`) runs inside apply, before the root, in the active phase only, in ascending id order. It may read only journaled state, so that every replica seals at the same nonce and a replay re-fires it. Only `Finished`, `Validated`, `Invalidated` and `TimedOut` records are eligible; pending, started and challenged ones are still in flight. Settlement uses the drain instead ([state-machine.md](./state-machine.md#finalization-and-settlement)).

The store write that accompanies a seal is observability only. In the auto-seal sweep a failed write is logged and does not fail the apply, while the settlement drain returns the error. The write happens after the record is already folded, so a failed write cannot leave a record live without its entry.

Test: `SealInference_PreservesRootAndBlocksDuplicateID`, `SealInferenceObsFailureKeepsLiveSetConsistent`, `AutoSeal_FinishedClockGateIncludesExecutionTimeout`.

## The sealed-inference index

The `inferences` rows written at seal, and on challenge, feed the API. They are outside the state root. A rebuild takes the sealed ids and seal nonces from the state machine's seal set and the live rows from its live records; the diffs only fill in the contents of sealed rows.

- `FillSealedInferenceIndexGaps` inserts a bare row for a sealed id that has no row and is not live. It never deletes or overwrites. It snapshots the seal set under the lock and does the storage work without it; an id sealed after the snapshot writes its own row. It counts the gaps before allocating the rows, because the seal set can be in the millions and gaps are usually zero.
- `RebuildSealedInferenceIndexFromDiffs` and `...FromRange` wipe and reload the escrow's rows. The fold over the journal finishes before the wipe, so a failed read leaves the old rows. It runs without `sm.mu` (apply needs the write lock and the walk covers the whole journal), using only the group, config and immutable slot maps. Inside the observability repair gate, pass the underlying store so that the wipe bypasses the live-write queue. The reload is a bulk insert, not an upsert, because the wipe left nothing to conflict with.
- The fold mirrors the apply rules for validations, including the weight of a first-phase validation that lands after a challenge opened. It resolves challenge status only; host stats and refunds stay on the live apply path. A change to the validation rules in apply must be made in `foldInferenceRecordsInto` too.

Test: `FillSealedInferenceIndexGaps_PreservesRichRow`, `RebuildSealedInferenceIndexFromDiffs_RestoresRichAndDropsStale`, `FoldInferenceRecords_LateValidationOnChallengedMatchesLive`.

The nonces from `ExportSealedNonces` mean something only for ids that are no longer live: a live id seals again at its own nonce. `RestoreSealedNonces` replaces the seal set with the map it is given, so the caller passes the complete set; `RebuildSealedInferenceIndex` adds rows only for ids in that set. `ExportAllInferenceRecords` prefers the live record over a stored snapshot of the same id.

## Reporting a root mismatch

A `post_state_root` mismatch rolls the diff back and returns `RootDivergenceError`, which carries every input of the host's root, and logs a diagnostic while the state machine still holds the rejected view. `rootComponentsLocked` keeps the component hashes so the report does not walk the live set again. The response carries at most `rootInputInferenceCap` (8) inference rows; larger sets are represented by the inferences hash and the counts. The gateway compares them with `DiffRootInputs` to name the input that diverged. The error text keeps the `post_state_root` mismatch phrase, which callers match, including through HTTP wrapping (`IsPostStateRootMismatchError`). A new root input must be added to `RootInputs` and `DiffRootInputs`.

Test: `RootDivergenceErrorUnwrapsToMismatch`, `DiffRootInputsNamesTheHeightSyncField`, `IsPostStateRootMismatchError_WrappedHTTPMessage`.

`ExportRootInputs(nonce)` labels the current components with the nonce passed in, the one the caller is comparing, not with `LatestNonce`.
