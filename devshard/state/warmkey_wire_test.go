package state

import (
	"devshard/types"
	"github.com/stretchr/testify/require"
	"testing"
)

// The deployed state machine has no authenticated per-diff checkpoint yet.
// Adding the wire types alone must never silently enable a new signer.
func TestBindingTransactionsRequireCheckpointIntegration(t *testing.T) {
	for _, tx := range []*types.DevshardTx{
		{Tx: &types.DevshardTx_WarmKeyBind{WarmKeyBind: &types.MsgWarmKeyBind{Address: "warm", GrantId: 1}}},
		{Tx: &types.DevshardTx_WarmKeyRevoke{WarmKeyRevoke: &types.MsgWarmKeyRevoke{Address: "warm", GrantId: 1}}},
	} {
		sm := &StateMachine{}
		require.ErrorIs(t, sm.applyTx(tx, 1), types.ErrEmptyTx)
	}
}
