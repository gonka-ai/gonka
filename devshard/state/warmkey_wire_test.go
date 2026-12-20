package state

import (
	"testing"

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
