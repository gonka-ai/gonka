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

func TestAssignedCountsStartsAcrossServiceNoncesAndTrialApply(t *testing.T) {
	for _, version := range []string{"v6", "v7"} {
		t.Run(version, func(t *testing.T) {
			hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
			user := testutil.MustGenerateKey(t)
			group := testutil.MakeGroup(hosts)
			cfg := testutil.DefaultConfig(3)
			newSM := func() *StateMachine {
				sm, err := NewStateMachine("escrow-1", cfg, group, 10000, user.Address(), signing.NewSecp256k1Verifier(),
					testutil.MustMemoryStore(t, "escrow-1", user.Address(), cfg, group, 10000), WithStateRootAndProtocolVersion(version))
				require.NoError(t, err)
				if types.StartRequiresFloor(version) {
					seedFloor(t, sm, 100, []byte{0xaa})
				}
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
			want := uint64(0)
			if version == "v7" {
				want = 2
			}
			require.Equal(t, want, st.HostStats[1].Assigned, "both real starts route to slot 1")
			require.Zero(t, st.HostStats[0].Assigned)
			require.Zero(t, st.HostStats[2].Assigned)
			roundTrip := types.EscrowStateFromProto(types.EscrowStateToProto(&st))
			require.Equal(t, st.HostStats, roundTrip.HostStats)
			restored := newSM()
			floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, sm.ExportHeightSyncFloor())
			require.NoError(t, err)
			require.NoError(t, restored.RestoreStateWithFloor(roundTrip, floor))
			require.Equal(t, st.HostStats, restored.SnapshotState().HostStats)
		})
	}
}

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
//  1. Put a slot's assigned count one below the uint64 bound, then on it.
//  2. Apply a start that routes to that slot.
//  3. Assert the first start counts up to the bound and the second is refused, naming the slot.
func TestAssignedCountStopsAtTheUint64Bound(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(3)
	for _, testCase := range []struct {
		assigned uint64
		refused  bool
	}{{math.MaxUint64 - 1, false}, {math.MaxUint64, true}} {
		machine, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), signing.NewSecp256k1Verifier(),
			testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000), WithStateRootAndProtocolVersion("v7"))
		require.NoError(t, err)
		seedFloor(t, machine, 100, []byte{0xaa})
		machine.state.HostStats[1].Assigned = testCase.assigned

		_, err = machine.ApplyLocal(1, restamp(t, machine, hosts, "escrow-1", 1, []*types.DevshardTx{startTx(1)}))

		if testCase.refused {
			require.ErrorContains(t, err, "assigned inference count overflow for slot 1")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, uint64(math.MaxUint64), machine.SnapshotState().HostStats[1].Assigned)
	}
}
