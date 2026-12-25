package keeper

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckedAdd(t *testing.T) {
	sum, overflow := checkedAdd(math.MaxUint64-1, 1)
	require.False(t, overflow)
	require.Equal(t, uint64(math.MaxUint64), sum)

	sum, overflow = checkedAdd(math.MaxUint64, 1)
	require.True(t, overflow)
	require.Zero(t, sum)
}

func TestCheckedAddInt64(t *testing.T) {
	for _, tc := range []struct {
		balance  int64
		amount   uint64
		want     int64
		overflow bool
	}{
		{math.MinInt64, math.MaxInt64, -1, false},
		{math.MaxInt64 - 1, 1, math.MaxInt64, false},
		{math.MaxInt64, 1, 0, true},
		{-1, math.MaxInt64 + 1, 0, true},
	} {
		sum, overflow := CheckedAddInt64(tc.balance, tc.amount)
		require.Equal(t, tc.overflow, overflow)
		require.Equal(t, tc.want, sum)
	}
}
