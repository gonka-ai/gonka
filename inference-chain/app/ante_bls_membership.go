package app

import (
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
)

// BlsMembershipKeeper is the x/bls surface used by BlsDutyMembershipDecorator.
type BlsMembershipKeeper interface {
	CheckDutyMembership(ctx sdk.Context, msgs []sdk.Msg) error
}

// BlsAnteKeeper is the x/bls surface the ante chain needs.
type BlsAnteKeeper interface {
	BlsDealerAttemptKeeper
	BlsMembershipKeeper
}

// BlsDutyMembershipDecorator rejects, during CheckTx, fee-exempt BLS duties
// from accounts outside the DKG. Registration is free, so the participant
// check alone would admit zero-fee txs that contribute nothing.
type BlsDutyMembershipDecorator struct {
	blsKeeper       BlsMembershipKeeper
	inferenceKeeper *inferencemodulekeeper.Keeper
}

func NewBlsDutyMembershipDecorator(bk BlsMembershipKeeper, ik *inferencemodulekeeper.Keeper) BlsDutyMembershipDecorator {
	return BlsDutyMembershipDecorator{blsKeeper: bk, inferenceKeeper: ik}
}

func (d BlsDutyMembershipDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if d.blsKeeper == nil || simulate || !ctx.IsCheckTx() {
		return next(ctx, tx, simulate)
	}
	msgs, err := unwrapFeeMsgs(tx.GetMsgs(), d.inferenceKeeper)
	if err != nil {
		return ctx, sdkerrors.ErrInvalidRequest.Wrap(err.Error())
	}
	// Unmetered: the DAPI gas limits do not include this CheckTx-only read.
	unmetered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	if err := d.blsKeeper.CheckDutyMembership(unmetered, msgs); err != nil {
		return ctx, err
	}
	return next(ctx, tx, simulate)
}
