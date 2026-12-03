package keeper

import (
	"context"
	"fmt"

	"github.com/productscience/inference/x/inference/types"
)

func (k msgServer) SetHeightsyncTimeoutClock(goCtx context.Context, msg *types.MsgSetHeightsyncTimeoutClock) (*types.MsgSetHeightsyncTimeoutClockResponse, error) {
	if err := k.CheckPermission(goCtx, msg, GuardianPermission); err != nil {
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

	if err := k.SetParams(goCtx, params); err != nil {
		return nil, fmt.Errorf("failed to set params: %w", err)
	}
	return &types.MsgSetHeightsyncTimeoutClockResponse{}, nil
}
