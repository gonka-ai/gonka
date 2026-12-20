package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authzkeeper "github.com/cosmos/cosmos-sdk/x/authz/keeper"

	"github.com/productscience/inference/x/inference/types"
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
	if tracked {
		_, err = k.RecordWarmKeyGrant(ctx, e.Granter, e.Grantee, e.Current.Expiration)
		return err
	}
	// Outside the selected sets, only a replacement can retire a binding
	// logged before the participant left. Authz sends no delete on overwrite.
	if e.Previous == nil {
		return nil
	}
	_, err = k.endCurrentWarmKey(ctx, e.Granter, e.Grantee, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED)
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
	return k.ActiveParticipantsSet.Has(ctx, collections.Join(epoch+1, granter))
}
