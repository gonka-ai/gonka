package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/productscience/inference/x/inference/types"
)

const (
	MaxLiveWarmKeysPerParticipant = 16
	// Renewing an ML ops fee allowance also reissues the marker grant.
	MaxWarmKeyGrantsPerEpoch = 64
)

// Reserve before ending a replacement so a rejected grant keeps the old ID.
func (k Keeper) reserveWarmKeyGrant(ctx context.Context, granter, grantee sdk.AccAddress) error {
	epoch, err := k.EffectiveEpochIndex.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	usage, err := k.WarmKeyUsage.Get(ctx, granter)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	var used uint64
	if err == nil && usage.K1() == epoch {
		used = usage.K2()
	}
	if used >= MaxWarmKeyGrantsPerEpoch {
		return types.ErrWarmKeyEpochLimit
	}
	if err := k.makeWarmKeyRoom(ctx, granter, grantee); err != nil {
		return err
	}
	return k.WarmKeyUsage.Set(ctx, granter, collections.Join(epoch, used+1))
}

func (k Keeper) makeWarmKeyRoom(ctx context.Context, granter, grantee sdk.AccAddress) error {
	rng := collections.NewPrefixedPairRange[sdk.AccAddress, sdk.AccAddress](granter)
	var others []collections.KeyValue[sdk.AccAddress, uint64]
	err := k.WarmKeyLive.Walk(ctx, rng, func(pair collections.Pair[sdk.AccAddress, sdk.AccAddress], id uint64) (bool, error) {
		if !pair.K2().Equals(grantee) {
			others = append(others, collections.KeyValue[sdk.AccAddress, uint64]{Key: pair.K2(), Value: id})
		}
		return len(others) == MaxLiveWarmKeysPerParticipant, nil
	})
	if err != nil || len(others) < MaxLiveWarmKeysPerParticipant {
		return err
	}

	// SDK pruning can leave an expired pointer. Reclaim it only at capacity.
	now := sdk.UnwrapSDKContext(ctx).BlockTime()
	for _, slot := range others {
		entry, err := k.WarmKeyLogEntriesMap.Get(ctx, collections.Join(granter, slot.Value))
		if err != nil {
			return err
		}
		if warmKeyExpired(entry, now) {
			return k.WarmKeyLive.Remove(ctx, collections.Join(granter, slot.Key))
		}
	}
	return types.ErrWarmKeyLiveLimit
}
