package keeper

import (
	"context"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// WarmKeyAuthzHooks records warm-key marker grants and revocations in the
// log when the authz keeper calls SaveGrant or DeleteGrant.
type WarmKeyAuthzHooks struct{ k *Keeper }

// WarmKeyAuthzHooks returns the hooks installed on the authz keeper.
func (k *Keeper) WarmKeyAuthzHooks() WarmKeyAuthzHooks { return WarmKeyAuthzHooks{k: k} }

// AfterGrantSaved appends a log entry for a marker grant. Any other message
// type is ignored.
func (h WarmKeyAuthzHooks) AfterGrantSaved(ctx context.Context, grantee, granter sdk.AccAddress, msgTypeURL string, expiration *time.Time) error {
	if !IsWarmKeyMarker(msgTypeURL) {
		return nil
	}
	_, err := h.k.RecordWarmKeyGrant(ctx, granter, grantee, expiration)
	return err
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
