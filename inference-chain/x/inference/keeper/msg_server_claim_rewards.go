package keeper

import (
	"context"

	"github.com/productscience/inference/x/inference/types"
)

// ClaimRewards stays registered so authz can grant and revoke the DevShard warm-key marker.
func (k msgServer) ClaimRewards(ctx context.Context, msg *types.MsgClaimRewards) (*types.MsgClaimRewardsResponse, error) {
	if err := k.CheckPermission(ctx, msg, ActiveParticipantPermission, PreviousActiveParticipantPermission); err != nil {
		return nil, err
	}
	return nil, types.ErrAutomaticRewards
}
