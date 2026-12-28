package keeper

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/productscience/inference/x/inference/types"
)

// The warm-key log is the chain's append-only record of warm-key grants.
//
// devshard binds a host's warm key to a slot by naming a log entry id in a
// diff, and every host confirms the entry against this log. The log answers
// the same way for ever, so hosts that ask at different times, or replay old
// diffs long after a revoke, reach the same key state. Entries are created
// for active participants when a marker grant appears or they join, and
// ended, never deleted, when it is revoked or replaced. Expiration is stored
// on the entry; it does not require an EndBlock walk or emit an end event.
//
// Writers are the authz hooks (SaveGrant and DeleteGrant, including nested
// MsgExec), the upgrade migration and participant selection for a new epoch.

// Events emitted by the log. decentralized-api forwards them to devshard
// hosts as host events.
const (
	EventTypeWarmKeyGranted = "warm_key_granted"
	EventTypeWarmKeyRevoked = "warm_key_revoked"

	AttributeKeyWarmKeyGranter   = "granter"
	AttributeKeyWarmKeyGrantee   = "grantee"
	AttributeKeyWarmKeyGrantID   = "grant_id"
	AttributeKeyWarmKeyHeight    = "height"
	AttributeKeyWarmKeyExpiresAt = "expires_at"
	AttributeKeyWarmKeyEnd       = "end"
)

// IsWarmKeyMarker must match the exact authz store key. A slashless URL
// would have a different Previous grant but share the same warm-key index.
func IsWarmKeyMarker(msgTypeURL string) bool {
	return msgTypeURL == types.WarmKeyGrantMarkerTypeURL
}

// RecordWarmKeyGrant records a grant without an authz event. Always check
// for an existing binding when the caller cannot rule out a replacement.
func (k Keeper) RecordWarmKeyGrant(ctx context.Context, granter, grantee sdk.AccAddress, expiration *time.Time) (types.WarmKeyLogEntry, error) {
	return k.applyWarmKeyGrant(ctx, granter, grantee, expiration, true, true)
}

// A replacement can retire a binding even after the participant leaves.
// Fresh grants skip the previous entry lookup. After authz pruning, the new index
// value overwrites any expired pointer without modifying the old entry.
func (k Keeper) applyWarmKeyGrant(ctx context.Context, granter, grantee sdk.AccAddress, expiration *time.Time, replacing, tracked bool) (types.WarmKeyLogEntry, error) {
	var expiresAtUnix int64
	if tracked {
		var err error
		expiresAtUnix, err = warmKeyExpiryUnixNano(expiration)
		if err != nil {
			return types.WarmKeyLogEntry{}, err
		}
		if err := k.reserveWarmKeyGrant(ctx, granter, grantee); err != nil {
			return types.WarmKeyLogEntry{}, err
		}
	}
	if replacing {
		if _, err := k.endCurrentWarmKey(ctx, granter, grantee, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED); err != nil {
			return types.WarmKeyLogEntry{}, err
		}
	}
	if !tracked {
		return types.WarmKeyLogEntry{}, nil
	}
	return k.appendWarmKeyGrant(ctx, granter, grantee, expiresAtUnix)
}

// appendWarmKeyGrant requires a reserved slot and no unexpired entry for this pair.
func (k Keeper) appendWarmKeyGrant(ctx context.Context, granter, grantee sdk.AccAddress, expiresAtUnix int64) (types.WarmKeyLogEntry, error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height := sdkCtx.BlockHeight()
	nextID, err := k.WarmKeyLogNextID.Get(ctx, granter)
	if err != nil {
		if !errors.Is(err, collections.ErrNotFound) {
			return types.WarmKeyLogEntry{}, err
		}
		nextID = 1
	}
	entry := types.WarmKeyLogEntry{
		Granter:         granter.String(),
		Id:              nextID,
		Grantee:         grantee.String(),
		GrantedAtHeight: height,
		ExpiresAtUnix:   expiresAtUnix,
	}
	if err := k.WarmKeyLogEntriesMap.Set(ctx, collections.Join(granter, nextID), entry); err != nil {
		return types.WarmKeyLogEntry{}, err
	}
	if err := k.WarmKeyLogNextID.Set(ctx, granter, nextID+1); err != nil {
		return types.WarmKeyLogEntry{}, err
	}
	if err := k.WarmKeyLive.Set(ctx, collections.Join(granter, grantee), nextID); err != nil {
		return types.WarmKeyLogEntry{}, err
	}
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
		EventTypeWarmKeyGranted,
		sdk.NewAttribute(AttributeKeyWarmKeyGranter, entry.Granter),
		sdk.NewAttribute(AttributeKeyWarmKeyGrantee, entry.Grantee),
		sdk.NewAttribute(AttributeKeyWarmKeyGrantID, fmt.Sprint(entry.Id)),
		sdk.NewAttribute(AttributeKeyWarmKeyHeight, fmt.Sprint(height)),
		sdk.NewAttribute(AttributeKeyWarmKeyExpiresAt, fmt.Sprint(entry.ExpiresAtUnix)),
	))
	return entry, nil
}

// authz accepts dates beyond the log's int64 Unix nanosecond range (2262)
// and dates at or before the Unix epoch. Cap those dates in the log and
// event only. Zero (nil) means no expiration; an explicit expiration is
// clamped to [1, MaxInt64] so epoch-0 stores as 1 ns and stays expired.
func warmKeyExpiryUnixNano(expiration *time.Time) (int64, error) {
	if expiration == nil {
		return 0, nil
	}
	if expiration.After(time.Unix(0, math.MaxInt64)) {
		return math.MaxInt64, nil
	}
	if expiration.Before(time.Unix(0, 1)) {
		return 1, nil
	}
	return expiration.UnixNano(), nil
}

// RecordWarmKeyRevoke ends the live entry for (granter, grantee) as REVOKED.
// It reports false, with no error, when the pair has no live entry: a revoke
// of a grant the log never saw (a legacy marker, or a grant from before the
// log existed that the seeding skipped as expired) is not a fault. An expired
// pair's index row is removed without changing its entry or emitting an end.
func (k Keeper) RecordWarmKeyRevoke(ctx context.Context, granter, grantee sdk.AccAddress) (bool, error) {
	return k.endCurrentWarmKey(ctx, granter, grantee, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED)
}

func (k Keeper) endCurrentWarmKey(ctx context.Context, granter, grantee sdk.AccAddress, end types.WarmKeyLogEnd) (bool, error) {
	live, found, err := k.liveWarmKeyEntry(ctx, granter, grantee)
	if err != nil || !found {
		return false, err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if warmKeyExpired(live, sdkCtx.BlockTime()) {
		return false, k.WarmKeyLive.Remove(ctx, collections.Join(granter, grantee))
	}
	return true, k.endWarmKeyEntry(ctx, live, sdkCtx.BlockHeight(), end)
}

// warmKeyExpired uses the same nanosecond boundary as devshard LiveAt.
// Like authz, a grant expires strictly after its expiration instant.
func warmKeyExpired(entry types.WarmKeyLogEntry, now time.Time) bool {
	return entry.ExpiresAtUnix != 0 && now.After(time.Unix(0, entry.ExpiresAtUnix))
}

// authzGrantExpired matches authz: a grant with an expiration is expired
// only when now is strictly after that instant. A nil expiration never expires.
func authzGrantExpired(expiration *time.Time, now time.Time) bool {
	return expiration != nil && expiration.Before(now)
}

// WarmKeyLogEntries returns every entry of granter in id order.
func (k Keeper) WarmKeyLogEntries(ctx context.Context, granter sdk.AccAddress) ([]types.WarmKeyLogEntry, error) {
	var out []types.WarmKeyLogEntry
	rng := collections.NewPrefixedPairRange[sdk.AccAddress, uint64](granter)
	err := k.WarmKeyLogEntriesMap.Walk(ctx, rng, func(_ collections.Pair[sdk.AccAddress, uint64], entry types.WarmKeyLogEntry) (bool, error) {
		out = append(out, entry)
		return false, nil
	})
	return out, err
}

func (k Keeper) liveWarmKeyEntry(ctx context.Context, granter, grantee sdk.AccAddress) (types.WarmKeyLogEntry, bool, error) {
	id, err := k.WarmKeyLive.Get(ctx, collections.Join(granter, grantee))
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return types.WarmKeyLogEntry{}, false, nil
		}
		return types.WarmKeyLogEntry{}, false, err
	}
	entry, err := k.WarmKeyLogEntriesMap.Get(ctx, collections.Join(granter, id))
	if err != nil {
		return types.WarmKeyLogEntry{}, false, fmt.Errorf("warm-key live index names missing entry %s/%d: %w", granter, id, err)
	}
	return entry, true, nil
}

func (k Keeper) endWarmKeyEntry(ctx context.Context, entry types.WarmKeyLogEntry, height int64, end types.WarmKeyLogEnd) error {
	granter, err := sdk.AccAddressFromBech32(entry.Granter)
	if err != nil {
		return err
	}
	grantee, err := sdk.AccAddressFromBech32(entry.Grantee)
	if err != nil {
		return err
	}
	entry.RevokedAtHeight = height
	entry.End = end
	if err := k.WarmKeyLogEntriesMap.Set(ctx, collections.Join(granter, entry.Id), entry); err != nil {
		return err
	}
	if err := k.WarmKeyLive.Remove(ctx, collections.Join(granter, grantee)); err != nil {
		return err
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent(
		EventTypeWarmKeyRevoked,
		sdk.NewAttribute(AttributeKeyWarmKeyGranter, entry.Granter),
		sdk.NewAttribute(AttributeKeyWarmKeyGrantee, entry.Grantee),
		sdk.NewAttribute(AttributeKeyWarmKeyGrantID, fmt.Sprint(entry.Id)),
		sdk.NewAttribute(AttributeKeyWarmKeyHeight, fmt.Sprint(height)),
		sdk.NewAttribute(AttributeKeyWarmKeyEnd, end.String()),
	))
	return nil
}
