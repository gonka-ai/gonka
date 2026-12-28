package keeper

import (
	"context"
	"fmt"
	"strconv"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/productscience/inference/x/inference/types"
)

func (k msgServer) SetHeightsyncTimeoutClock(goCtx context.Context, msg *types.MsgSetHeightsyncTimeoutClock) (*types.MsgSetHeightsyncTimeoutClockResponse, error) {
	if err := k.CheckPermission(goCtx, msg, GovernancePermission); err != nil {
		return nil, err
	}

	params, err := k.GetParams(goCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to get params: %w", err)
	}
	if params.DevshardEscrowParams == nil {
		params.DevshardEscrowParams = types.DefaultDevshardEscrowParams()
	}
	params.DevshardEscrowParams.HeightsyncTimeoutClock = msg.Enabled

	if err := params.Validate(); err != nil {
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	if err := k.SetParams(goCtx, params); err != nil {
		return nil, fmt.Errorf("failed to set params: %w", err)
	}

	sdk.UnwrapSDKContext(goCtx).EventManager().EmitEvent(sdk.NewEvent(
		EventTypeHeightsyncTimeoutClockSet,
		sdk.NewAttribute(AttributeKeyDevshardSwitchAuthority, msg.Authority),
		sdk.NewAttribute(AttributeKeyDevshardSwitchEnabled, strconv.FormatBool(msg.Enabled)),
	))
	return &types.MsgSetHeightsyncTimeoutClockResponse{}, nil
}
