package keeper_test

import (
	"testing"
	"time"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestWarmKeyLiveCapacityAndExpiration(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	now := time.Unix(100, 0)
	ctx = ctx.WithBlockHeight(77).WithBlockTime(now)
	owner, other := warmKeyTestAddr(80), warmKeyTestAddr(81)
	first, extra := warmKeyTestAddr(1), warmKeyTestAddr(90)
	_, err := k.RecordWarmKeyGrant(ctx, owner, first, &now)
	require.NoError(t, err)
	for i := 2; i <= keeper.MaxLiveWarmKeysPerParticipant; i++ {
		_, err = k.RecordWarmKeyGrant(ctx, owner, warmKeyTestAddr(byte(i)), nil)
		require.NoError(t, err)
	}
	_, err = k.RecordWarmKeyGrant(ctx, owner, extra, nil)
	require.ErrorIs(t, err, types.ErrWarmKeyLiveLimit)
	_, err = k.RecordWarmKeyGrant(ctx, other, extra, nil)
	require.NoError(t, err)
	newGrant, err := k.RecordWarmKeyGrant(ctx, owner, warmKeyTestAddr(2), nil)
	require.NoError(t, err)
	require.EqualValues(t, keeper.MaxLiveWarmKeysPerParticipant+1, newGrant.Id)
	ctx = ctx.WithBlockTime(now.Add(time.Nanosecond))
	_, err = k.RecordWarmKeyGrant(ctx, owner, extra, nil)
	require.NoError(t, err)
	has, err := k.WarmKeyLive.Has(ctx, collections.Join(owner, first))
	require.NoError(t, err)
	require.False(t, has)
	entry, err := k.WarmKeyEntry(ctx, &types.QueryWarmKeyEntryRequest{Granter: owner.String(), Id: 1})
	require.NoError(t, err)
	require.Zero(t, entry.Entry.RevokedAtHeight)
}

func TestWarmKeyEpochLimitAndRollover(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ctx = ctx.WithBlockHeight(100)
	owner, key := warmKeyTestAddr(1), warmKeyTestAddr(2)
	require.NoError(t, k.EffectiveEpochIndex.Set(ctx, 10))
	for i := 0; i < keeper.MaxWarmKeyGrantsPerEpoch; i++ {
		_, err := k.RecordWarmKeyGrant(ctx, owner, key, nil)
		require.NoError(t, err)
	}
	_, err := k.RecordWarmKeyGrant(ctx, owner, key, nil)
	require.ErrorIs(t, err, types.ErrWarmKeyEpochLimit)
	id, err := k.WarmKeyLive.Get(ctx, collections.Join(owner, key))
	require.NoError(t, err)
	require.EqualValues(t, keeper.MaxWarmKeyGrantsPerEpoch, id)
	ok, err := k.RecordWarmKeyRevoke(ctx, owner, key)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = k.RecordWarmKeyGrant(ctx, owner, key, nil)
	require.ErrorIs(t, err, types.ErrWarmKeyEpochLimit)
	require.NoError(t, k.EffectiveEpochIndex.Set(ctx, 11))
	next, err := k.RecordWarmKeyGrant(ctx, owner, key, nil)
	require.NoError(t, err)
	require.EqualValues(t, keeper.MaxWarmKeyGrantsPerEpoch+1, next.Id)
}
