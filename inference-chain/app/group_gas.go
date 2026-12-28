package app

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// cappedGroups returns the capped fee groups that msgs touch. It fails closed:
// a WASM or IBC message is refused when the fee params, its group, or the
// group's max_gas is missing. The declared-gas check and the simulation meter
// both read the groups here, so the two cannot disagree on which apply.
func cappedGroups(fp *inferencetypes.FeeParams, msgs []sdk.Msg) ([]*inferencetypes.FeeGroup, error) {
	if fp == nil {
		for _, msg := range msgs {
			if inferencetypes.IsRequiredCappedFeeGroup(inferencetypes.FeeGroupOf(msg)) {
				return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "fee params are missing")
			}
		}
		return nil, nil
	}
	groups, err := fp.CappedGroups(msgs)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	return groups, nil
}

// enforceDeclaredGroupGas rejects a transaction whose declared gas is above a
// capped group's ceiling. During FinalizeBlock it also reserves that gas
// against the group's block budget. CheckTx and ReCheckTx apply the
// per-transaction ceiling only. ProcessProposal applies neither: the app uses
// the SDK's no-op mempool, and with it the default handler accepts a proposal
// without running the ante checks. FinalizeBlock then refuses a transaction
// above the ceiling before its fee is taken. Simulation applies neither: the SDK
// does not call the fee checker when it simulates. SimulationGroupGasDecorator
// limits the gas meter of a simulated transaction instead.
//
// The reservation is written from ante. BaseApp commits the ante branch
// before the message handler runs, so a later out-of-gas failure still
// occupies the block budget.
//
// Neither refusal is ErrOutOfGas. A client that answers "out of gas" by
// raising its gas limit would ask for more of the gas that was refused.
// Above the ceiling is ErrInvalidGasLimit. A full block budget is
// ErrFeeGroupBlockGasExceeded, and the same transaction can fit a later block.
func enforceDeclaredGroupGas(
	ctx sdk.Context,
	k *inferencemodulekeeper.Keeper,
	fp *inferencetypes.FeeParams,
	msgs []sdk.Msg,
	gas uint64,
) error {
	groups, err := cappedGroups(fp, msgs)
	if err != nil {
		return err
	}
	for _, group := range groups {
		if gas > group.MaxGas {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidGasLimit,
				"declared gas %d exceeds %s maximum %d",
				gas, group.Name, group.MaxGas)
		}
	}
	if ctx.ExecMode() != sdk.ExecModeFinalize || k == nil || len(groups) == 0 {
		return nil
	}

	type reservation struct {
		name string
		used uint64
	}
	pending := make([]reservation, 0, len(groups))
	for _, group := range groups {
		used, err := k.BlockFeeGroupGasUsed(ctx, group.Name)
		if err != nil {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
		}
		if inferencetypes.GroupGasExceeds(used, gas, group.MaxGas) {
			return errorsmod.Wrapf(inferencetypes.ErrFeeGroupBlockGasExceeded,
				"block %s gas %d+%d exceeds %d",
				group.Name, used, gas, group.MaxGas)
		}
		pending = append(pending, reservation{name: group.Name, used: used + gas})
	}
	for _, item := range pending {
		if err := k.SetBlockFeeGroupGasUsed(ctx, item.name, item.used); err != nil {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
		}
	}
	return nil
}
