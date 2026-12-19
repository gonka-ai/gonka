package keeper

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/cosmos/cosmos-sdk/x/authz"
)

// SeedWarmKeyLog runs at upgrade. An incoming set may already have been
// selected before the upgrade block but not yet made effective.
func (k Keeper) SeedWarmKeyLog(ctx context.Context) (int, error) {
	epoch, err := k.EffectiveEpochIndex.Get(ctx)
	if err != nil {
		return 0, fmt.Errorf("get warm-key epoch: %w", err)
	}
	n, err := k.seedWarmKeyEpoch(ctx, epoch, false)
	if err != nil {
		return n, err
	}
	added, err := k.SeedNewWarmKeys(ctx, epoch)
	return n + added, err
}

// SeedNewWarmKeys reconciles only participants joining or rejoining the
// incoming set. Hooks have tracked continuing participants throughout.
func (k Keeper) SeedNewWarmKeys(ctx context.Context, current uint64) (int, error) {
	return k.seedWarmKeyEpoch(ctx, current+1, true)
}

func (k Keeper) seedWarmKeyEpoch(ctx context.Context, epoch uint64, entrantsOnly bool) (int, error) {
	count := 0
	rng := collections.NewPrefixedPairRange[uint64, sdk.AccAddress](epoch)
	err := k.ActiveParticipantsSet.Walk(ctx, rng, func(pair collections.Pair[uint64, sdk.AccAddress]) (bool, error) {
		granter := pair.K2()
		if entrantsOnly {
			known, err := k.ActiveParticipantsSet.Has(ctx, collections.Join(epoch-1, granter))
			if err != nil || known {
				return false, err
			}
		}
		n, err := k.syncWarmKeyGrants(ctx, granter)
		count += n
		if err != nil {
			return true, fmt.Errorf("sync warm keys for %s: %w", granter, err)
		}
		return false, nil
	})
	return count, err
}

// GranterGrants uses one granter's authz prefix. Request an explicit limit
// so the SDK does not count the entire prefix on the first page.
func (k Keeper) syncWarmKeyGrants(ctx context.Context, granter sdk.AccAddress) (int, error) {
	now := sdk.UnwrapSDKContext(ctx).BlockTime()
	// Only previously indexed keys can need reconciliation. On first
	// selection this stays empty regardless of how many pages we fetch.
	missing := make(map[string]struct{})
	rng := collections.NewPrefixedPairRange[sdk.AccAddress, sdk.AccAddress](granter)
	err := k.WarmKeyLive.Walk(ctx, rng, func(pair collections.Pair[sdk.AccAddress, sdk.AccAddress], _ uint64) (bool, error) {
		missing[string(pair.K2())] = struct{}{}
		return false, nil
	})
	if err != nil {
		return 0, err
	}

	count := 0
	req := &authz.QueryGranterGrantsRequest{
		Granter:    granter.String(),
		Pagination: &query.PageRequest{Limit: 100},
	}
	for {
		page, err := k.AuthzKeeper.GranterGrants(ctx, req)
		if err != nil {
			return count, err
		}
		for _, grant := range page.Grants {
			if grant.Expiration != nil && grant.Expiration.Before(now) {
				continue
			}
			var auth authz.Authorization
			if err := k.cdc.UnpackAny(grant.Authorization, &auth); err != nil {
				return count, err
			}
			generic, ok := auth.(*authz.GenericAuthorization)
			if !ok || !IsWarmKeyMarker(generic.Msg) {
				continue
			}
			grantee, err := sdk.AccAddressFromBech32(grant.Grantee)
			if err != nil {
				return count, err
			}
			delete(missing, string(grantee))
			entry, found, err := k.liveWarmKeyEntry(ctx, granter, grantee)
			if err != nil {
				return count, err
			}
			if found && !warmKeyExpired(entry, now) {
				continue
			}
			expires, err := warmKeyExpiryUnixNano(grant.Expiration)
			if err != nil {
				return count, err
			}
			if _, err := k.appendWarmKeyGrant(ctx, granter, grantee, expires); err != nil {
				return count, err
			}
			count++
		}
		if page.Pagination == nil || len(page.Pagination.NextKey) == 0 {
			break
		}
		req.Pagination.Key = page.Pagination.NextKey
	}

	// Only a complete read proves absence. End stale grants in address
	// order so every node emits the same sequence of events.
	for _, addr := range slices.Sorted(maps.Keys(missing)) {
		if _, err := k.RecordWarmKeyRevoke(ctx, granter, sdk.AccAddress(addr)); err != nil {
			return count, err
		}
	}
	return count, nil
}
