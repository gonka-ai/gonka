package app

import (
	sdk "github.com/cosmos/cosmos-sdk/types"
	authz "github.com/cosmos/cosmos-sdk/x/authz"

	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// NetworkDutySignerDecorator checks claim eligibility after signature verification even when the minimum fee is zero.
type NetworkDutySignerDecorator struct {
	inferenceKeeper *inferencemodulekeeper.Keeper
	grants          MsgExecAuthorizationDecorator
}

func NewNetworkDutySignerDecorator(ik *inferencemodulekeeper.Keeper, grants MsgExecAuthorizationDecorator) NetworkDutySignerDecorator {
	return NetworkDutySignerDecorator{inferenceKeeper: ik, grants: grants}
}

func (d NetworkDutySignerDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if simulate || !ctx.IsCheckTx() || d.inferenceKeeper == nil {
		return next(ctx, tx, simulate)
	}
	for _, msg := range tx.GetMsgs() {
		exec, wrapped := msg.(*authz.MsgExec)
		if !wrapped {
			if err := d.checkClaim(ctx, msg); err != nil {
				return ctx, err
			}
			continue
		}
		for _, packed := range exec.Msgs {
			var inner sdk.Msg
			if err := d.inferenceKeeper.Codec().UnpackAny(packed, &inner); err != nil {
				return ctx, err
			}
			if _, nested := inner.(*authz.MsgExec); nested {
				return ctx, errNestedMsgExec
			}
			if err := d.checkClaim(ctx, inner); err != nil {
				return ctx, err
			}
			// The earlier decorator checks grants only for transactions that received the bypass.
			if !IsNetworkDutyBypassed(ctx) && inferencetypes.IsNetworkDuty(inner) {
				grantee, err := sdk.AccAddressFromBech32(exec.Grantee)
				if err != nil {
					return ctx, err
				}
				if d.grants.cdc == nil || d.grants.authzKeeper == nil {
					return ctx, authz.ErrNoAuthorizationFound
				}
				if err := d.grants.checkInnerGrant(ctx, grantee, inner); err != nil {
					return ctx, err
				}
			}
		}
	}
	return next(ctx, tx, simulate)
}

func (d NetworkDutySignerDecorator) checkClaim(ctx sdk.Context, msg sdk.Msg) error {
	if claim, ok := msg.(*inferencetypes.MsgClaimRewards); ok {
		return requireClaimEligibility(ctx, d.inferenceKeeper, claim)
	}
	return nil
}

func requireClaimEligibility(ctx sdk.Context, ik *inferencemodulekeeper.Keeper, claim *inferencetypes.MsgClaimRewards) error {
	actor, err := sdk.AccAddressFromBech32(claim.Creator)
	if err != nil {
		return err
	}
	return ik.RequireActiveOrPreviousActiveParticipant(ctx, actor)
}
