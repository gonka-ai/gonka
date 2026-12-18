package keeper

import (
	"context"
	"errors"
	"time"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/productscience/inference/x/inference/types"
)

// WarmKeyAuthzHooks records warm-key marker grants and revocations in the
// log when the authz keeper calls SaveGrant or DeleteGrant.
type WarmKeyAuthzHooks struct{ k *Keeper }

// WarmKeyAuthzHooks returns the hooks installed on the authz keeper.
func (k *Keeper) WarmKeyAuthzHooks() WarmKeyAuthzHooks { return WarmKeyAuthzHooks{k: k} }

// AfterGrantSaved only appends marker grants for selected participants.
func (h WarmKeyAuthzHooks) AfterGrantSaved(ctx context.Context, grantee, granter sdk.AccAddress, msgTypeURL string, expiration *time.Time) error {
	if !IsWarmKeyMarker(msgTypeURL) {
		return nil
	}
	active, err := h.k.tracksWarmKeys(ctx, granter)
	if err != nil {
		return err
	}
	if !active {
		// SaveGrant overwrites the previous grant without a delete hook.
		// Retire an old binding even if the participant left the active set.
		_, err = h.k.endCurrentWarmKey(ctx, granter, grantee, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED)
		return err
	}
	_, err = h.k.RecordWarmKeyGrant(ctx, granter, grantee, expiration)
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

// AfterGrantDeleted ends the live log entry for a marker revoke. Expiry never
// reaches here: authz deletes an expired grant without calling DeleteGrant.
func (h WarmKeyAuthzHooks) AfterGrantDeleted(ctx context.Context, grantee, granter sdk.AccAddress, msgTypeURL string) error {
	if !IsWarmKeyMarker(msgTypeURL) {
		return nil
	}
	_, err := h.k.RecordWarmKeyRevoke(ctx, granter, grantee)
	return err
}
