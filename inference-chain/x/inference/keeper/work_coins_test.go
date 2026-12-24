package keeper_test

import (
	"maps"
	"math"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestWorkCoinsBurnRate(t *testing.T) {
	p := types.DefaultTokenomicsParams()
	require.Zero(t, p.WorkCoinsBurnRateBps)
	p.WorkCoinsBurnRateBps = 10000
	require.NoError(t, p.Validate())
	p.WorkCoinsBurnRateBps++
	require.Error(t, p.Validate())
	_, _, err := keeper.CalculateWorkCoinsDistribution(nil, p.WorkCoinsBurnRateBps)
	require.Error(t, err)
	_, _, err = keeper.CalculateWorkCoinsDistribution(map[string]uint64{"a": math.MaxInt64, "b": 1}, 1)
	require.Error(t, err)
}

func FuzzWorkCoinsDistribution(f *testing.F) {
	for _, rate := range []uint32{0, 1, 3333, 9999, 10000, 10001, math.MaxUint32} {
		f.Add(uint64(math.MaxInt64), uint64(0), rate)
		f.Add(uint64(101), uint64(3), rate)
	}
	f.Fuzz(func(t *testing.T, a, b uint64, rate uint32) {
		gross := map[string]uint64{"a": a, "b": b}
		before := maps.Clone(gross)
		net, burn, err := keeper.CalculateWorkCoinsDistribution(gross, rate)
		require.Equal(t, before, gross)
		if rate > 10000 || a > math.MaxInt64 || b > math.MaxInt64-a {
			require.Error(t, err)
			return
		}
		require.NoError(t, err)
		require.Len(t, net, len(gross))
		var sum uint64
		for addr, amount := range gross {
			expected := new(big.Int).Mul(new(big.Int).SetUint64(amount), big.NewInt(int64(rate)))
			expected.Quo(expected, big.NewInt(10000))
			require.Contains(t, net, addr)
			require.Equal(t, amount-expected.Uint64(), net[addr])
			sum += net[addr]
		}
		require.Equal(t, a+b-sum, burn)
	})
}
