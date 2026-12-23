package keeper

import (
	"context"
	"math"
	"testing"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestAddToCoinBalanceOverflow(t *testing.T) {
	for _, tc := range []struct {
		balance int64
		earned  uint64
	}{
		{math.MaxInt64, 0},
		{0, math.MaxUint64},
	} {
		p := types.Participant{CoinBalance: tc.balance, CurrentEpochStats: types.NewCurrentEpochStats()}
		p.CurrentEpochStats.EarnedCoins = tc.earned
		err := (msgServer{}).AddToCoinBalance(context.Background(), &p, 1, "test")
		require.ErrorIs(t, err, types.ErrArithmeticOverflow)
		require.Equal(t, tc.balance, p.CoinBalance)
		require.Equal(t, tc.earned, p.CurrentEpochStats.EarnedCoins)
	}
}

func TestAddToCoinBalanceOverflowWithoutStats(t *testing.T) {
	p := types.Participant{CoinBalance: math.MaxInt64}
	err := (msgServer{}).AddToCoinBalance(context.Background(), &p, 1, "test")
	require.ErrorIs(t, err, types.ErrArithmeticOverflow)
	require.Equal(t, int64(math.MaxInt64), p.CoinBalance)
	require.Nil(t, p.CurrentEpochStats)
}
