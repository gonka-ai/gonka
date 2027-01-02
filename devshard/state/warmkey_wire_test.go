package state

import (
	"testing"

	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
	"github.com/stretchr/testify/require"
)

func TestBindingTransactionsRequireCheckpointIntegration(t *testing.T) {
	for _, tx := range []*types.DevshardTx{testutil.WarmKeyBindTx(0, "warm", 1), testutil.WarmKeyRevokeTx(0, "warm", 1)} {
		sm, _, _, _ := heightFixture(t)
		_, err := sm.ApplyLocalPersisted(1, []*types.DevshardTx{tx})
		require.Error(t, err)
		require.Empty(t, sm.WarmKeyHistory())
		require.Zero(t, sm.LatestNonce())
	}
}

func TestRestoreRejectsInvalidWarmHistoryBeforeInstallingSnapshot(t *testing.T) {
	sm, _, _, fresh := heightFixture(t)
	height, err := sm.BuildMainnetHeightTx(t.Context())
	require.NoError(t, err)
	_, err = sm.ApplyLocal(1, []*types.DevshardTx{height})
	require.NoError(t, err)
	st := sm.SnapshotState()
	warm := testutil.MustGenerateKey(t).Address()
	b := signing.WarmKeyBinding{Addr: warm, GrantID: 1, FromNonce: 1}
	for _, entries := range [][]signing.WarmKeyBinding{
		{b, b},
		{{Addr: warm, FromNonce: 2, GrantID: 1}},
		{{Addr: warm, FromNonce: 1, GrantID: 0}},
		{{Addr: warm, FromNonce: 1, GrantID: 1, RevokedAtNonce: 2}},
		make([]signing.WarmKeyBinding, signing.MaxBindingsPerSlot+1),
	} {
		target := fresh()
		st.WarmKeyHistory = signing.WarmKeyHistory{0: entries}
		err := target.RestoreState(&st)
		if len(entries) > signing.MaxBindingsPerSlot {
			require.ErrorIs(t, err, signing.ErrWarmKeyLimit)
		} else {
			require.ErrorIs(t, err, types.ErrInvalidWarmKeyEntry)
		}
		require.Zero(t, target.LatestNonce())
		require.Empty(t, target.WarmKeyHistory())
	}
	st.WarmKeyHistory = signing.WarmKeyHistory{0: {b}}
	target := fresh()
	require.ErrorIs(t, target.RestoreState(&st), types.ErrHeaderPending)
	require.Zero(t, target.LatestNonce())
	require.Empty(t, target.WarmKeyHistory())
}

// Test flow:
//  1. Authenticate a checkpoint in an escrow without warm-key history.
//  2. Change a participant, a slot number or the group size in a snapshot with an available floor.
//  3. Require restoration to reject the roster change.
func TestRestoreRejectsRosterChangesEvenWithoutWarmHistory(t *testing.T) {
	machine, _, _, fresh := heightFixture(t)
	tx, err := machine.BuildMainnetHeightTx(t.Context())
	require.NoError(t, err)
	_, err = machine.ApplyLocal(1, []*types.DevshardTx{tx})
	require.NoError(t, err)
	floor := heightsync.NewFloorIndexWith(heightsync.FloorConfig{})
	original := machine.SnapshotState()
	require.NoError(t, fresh().RestoreStateWithFloor(&original, floor))
	for _, change := range []string{"participant", "slot number", "missing slot", "extra slot"} {
		t.Run(change, func(t *testing.T) {
			snapshot := machine.SnapshotState()
			switch change {
			case "participant":
				snapshot.Group[0].ValidatorAddress = testutil.MustGenerateKey(t).Address()
			case "slot number":
				snapshot.Group[0].SlotID = 1
			case "missing slot":
				snapshot.Group = snapshot.Group[:1]
			case "extra slot":
				snapshot.HostStats[2] = &types.HostStats{}
				snapshot.Group = append(snapshot.Group, types.SlotAssignment{SlotID: 2, ValidatorAddress: snapshot.Group[0].ValidatorAddress})
			}
			target := fresh()
			require.ErrorIs(t, target.RestoreStateWithFloor(&snapshot, floor), types.ErrInvalidGroup)
			require.Equal(t, original.Group, target.SnapshotState().Group)
			require.Zero(t, target.LatestNonce())
		})
	}
}
