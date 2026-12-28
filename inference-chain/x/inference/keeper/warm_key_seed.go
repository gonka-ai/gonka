package keeper

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/cosmos/cosmos-sdk/x/authz"

	"github.com/productscience/inference/x/inference/types"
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

	type candidate struct {
		grantee    sdk.AccAddress
		expiration *time.Time
	}
	var pending []candidate
	req := &authz.QueryGranterGrantsRequest{
		Granter:    granter.String(),
		Pagination: &query.PageRequest{Limit: 100},
	}
	// Sixteen ML ops keys can have 288 grants including legacy markers.
	for range 4 {
		page, err := k.AuthzKeeper.GranterGrants(ctx, req)
		if err != nil {
			return 0, err
		}
		for _, grant := range page.Grants {
			if authzGrantExpired(grant.Expiration, now) {
				continue
			}
			var auth authz.Authorization
			if err := k.cdc.UnpackAny(grant.Authorization, &auth); err != nil {
				return 0, err
			}
			if !IsWarmKeyMarker(auth.MsgTypeURL()) {
				continue
			}
			grantee, err := sdk.AccAddressFromBech32(grant.Grantee)
			if err != nil {
				return 0, err
			}
			delete(missing, string(grantee))
			entry, found, err := k.liveWarmKeyEntry(ctx, granter, grantee)
			if err != nil {
				return 0, err
			}
			if found && !warmKeyExpired(entry, now) {
				continue
			}
			pending = append(pending, candidate{grantee, grant.Expiration})
		}
		req.Pagination.Key = page.GetPagination().GetNextKey()
		if len(req.Pagination.Key) == 0 {
			break
		}
	}

	// A partial scan cannot prove absence. Free stale slots before admitting new keys.
	limited := len(req.Pagination.Key) != 0
	for _, addr := range slices.Sorted(maps.Keys(missing)) {
		key := sdk.AccAddress(addr)
		if limited {
			live, err := k.HasWarmKeyGrant(ctx, granter.String(), key.String())
			if err != nil {
				return 0, err
			}
			if live {
				continue
			}
		}
		if _, err := k.RecordWarmKeyRevoke(ctx, granter, key); err != nil {
			return 0, err
		}
	}

	count := 0
	for _, grant := range pending {
		_, err := k.applyWarmKeyGrant(ctx, granter, grant.grantee, grant.expiration, false, true)
		if errors.Is(err, types.ErrWarmKeyLiveLimit) || errors.Is(err, types.ErrWarmKeyEpochLimit) {
			limited = true
			break
		}
		if err != nil {
			return count, err
		}
		count++
	}
	if limited {
		// Participants can reissue a skipped grant after selection through the authz hook.
		sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("warm_key_seed_limited",
			sdk.NewAttribute(AttributeKeyWarmKeyGranter, granter.String())))
	}
	return count, nil
}
