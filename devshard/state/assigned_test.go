package state

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// Test flow:
//  1. Preview, commit and replay two Starts interleaved with service diffs on the current protocol.
//  2. Verify previews, repeated commits and a rejected batch preserve the committed assignment counts.
//  3. Restore the snapshot and height floor, and compare the per-slot counters.
func TestAssignedCountsStartsAcrossServiceNoncesAndTrialApply(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	cfg := testutil.DefaultConfig(3)
	newSM := func() *StateMachine {
		sm, err := NewStateMachine("escrow-1", cfg, group, 10000, user.Address(), signing.NewSecp256k1Verifier(),
			testutil.MustMemoryStore(t, "escrow-1", user.Address(), cfg, group, 10000), WithStateRootAndProtocolVersion(types.DevshardStateRootAndProtocolVersion))
		require.NoError(t, err)
		seedFloor(t, sm, 100, []byte{0xaa})
		return sm
	}
	sm, replay := newSM(), newSM()
	for nonce := uint64(1); nonce <= 10; nonce++ {
		var txs []*types.DevshardTx
		if nonce == 1 || nonce == 4 {
			txs = restamp(t, sm, hosts, "escrow-1", nonce, []*types.DevshardTx{startTx(nonce)})
		}
		before := sm.SnapshotState()
		preview, err := sm.PreviewLocalBestEffort(nonce, txs)
		require.NoError(t, err)
		require.Equal(t, before, sm.SnapshotState(), "trial apply must roll back the counter")
		require.True(t, sm.CommitValidated(preview))
		require.False(t, sm.CommitValidated(preview), "duplicate commit cannot count twice")
		diff := testutil.SignDiffWithRoot(t, user, "escrow-1", nonce, txs, preview.Root)
		_, err = replay.ApplyDiff(diff)
		require.NoError(t, err)
		require.Equal(t, sm.SnapshotState(), replay.SnapshotState())
	}
	st := sm.SnapshotState()
	_, err := sm.ApplyLocal(11, restamp(t, sm, hosts, "escrow-1", 11, []*types.DevshardTx{
		startTx(11),
		txFinish(&types.MsgFinishInference{InferenceId: 999}),
	}))
	require.Error(t, err)
	require.Equal(t, st, sm.SnapshotState(), "a rejected batch rolls back the accepted start")
	require.Equal(t, uint64(2), st.HostStats[1].Assigned, "both real starts route to slot 1")
	require.Zero(t, st.HostStats[0].Assigned)
	require.Zero(t, st.HostStats[2].Assigned)
	roundTrip := types.EscrowStateFromProto(types.EscrowStateToProto(&st))
	require.Equal(t, st.HostStats, roundTrip.HostStats)
	restored := newSM()
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	require.NoError(t, restored.RestoreStateWithFloor(roundTrip, floor))
	require.Equal(t, st.HostStats, restored.SnapshotState().HostStats)
}

// Test flow:
//  1. Validate a current-protocol snapshot with live work but no signed assignments.
//  2. Replace the live work with sealed history and verify missing counts are still rejected.
//  3. Restore a consistent assignment count and verify validation succeeds.
func TestAssignedSnapshotRejectsMissingV7Count(t *testing.T) {
	st := &types.EscrowState{StateRootAndProtocolVersion: "v7", LatestNonce: 7,
		Group: []types.SlotAssignment{{SlotID: 0}}, HostStats: map[uint32]*types.HostStats{0: {}},
		Inferences: map[uint64]*types.InferenceRecord{1: {ExecutorSlot: 0}}}
	require.ErrorContains(t, validateAssignedSnapshot(st), "assigned")
	st.Inferences = nil
	st.SealedAcc = []byte{1}
	require.ErrorContains(t, validateAssignedSnapshot(st), "missing assigned")
	st.HostStats[0].Assigned = 1
	require.NoError(t, validateAssignedSnapshot(st))
}

func TestAssignedSurvivesSealingAndSettlementRestore(t *testing.T) {
	f := newJournalFixture(t)
	newSM := func(t *testing.T) *StateMachine {
		cfg := types.SessionConfig{TokenPrice: 1, VoteThreshold: 1, InferenceSealGraceSeconds: 3600,
			InferenceSealGraceNonces: 6, AutoSealEveryNNonces: 1}
		group := testutil.MakeGroup(f.hosts)
		sm, err := NewStateMachine(journalEscrowID, cfg, group, 1_000_000, f.user.Address(),
			signing.NewSecp256k1Verifier(),
			testutil.MustMemoryStore(t, journalEscrowID, f.user.Address(), cfg, group, 1_000_000),
			WithStateRootAndProtocolVersion("v7"))
		require.NoError(t, err)
		seedFloor(t, sm, 100, []byte{0xaa})
		return sm
	}
	sm := runJournalPaths(t, newSM, f.signDiff, f.script(t), f.hosts, journalEscrowID)
	st := sm.SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	require.Empty(t, st.Inferences, "all records have been sealed")
	var assigned uint64
	for _, hs := range st.HostStats {
		assigned += hs.Assigned
	}
	require.Equal(t, uint64(6), assigned)
	roundTrip := types.EscrowStateFromProto(types.EscrowStateToProto(&st))
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	restored := newSM(t)
	require.NoError(t, restored.RestoreStateWithFloor(roundTrip, floor))
	got, err := restored.ComputeStateRoot()
	require.NoError(t, err)
	want, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, st.HostStats, restored.SnapshotState().HostStats)
}

// Test flow:
//  1. Snapshot two applied Starts and prepare fee mismatches and uint64 boundary cases.
//  2. Restore each snapshot through the public recovery path with its height floor.
//  3. Verify invalid fees and overflow leave the current state unchanged, while exact totals restore successfully.
func TestSnapshotRestoreValidatesInferenceFees(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		mutate   func(*types.EscrowState)
		invalid  bool
		overflow bool
	}{
		{name: "valid"},
		{name: "fee too low", mutate: func(st *types.EscrowState) { st.Fees-- }, invalid: true},
		{name: "fee too high", mutate: func(st *types.EscrowState) { st.Fees++ }, invalid: true},
		{name: "product overflow", mutate: func(st *types.EscrowState) { st.Config.FeePerNonce = 1 << 63; st.Fees = st.Config.CreateDevshardFee }, invalid: true, overflow: true},
		{name: "addition overflow", mutate: func(st *types.EscrowState) {
			st.Config.CreateDevshardFee = math.MaxUint64
			st.Config.FeePerNonce = 1
			st.Fees = 1
		}, invalid: true, overflow: true},
		{name: "largest valid total", mutate: func(st *types.EscrowState) {
			st.Config.CreateDevshardFee = 1
			st.Config.FeePerNonce = math.MaxUint64 / 2
			st.Fees = math.MaxUint64
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			sm, _ := newInferenceAccountingSM(t, 10000, "v7")
			for nonce := uint64(1); nonce <= 2; nonce++ {
				_, err := sm.ApplyLocal(nonce, []*types.DevshardTx{inferenceStart(nonce)})
				require.NoError(t, err)
			}
			before := sm.SnapshotState()
			st := sm.SnapshotState()
			if testCase.mutate != nil {
				testCase.mutate(&st)
			}
			floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, sm.ExportHeightSyncFloor())
			require.NoError(t, err)
			err = sm.RestoreStateWithFloor(&st, floor)
			if testCase.invalid {
				require.ErrorContains(t, err, "fee")
				if testCase.overflow {
					require.ErrorIs(t, err, types.ErrCostOverflow)
				}
				require.Equal(t, before, sm.SnapshotState())
			} else {
				require.NoError(t, err)
				require.Equal(t, st.Fees, sm.SnapshotState().Fees)
			}
		})
	}
}
