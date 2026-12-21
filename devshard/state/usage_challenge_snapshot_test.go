package state

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/storage"
	"devshard/types"
)

func newUsageChallengeReplica(t *testing.T, d *floorDriver, store storage.Storage) *StateMachine {
	t.Helper()
	sm, err := NewStateMachine("escrow-1", d.sm.Config(), testutil.MakeGroup(d.hosts), 1_000_000, d.user.Address(),
		signing.NewSecp256k1Verifier(), store, WithVersion(d.sm.ProtocolVersion()), WithHeaderTimes(headertime.New()))
	require.NoError(t, err)
	return sm
}

func usageChallengeSnapshot(t *testing.T, sm *StateMachine) []byte {
	t.Helper()
	data, err := types.MarshalStateSnapshotProto(sm.ExportState(), sm.ExportCommittedEntries(), sm.ExportSealedNonces(), sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	return data
}

func restoreUsageChallengeSnapshot(t *testing.T, sm *StateMachine, data []byte) {
	t.Helper()
	st, entries, sealed, floorProto, err := types.UnmarshalStateSnapshotProto(data)
	require.NoError(t, err)
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, floorProto)
	require.NoError(t, err)
	require.NoError(t, sm.RestoreStateWithFloor(st, floor))
	require.NoError(t, sm.RestoreCommittedEntries(entries))
	sm.RestoreSealedNonces(sealed)
}

// Test flow:
//  1. Restore a finished record under each session tag.
//  2. Reject votes without an opening and apply the opening without inspecting the tag.
//  3. Replay the persisted opening on a fresh replica and compare the resulting root and record.
func TestUsageChallengeRestoredAdmissionUsesRecordState(t *testing.T) {
	for _, version := range []string{"v6", "v6.1"} {
		t.Run(version, func(t *testing.T) {
			d := newProtocolFloorDriver(t, version)
			d.sm.SetHeaderTimes(headertime.New())
			d.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
			id := startUsageChallengeInference(t, d, d.applyStore)
			d.applyStore(usageChallengeFinish(t, d, id))

			snapshot := usageChallengeSnapshot(t, d.sm)
			restored := newUsageChallengeReplica(t, d, d.sm.inferenceStore)
			restoreUsageChallengeSnapshot(t, restored, snapshot)
			require.Equal(t, version, restored.ProtocolVersion())
			require.Equal(t, d.sm.ExportState(), restored.ExportState())
			rec, live := restored.Inference(id)
			require.True(t, live)
			require.Equal(t, types.StatusFinished, rec.Status)
			require.Positive(t, rec.ActualCost)
			require.False(t, rec.UsageChallenged)
			voter := (rec.ExecutorSlot + 1) % uint32(len(d.hosts))
			vote := signedUsageVote(t, d, id, rec, voter, cpuValid)
			beforeRoot, err := restored.ComputeStateRoot()
			require.NoError(t, err)
			nonce := d.next()
			floor, ok := restored.HeightSyncFloorPointAsOf(nonce)
			require.True(t, ok)
			require.Equal(t, usageChallengeFloorTimeMs, floor.TimeMs)
			for _, tt := range []struct {
				name    string
				tx      *types.DevshardTx
				want    error
				message string
			}{
				{"individual vote", usageVoteTx(id, vote), types.ErrInvalidTransition, "usage challenge requires an open finished inference"},
				{"batch", usageVotesTx(id, false, vote), types.ErrInvalidTransition, "usage challenge requires an open finished inference"},
			} {
				t.Run(tt.name, func(t *testing.T) {
					diff := testutil.SignDiff(t, d.user, "escrow-1", nonce, []*types.DevshardTx{tt.tx})
					_, err := restored.ApplyDiff(diff)
					require.ErrorIs(t, err, tt.want)
					require.ErrorContains(t, err, tt.message)
					_, err = restored.ApplyLocalPersistedRecord(types.DiffRecord{Diff: diff})
					require.ErrorIs(t, err, tt.want)
					require.ErrorContains(t, err, tt.message)
					afterRoot, err := restored.ComputeStateRoot()
					require.NoError(t, err)
					require.Equal(t, beforeRoot, afterRoot)
					require.Equal(t, d.sm.ExportState(), restored.ExportState())
				})
			}
			opening := testutil.SignDiff(t, d.user, "escrow-1", nonce, []*types.DevshardTx{usageChallengeTx(id, streamUnbound)})
			root, err := restored.ApplyDiff(opening)
			require.NoError(t, err)
			opened, found := restored.Inference(id)
			require.True(t, found)
			require.True(t, opened.UsageChallenged)

			replica := newUsageChallengeReplica(t, d, d.sm.inferenceStore)
			restoreUsageChallengeSnapshot(t, replica, snapshot)
			replayedRoot, err := replica.ApplyLocalPersistedRecord(types.DiffRecord{Diff: opening, StateHash: root})
			require.NoError(t, err)
			require.Equal(t, root, replayedRoot)
			replayed, found := replica.Inference(id)
			require.True(t, found)
			require.Equal(t, opened, replayed)
		})
	}
}

// Test flow:
//  1. Process consecutive diffs through the available apply paths.
//  2. Check that the queue seed comes from the snapshot nonce even when the store already contains the later opening.
func TestUsageChallengePreviousDiffRootAcrossApplyPaths(t *testing.T) {
	d := newProtocolFloorDriver(t, "v7")
	d.sm.SetHeaderTimes(headertime.New())
	d.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	for d.next() < storage.DiffPageMaxNonces-2 {
		d.applyStore()
	}
	id := startUsageChallengeInference(t, d, d.applyStore)
	store := d.sm.inferenceStore
	beforeFinish := usageChallengeSnapshot(t, d.sm)
	beforeFinishRoot := append([]byte(nil), d.sm.lastDiffRoot...)
	finish := usageChallengeFinish(t, d, id)
	finishNonce := d.next()
	require.Equal(t, uint64(storage.DiffPageMaxNonces), finishNonce)
	d.applyStore(finish)
	finishRoot, err := d.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.NotEqual(t, beforeFinishRoot, finishRoot)
	finishDiff := testutil.SignDiffWithRoot(t, d.user, "escrow-1", finishNonce, []*types.DevshardTx{finish}, finishRoot)
	afterFinish := usageChallengeSnapshot(t, d.sm)

	open := usageChallengeTx(id, streamUnbound)
	nonce := d.next()
	other := startTxWithTime(nonce, usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	txs := []*types.DevshardTx{other, open}
	wantQueue, err := usageChallengeQueue(finishRoot, id, d.sm.ExportState().Group, finish.GetFinishInference().ExecutorSlot)
	require.NoError(t, err)
	wantRoot, err := d.sm.ApplyLocal(nonce, txs)
	require.NoError(t, err)
	openDiff := testutil.SignDiffWithRoot(t, d.user, "escrow-1", nonce, txs, wantRoot)
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{Diff: openDiff, StateHash: wantRoot}))

	assertApplied := func(t *testing.T, sm *StateMachine) {
		t.Helper()
		rec, ok := sm.Inference(id)
		require.True(t, ok)
		require.Equal(t, wantQueue, rec.UsageChallengeQueue)
		require.Equal(t, usageChallengeFloorTimeMs, rec.UsageChallengeOpenedAtMs)
		root, err := sm.ComputeStateRoot()
		require.NoError(t, err)
		require.Equal(t, wantRoot, root)
		require.Equal(t, wantRoot, sm.lastDiffRoot)
	}
	t.Run("signed diffs applied one at a time", func(t *testing.T) {
		sm := newUsageChallengeReplica(t, d, store)
		restoreUsageChallengeSnapshot(t, sm, beforeFinish)
		_, err := sm.ApplyDiff(finishDiff)
		require.NoError(t, err)
		_, err = sm.ApplyDiff(openDiff)
		require.NoError(t, err)
		assertApplied(t, sm)
	})
	t.Run("batch validation and commit", func(t *testing.T) {
		sm := newUsageChallengeReplica(t, d, store)
		restoreUsageChallengeSnapshot(t, sm, beforeFinish)
		validatedDiffs, err := sm.ValidateDiffs([]types.Diff{finishDiff, openDiff})
		require.NoError(t, err)
		require.Len(t, validatedDiffs, 2)
		require.Equal(t, finishNonce-1, sm.LatestNonce())
		require.Equal(t, beforeFinishRoot, sm.lastDiffRoot)
		require.Equal(t, finishRoot, validatedDiffs[0].Root)
		require.Equal(t, wantRoot, validatedDiffs[1].Root)
		require.True(t, sm.CommitValidated(validatedDiffs[0]))
		require.Equal(t, finishRoot, sm.lastDiffRoot)
		require.True(t, sm.CommitValidated(validatedDiffs[1]))
		assertApplied(t, sm)
	})
	t.Run("preview and commit", func(t *testing.T) {
		sm := newUsageChallengeReplica(t, d, store)
		restoreUsageChallengeSnapshot(t, sm, beforeFinish)
		prefix, err := sm.PreviewLocalBestEffort(finishNonce, finishDiff.Txs)
		require.NoError(t, err)
		require.Equal(t, beforeFinishRoot, sm.lastDiffRoot)
		require.Equal(t, finishRoot, prefix.Root)
		require.True(t, sm.CommitValidated(prefix))
		require.Equal(t, finishRoot, sm.lastDiffRoot)
		preview, err := sm.PreviewLocalBestEffort(nonce, txs)
		require.NoError(t, err)
		require.Equal(t, txs, preview.Applied)
		require.Equal(t, wantRoot, preview.Root)
		require.Equal(t, finishRoot, sm.lastDiffRoot)
		require.True(t, sm.CommitValidated(preview))
		assertApplied(t, sm)
	})
	t.Run("snapshot and rolled-back trials", func(t *testing.T) {
		sm := newUsageChallengeReplica(t, d, store)
		restoreUsageChallengeSnapshot(t, sm, afterFinish)
		require.Equal(t, finishRoot, sm.lastDiffRoot)
		probe, err := sm.ValidateDiff(openDiff)
		require.NoError(t, err)
		require.Equal(t, wantRoot, probe.Root)
		bad := testutil.SignDiffWithRoot(t, d.user, "escrow-1", nonce, txs, []byte("wrong root"))
		_, err = sm.ApplyDiff(bad)
		require.ErrorIs(t, err, types.ErrPostStateRootMismatch)
		require.Equal(t, finishRoot, sm.lastDiffRoot)
		rec, ok := sm.Inference(id)
		require.True(t, ok)
		require.False(t, rec.UsageChallenged)
		require.Empty(t, rec.UsageChallengeQueue)
		_, err = sm.ApplyDiff(openDiff)
		require.NoError(t, err)
		assertApplied(t, sm)
	})
	t.Run("journal replay", func(t *testing.T) {
		for _, fromSnapshot := range []bool{false, true} {
			sm := newUsageChallengeReplica(t, d, store)
			if fromSnapshot {
				restoreUsageChallengeSnapshot(t, sm, beforeFinish)
			}
			require.NoError(t, storage.ReadDiffPages(store, "escrow-1", sm.LatestNonce()+1, nonce, func(page []types.DiffRecord) error {
				for _, rec := range page {
					root, err := sm.ApplyLocalPersistedRecord(rec)
					require.NoError(t, err)
					require.Equal(t, rec.StateHash, root)
					require.Equal(t, root, sm.lastDiffRoot)
				}
				return nil
			}))
			assertApplied(t, sm)
		}
	})
}

// Test flow:
//  1. Restore a snapshot with a stored diff hash.
//  2. Verify which hash supplies the next opening seed.
func TestUsageChallengeRestorePrefersLastDiffHash(t *testing.T) {
	d := newProtocolFloorDriver(t, "v7")
	d.sm.SetHeaderTimes(headertime.New())
	d.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	sealed := startUsageChallengeInference(t, d, d.applyStore)
	d.applyStore(usageChallengeFinish(t, d, sealed))
	id := startUsageChallengeInference(t, d, d.applyStore)
	d.applyStore(usageChallengeFinish(t, d, id))

	prefix, err := d.sm.inferenceStore.GetDiffs("escrow-1", 1, d.sm.LatestNonce())
	require.NoError(t, err)
	require.Len(t, prefix, int(d.sm.LatestNonce()))
	last := prefix[len(prefix)-1]
	require.NoError(t, d.sm.SealInference(sealed))
	snapshotRoot, err := d.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.NotEqual(t, last.StateHash, snapshotRoot)
	require.Equal(t, last.StateHash, d.sm.lastDiffRoot)
	data := usageChallengeSnapshot(t, d.sm)
	withoutHash := last
	withoutHash.StateHash = nil
	transactions := []*types.DevshardTx{usageChallengeTx(id, streamUnbound)}
	nonce := d.next()
	expected, err := d.sm.ApplyLocal(nonce, transactions)
	require.NoError(t, err)
	opening := testutil.SignDiffWithRoot(t, d.user, "escrow-1", nonce, transactions, expected)

	for _, tt := range []struct {
		name  string
		diffs []types.DiffRecord
	}{
		{"complete journal", prefix},
		{"pruned prefix", []types.DiffRecord{last}},
		{"legacy diff without StateHash", append(append([]types.DiffRecord(nil), prefix[:len(prefix)-1]...), withoutHash)},
		{"snapshot floor only", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := testutil.MustMemoryStore(t, "escrow-1", d.user.Address(), d.sm.Config(), testutil.MakeGroup(d.hosts), 1_000_000)
			for _, diff := range tt.diffs {
				require.NoError(t, store.AppendDiff("escrow-1", diff))
			}
			sm := newUsageChallengeReplica(t, d, store)
			restoreUsageChallengeSnapshot(t, sm, data)
			require.Equal(t, last.StateHash, sm.lastDiffRoot)
			before, err := sm.ComputeStateRoot()
			require.NoError(t, err)
			require.Equal(t, snapshotRoot, before)

			record, ok := sm.Inference(id)
			require.True(t, ok)
			want, err := usageChallengeQueue(last.StateHash, id, testutil.MakeGroup(d.hosts), record.ExecutorSlot)
			require.NoError(t, err)
			actual, err := sm.ApplyDiff(opening)
			require.NoError(t, err)
			require.Equal(t, expected, actual)
			opened, ok := sm.Inference(id)
			require.True(t, ok)
			require.Equal(t, want, opened.UsageChallengeQueue)
		})
	}
}

type failUsageChallengeRootRead struct {
	storage.Storage
	err error
}

func (s failUsageChallengeRootRead) DiffStateHash(string, uint64) ([]byte, bool, error) {
	return nil, false, s.err
}

// Test flow:
//  1. Restore a prefix under a nondefault tag with an injected journal error.
//  2. Require the error to propagate before installing the snapshot.
func TestUsageChallengeRestoreReadsDiffHashRegardlessOfTag(t *testing.T) {
	d := newProtocolFloorDriver(t, "v6")
	d.sm.SetHeaderTimes(headertime.New())
	d.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	snapshot := d.sm.ExportState()
	require.Positive(t, snapshot.LatestNonce)
	sm := newUsageChallengeReplica(t, d, failUsageChallengeRootRead{
		Storage: d.sm.inferenceStore,
		err:     errors.New("state hash read failed"),
	})
	require.ErrorContains(t, sm.RestoreStateWithFloor(snapshot, nil), "state hash read failed")
	require.Zero(t, sm.LatestNonce())
	require.Empty(t, sm.lastDiffRoot)
}

// Test flow:
//  1. Restore with an absent hash and with a failed read.
//  2. Check which restore can proceed.
func TestUsageChallengeRestoreDistinguishesReadFailureFromMissingHash(t *testing.T) {
	d := newProtocolFloorDriver(t, "v7")
	d.sm.SetHeaderTimes(headertime.New())
	d.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	readErr := errors.New("state hash read failed")
	sm := newUsageChallengeReplica(t, d, failUsageChallengeRootRead{Storage: d.sm.inferenceStore, err: readErr})
	require.ErrorIs(t, sm.RestoreState(d.sm.ExportState()), readErr)
	require.Zero(t, sm.LatestNonce())
	require.Empty(t, sm.lastDiffRoot)
}

// Test flow:
//  1. Copy a challenged inference through snapshots and accessors.
//  2. Mutate the returned slices and verify the original is intact.
func TestUsageChallengeSnapshotAndRecordCopies(t *testing.T) {
	d := newProtocolFloorDriver(t, "v7")
	d.sm.SetHeaderTimes(headertime.New())
	d.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	id := startUsageChallengeInference(t, d, d.applyStore)
	d.applyStore(usageChallengeFinish(t, d, id))
	d.applyStore(usageChallengeTx(id, streamUnbound))
	opened, found := d.sm.Inference(id)
	require.True(t, found)
	slot := usageVoteSlot(t, d, opened.UsageChallengeQueue[0])
	d.applyStore(usageVoteTx(id, signedUsageVote(t, d, id, opened, slot, cpuVerifier)))
	store := d.sm.inferenceStore
	require.NoError(t, store.SaveSnapshot("escrow-1", d.sm.LatestNonce(), usageChallengeSnapshot(t, d.sm)))
	nonce, data, err := store.LoadSnapshot("escrow-1")
	require.NoError(t, err)
	require.Equal(t, d.sm.LatestNonce(), nonce)
	restored := newUsageChallengeReplica(t, d, store)
	restoreUsageChallengeSnapshot(t, restored, data)
	want, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.NotEmpty(t, want.UsageChallengeQueue)
	require.NotEmpty(t, want.UsageChallengeYields)
	root, err := restored.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, d.sm.lastDiffRoot, root)

	copy1, ok := restored.Inference(id)
	require.True(t, ok)
	_, copy2, ok := restored.SnapshotWithInference(id)
	require.True(t, ok)
	returned, ok := restored.GetInference(id)
	require.True(t, ok)
	exported := restored.ExportAllInferenceRecords()[id]
	for _, rec := range []*types.InferenceRecord{copy1, copy2, &returned, &exported,
		restored.ExportState().Inferences[id], restored.SnapshotState().Inferences[id], restored.SnapshotInferences()[id]} {
		require.Equal(t, want, rec)
		rec.UsageChallengeQueue[0] = "changed"
		rec.UsageChallengeYields[0].Address = "changed"
	}
	got, ok := restored.Inference(id)
	require.True(t, ok)
	require.Equal(t, want, got)
}

// Test flow:
//  1. Seal the finished inference after an ML vote.
//  2. Journal the opening before the ML vote on a separate replica.
//  3. Rebuild both sealed rows and verify the commitment stays stable.
func TestUsageChallengeDoesNotChangeRebuiltSealedRow(t *testing.T) {
	d := newProtocolFloorDriver(t, "v7")
	d.sm.SetHeaderTimes(headertime.New())
	d.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	id := startUsageChallengeInference(t, d, d.applyStore)
	d.applyStore(usageChallengeFinish(t, d, id))
	d.applyStore(validationTx(t, d.hosts, "escrow-1", id, 0, true))
	store := d.sm.inferenceStore
	require.NoError(t, d.sm.SealInference(id))
	sealed, ok, err := store.GetSealedInference("escrow-1", id)
	require.NoError(t, err)
	require.True(t, ok)

	records, err := store.GetDiffs("escrow-1", 1, d.sm.LatestNonce())
	require.NoError(t, err)
	secondStore := testutil.MustMemoryStore(t, "escrow-1", d.user.Address(), d.sm.Config(), testutil.MakeGroup(d.hosts), 1_000_000)
	second := newUsageChallengeReplica(t, d, secondStore)
	for _, rec := range records {
		diff := rec.Diff
		if rec.Nonce == sealed.SealedNonce {
			txs := append([]*types.DevshardTx{usageChallengeTx(id, streamUnbound)}, rec.Txs...)
			diff = testutil.SignDiff(t, d.user, "escrow-1", rec.Nonce, txs)
		}
		root, err := second.ApplyDiff(diff)
		require.NoError(t, err)
		require.NoError(t, secondStore.AppendDiff("escrow-1", types.DiffRecord{Diff: diff, StateHash: root}))
	}
	require.NoError(t, second.SealInference(id))
	for _, sm := range []*StateMachine{d.sm, second} {
		require.NoError(t, sm.RebuildSealedInferenceIndexFromRange(nil, 1, sm.LatestNonce()))
		got, ok, err := sm.inferenceStore.GetSealedInference("escrow-1", id)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, sealed, got)
	}
}
