package app

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

type feeSimAuthParams interface {
	GetParams(ctx context.Context) authtypes.Params
}

type feeSimBank interface {
	SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, amt sdk.Coins) error
	SpendableCoin(ctx context.Context, addr sdk.AccAddress, denom string) sdk.Coin
}

type FeeDeductSimGasDecorator struct {
	ik   *inferencemodulekeeper.Keeper
	auth feeSimAuthParams
	bank feeSimBank
}

func NewFeeDeductSimGasDecorator(ik *inferencemodulekeeper.Keeper, auth feeSimAuthParams, bank any) FeeDeductSimGasDecorator {
	d := FeeDeductSimGasDecorator{ik: ik, auth: auth}
	if b, ok := bank.(feeSimBank); ok {
		d.bank = b
	}
	return d
}

func (d FeeDeductSimGasDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if !simulate {
		return next(ctx, tx, simulate)
	}
	var feeParams *inferencetypes.FeeParams
	if d.ik != nil {
		params, err := d.ik.GetParams(ctx)
		if err != nil {
			return ctx, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
		}
		feeParams = params.FeeParams
	}
	if IsNetworkDutyBypassed(ctx) {
		return next(ctx, tx, simulate)
	}
	feeTx, ok := tx.(sdk.FeeTx)
	if !ok || !feeTx.GetFee().IsZero() || d.bank == nil {
		return next(ctx, tx, simulate)
	}
	denoms, err := d.expectedFeeDenoms(tx, feeTx, feeParams)
	if err != nil {
		return ctx, err
	}
	if len(denoms) == 0 {
		return next(ctx, tx, simulate)
	}
	deductFrom := sdk.AccAddress(feeTx.FeePayer())
	if granter := feeTx.FeeGranter(); granter != nil {
		deductFrom = sdk.AccAddress(granter)
	}
	if len(deductFrom) == 0 {
		return next(ctx, tx, simulate)
	}
	unmetered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	spendable := make(sdk.Coins, 0, len(denoms))
	for _, denom := range denoms {
		coin := d.bank.SpendableCoin(unmetered, deductFrom, denom)
		if !coin.Amount.IsPositive() {
			return next(ctx, tx, simulate)
		}
		spendable = append(spendable, coin)
	}
	d.consumeFeeTxSize(ctx, unmetered, feeTx, spendable)
	if err := d.meterFeeTransfer(ctx, deductFrom, spendable); err != nil {
		return ctx, err
	}
	return next(ctx, tx, simulate)
}

func (d FeeDeductSimGasDecorator) expectedFeeDenoms(tx sdk.Tx, feeTx sdk.FeeTx, feeParams *inferencetypes.FeeParams) ([]string, error) {
	fee := feeTx.GetFee()
	if len(fee) > 0 && feeTx.GetGas() == 0 {
		denoms := make([]string, 0, len(fee))
		seen := make(map[string]struct{}, len(fee))
		for _, c := range fee {
			if sdk.ValidateDenom(c.Denom) != nil {
				return nil, nil
			}
			if _, dup := seen[c.Denom]; dup {
				return nil, nil
			}
			seen[c.Denom] = struct{}{}
			denoms = append(denoms, c.Denom)
		}
		return denoms, nil
	}
	if feeParams == nil {
		return nil, nil
	}
	inners, err := unwrapFeeMsgs(tx.GetMsgs(), d.ik)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	if feeParams.EnabledPayingPrice(inners, inferencetypes.IsNetworkDuty) == 0 {
		return nil, nil
	}
	return []string{inferencetypes.BaseCoin}, nil
}

func (d FeeDeductSimGasDecorator) consumeFeeTxSize(ctx, unmetered sdk.Context, feeTx sdk.FeeTx, spendable sdk.Coins) {
	if d.auth == nil {
		return
	}
	simulated := txtypes.Fee{Amount: sdk.NewCoins(spendable...), GasLimit: txtypes.MaxGasWanted}
	current := txtypes.Fee{Amount: feeTx.GetFee(), GasLimit: feeTx.GetGas()}
	extra := simulated.Size() - current.Size()
	if extra <= 0 {
		return
	}
	params := d.auth.GetParams(unmetered)
	ctx.GasMeter().ConsumeGas(params.TxSizeCostPerByte*storetypes.Gas(extra), "simulated fee tx size")
}

func (d FeeDeductSimGasDecorator) meterFeeTransfer(ctx sdk.Context, deductFrom sdk.AccAddress, spendable sdk.Coins) error {
	standIn := make(sdk.Coins, 0, len(spendable))
	var digits uint64
	for _, c := range spendable {
		standIn = append(standIn, sdk.NewCoin(c.Denom, math.OneInt()))
		digits += uint64(len(c.Amount.String()))
	}
	cacheCtx, _ := ctx.CacheContext()
	if err := d.bank.SendCoinsFromAccountToModule(cacheCtx, deductFrom, ante.FeeRecipientModule, sdk.NewCoins(standIn...)); err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInsufficientFunds, err.Error())
	}
	ctx.GasMeter().ConsumeGas(ctx.KVGasConfig().WriteCostPerByte*digits, "simulated fee balance size")
	return nil
}
