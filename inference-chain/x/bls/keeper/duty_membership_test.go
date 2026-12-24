package keeper_test

import (
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/bls/types"
)

// Repeating a duty in one tx must not re-read the epoch record per message.
func TestCheckDutyMembership_ReadsEpochOncePerTx(t *testing.T) {
	k, ctx := keepertest.BlsKeeper(t)
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:      10,
		Participants: []types.BLSParticipantInfo{{Address: "member"}},
	}))
	gas := func(n int) uint64 {
		msgs := make([]sdk.Msg, n)
		for i := range msgs {
			msgs[i] = &types.MsgRespondDealerComplaints{Creator: "member", EpochId: 10}
		}
		c := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
		require.NoError(t, k.CheckDutyMembership(c, msgs))
		return c.GasMeter().GasConsumed()
	}
	require.NotZero(t, gas(1))
	require.Equal(t, gas(1), gas(100))
}
