package app

import (
	errorsmod "cosmossdk.io/errors"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// SimulationGroupGasDecorator gives a simulated transaction the gas limit of
// the capped fee groups it touches.
//
// CheckTx and FinalizeBlock refuse declared gas above a group's max_gas in the
// fee checker, and the SDK does not call the fee checker when it simulates.
// With block.max_gas at -1 a simulated transaction otherwise keeps the
// infinite meter, and wasmd then hands a contract call unlimited gas.
//
// Declared gas is not looked at: clients simulate with zero. The meter is
// replaced instead, so a simulated transaction runs out of gas where a real
// one at the ceiling would. wasmd gives each contract call what is left on
// this meter, so every call of the transaction shares the limit.
//
// A transaction that touches no capped group keeps its meter. A lower limit
// that is already set, such as the node's wasm.simulation_gas_limit, is kept.
//
// It must run after SetUpContextDecorator and wasmd's
// LimitSimulationGasDecorator, which install the meter, and before any
// decorator that consumes gas: the new meter starts at zero.
type SimulationGroupGasDecorator struct {
	InferenceKeeper *inferencemodulekeeper.Keeper
}

func (d SimulationGroupGasDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if !simulate {
		return next(ctx, tx, simulate)
	}

	inners, err := unwrapFeeMsgs(tx.GetMsgs(), d.InferenceKeeper)
	if err != nil {
		return ctx, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}

	var fp *inferencetypes.FeeParams
	if d.InferenceKeeper != nil {
		// Read on a separate meter. The fee checker's read of the params is
		// not part of a simulated transaction's gas today, and this must not
		// change the estimate of a transaction that keeps its meter.
		params, err := d.InferenceKeeper.GetParams(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()))
		if err != nil {
			return ctx, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
		}
		fp = params.FeeParams
	}

	groups, err := cappedGroups(fp, inners)
	if err != nil {
		return ctx, err
	}

	current := ctx.GasMeter().Limit()
	limit := current
	for _, group := range groups {
		limit = min(limit, group.MaxGas)
	}
	if limit < current {
		ctx = ctx.WithGasMeter(storetypes.NewGasMeter(limit))
	}
	return next(ctx, tx, simulate)
}
