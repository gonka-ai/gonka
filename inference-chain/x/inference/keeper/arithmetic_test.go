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

// Test flow:
// 1. Add two 32-bit counters that stay inside MaxUint32.
// 2. Add a counter that would pass MaxUint32.
// 3. The first sum is exact and the second stays at MaxUint32.
func TestSaturatingAddUint32(t *testing.T) {
	require.Equal(t, uint32(5), saturatingAddUint32(2, 3))
	require.Equal(t, uint32(math.MaxUint32), saturatingAddUint32(math.MaxUint32, 1))
	require.Equal(t, uint32(math.MaxUint32), saturatingAddUint32(math.MaxUint32-1, 2))
}

// Test flow:
// 1. Add two 64-bit counters that stay inside MaxUint64.
// 2. Add a counter that would pass MaxUint64.
// 3. The first sum is exact and the second stays at MaxUint64.
func TestSaturatingAddUint64(t *testing.T) {
	require.Equal(t, uint64(5), saturatingAddUint64(2, 3))
	require.Equal(t, uint64(math.MaxUint64), saturatingAddUint64(math.MaxUint64, 1))
	require.Equal(t, uint64(math.MaxUint64), saturatingAddUint64(math.MaxUint64-1, 2))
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
