package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authzkeeper "github.com/cosmos/cosmos-sdk/x/authz/keeper"
)

// WarmKeyGrantHookHandlers keeps the warm-key log in sync with authz writes.
func (k *Keeper) WarmKeyGrantHookHandlers() authzkeeper.GrantHookHandlers {
	return authzkeeper.GrantHookHandlers{
		AfterGrantSaved:   k.afterWarmKeyGrantSaved,
		AfterGrantDeleted: k.afterWarmKeyGrantDeleted,
	}
}

func (k *Keeper) afterWarmKeyGrantSaved(ctx context.Context, e authzkeeper.GrantSavedEvent) error {
	if !IsWarmKeyMarker(e.MsgTypeURL) {
		return nil
	}
	tracked, err := k.tracksWarmKeys(ctx, e.Granter)
	if err != nil {
		return err
	}
	_, err = k.applyWarmKeyGrant(ctx, e.Granter, e.Grantee, e.Current.Expiration, e.Previous != nil, tracked)
	return err
}

// Authz prunes expired grants without calling the delete handler.
func (k *Keeper) afterWarmKeyGrantDeleted(ctx context.Context, e authzkeeper.GrantDeletedEvent) error {
	if !IsWarmKeyMarker(e.MsgTypeURL) {
		return nil
	}
	_, err := k.RecordWarmKeyRevoke(ctx, e.Granter, e.Grantee)
	return err
}

// Selection and activation happen in separate blocks. Once the incoming
// set has been seeded, follow its changes too until the epoch switches.
// A participant that leaves the set can still have open escrows through
// the next epoch, so keep following grants for the previous epoch as well.
func (k Keeper) tracksWarmKeys(ctx context.Context, granter sdk.AccAddress) (bool, error) {
	epoch, err := k.EffectiveEpochIndex.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		// authz genesis can run before inference initializes the first epoch.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	active, err := k.ActiveParticipantsSet.Has(ctx, collections.Join(epoch, granter))
	if err != nil || active {
		return active, err
	}
	upcoming, err := k.ActiveParticipantsSet.Has(ctx, collections.Join(epoch+1, granter))
	if err != nil || upcoming {
		return upcoming, err
	}
	if epoch == 0 {
		return false, nil
	}
	return k.ActiveParticipantsSet.Has(ctx, collections.Join(epoch-1, granter))
}
