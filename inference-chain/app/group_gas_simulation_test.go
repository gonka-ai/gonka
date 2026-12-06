package app

import (
	"math"
	"testing"

	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authztypes "github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	blstypes "github.com/productscience/inference/x/bls/types"
	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// These tests call SimulationGroupGasDecorator directly, on the keeper test
// store, and read the gas meter it hands to the next decorator. They do not
// run a contract. group_gas_simulation_app_test.go runs a looping contract
// through the real app.

const unlimitedGas = uint64(math.MaxUint64)

// simulationKeeper is a keeper whose stored params carry fp.
func simulationKeeper(t *testing.T, fp *inferencetypes.FeeParams) (*inferencemodulekeeper.Keeper, sdk.Context) {
	t.Helper()
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))
	return &k, ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
}

// simulationMeter runs the decorator and returns the meter the next decorator
// gets.
func simulationMeter(t *testing.T, k *inferencemodulekeeper.Keeper, ctx sdk.Context, msgs []sdk.Msg, simulate bool) (storetypes.GasMeter, error) {
	t.Helper()
	var meter storetypes.GasMeter
	_, err := SimulationGroupGasDecorator{InferenceKeeper: k}.AnteHandle(ctx, testFeeTx{msgs: msgs}, simulate,
		func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
			meter = ctx.GasMeter()
			return ctx, nil
		})
	if err == nil {
		require.NotNil(t, meter, "the next decorator must be called")
	}
	return meter, err
}

func execOf(msgs ...sdk.Msg) sdk.Msg {
	exec := authztypes.NewMsgExec(sdk.AccAddress("granteeaddr________"), msgs)
	return &exec
}

func TestSimulationGroupGas_LimitsATransactionThatTouchesACappedGroup(t *testing.T) {
	cases := []struct {
		name string
		msgs []sdk.Msg
		want uint64
	}{
		{name: "wasm", msgs: wasmMsgs(), want: groupGasCeiling},
		{name: "ibc", msgs: ibcMsgs(), want: groupGasCeiling},
		{name: "wasm and ibc", msgs: wasmAndIbcMsgs(), want: groupGasCeiling},
		{name: "wasm beside a bank send", msgs: append(bankMsgs(), wasmMsgs()...), want: groupGasCeiling},
		{name: "wasm inside authz exec", msgs: []sdk.Msg{execOf(wasmMsgs()...)}, want: groupGasCeiling},
		{name: "wasm inside nested authz exec", msgs: []sdk.Msg{execOf(execOf(wasmMsgs()...))}, want: groupGasCeiling},
		{name: "bank send", msgs: bankMsgs(), want: unlimitedGas},
		{name: "bank send inside authz exec", msgs: []sdk.Msg{execOf(bankMsgs()...)}, want: unlimitedGas},
		{name: "dkg dealer part", msgs: []sdk.Msg{&blstypes.MsgSubmitDealerPart{}}, want: unlimitedGas},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, ctx := simulationKeeper(t, cappedFeeParams(t))
			meter, err := simulationMeter(t, k, ctx, tc.msgs, true)
			require.NoError(t, err)
			require.Equal(t, tc.want, meter.Limit())
			require.Zero(t, meter.GasConsumed(), "the decorator itself must not use the transaction's gas")
		})
	}
}

// Outside simulation the meter is the one the transaction declared. The fee
// checker applies the ceiling there.
func TestSimulationGroupGas_OnlyInSimulation(t *testing.T) {
	for _, mode := range []sdk.ExecMode{sdk.ExecModeCheck, sdk.ExecModeReCheck, sdk.ExecModeFinalize} {
		k, ctx := simulationKeeper(t, cappedFeeParams(t))
		declared := storetypes.NewGasMeter(50_000_000)
		meter, err := simulationMeter(t, k, ctx.WithExecMode(mode).WithGasMeter(declared), wasmMsgs(), false)
		require.NoError(t, err)
		require.Same(t, declared, meter, "mode %d", mode)
	}
}

// The limit is the group's stored max_gas, so it follows a governance change.
// A transaction in two groups gets the lower of the two.
func TestSimulationGroupGas_FollowsTheStoredLimit(t *testing.T) {
	const lowered = uint64(5_000_000)
	fp := cappedFeeParams(t)
	fp.GroupByName(inferencetypes.FeeGroupWasm).MaxGas = lowered
	require.NoError(t, fp.Validate())
	k, ctx := simulationKeeper(t, fp)

	for name, tc := range map[string]struct {
		msgs []sdk.Msg
		want uint64
	}{
		"wasm":         {msgs: wasmMsgs(), want: lowered},
		"ibc":          {msgs: ibcMsgs(), want: groupGasCeiling},
		"wasm and ibc": {msgs: wasmAndIbcMsgs(), want: lowered},
	} {
		meter, err := simulationMeter(t, k, ctx, tc.msgs, true)
		require.NoError(t, err, name)
		require.Equal(t, tc.want, meter.Limit(), name)
	}
}

// The default tree carries both ceilings and enables neither group. The limit
// does not depend on the group being priced.
func TestSimulationGroupGas_AppliesWhenTheGroupIsNotPriced(t *testing.T) {
	fp := inferencetypes.DefaultFeeParams()
	require.NotContains(t, fp.EnabledFeeGroups, inferencetypes.FeeGroupWasm)
	k, ctx := simulationKeeper(t, fp)

	meter, err := simulationMeter(t, k, ctx, wasmMsgs(), true)
	require.NoError(t, err)
	require.Equal(t, groupGasCeiling, meter.Limit())
}

// wasmd's LimitSimulationGasDecorator runs first and installs the node's own
// wasm.simulation_gas_limit when one is set. A lower one is kept.
func TestSimulationGroupGas_KeepsALowerLimitThatIsAlreadySet(t *testing.T) {
	k, ctx := simulationKeeper(t, cappedFeeParams(t))

	lower := storetypes.NewGasMeter(1_000_000)
	meter, err := simulationMeter(t, k, ctx.WithGasMeter(lower), wasmMsgs(), true)
	require.NoError(t, err)
	require.Same(t, lower, meter)

	meter, err = simulationMeter(t, k, ctx.WithGasMeter(storetypes.NewGasMeter(50_000_000)), wasmMsgs(), true)
	require.NoError(t, err)
	require.Equal(t, groupGasCeiling, meter.Limit())
}

// A WASM or IBC message with no ceiling to apply is refused, as the fee
// checker refuses it outside simulation. Other messages are not affected.
func TestSimulationGroupGas_FailsClosed(t *testing.T) {
	t.Run("group missing from the stored params", func(t *testing.T) {
		k, ctx := simulationKeeper(t, withoutCappedGroups(t))
		for _, msgs := range [][]sdk.Msg{wasmMsgs(), ibcMsgs(), {execOf(wasmMsgs()...)}} {
			_, err := simulationMeter(t, k, ctx, msgs, true)
			require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
			require.ErrorContains(t, err, "fee group ceiling is missing")
		}
		meter, err := simulationMeter(t, k, ctx, bankMsgs(), true)
		require.NoError(t, err)
		require.Equal(t, unlimitedGas, meter.Limit())
	})

	t.Run("no fee params", func(t *testing.T) {
		k, ctx := simulationKeeper(t, nil)
		_, err := simulationMeter(t, k, ctx, wasmMsgs(), true)
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "fee params are missing")
	})

	t.Run("no keeper", func(t *testing.T) {
		ctx := newTestContext().WithGasMeter(storetypes.NewInfiniteGasMeter())
		_, err := simulationMeter(t, nil, ctx, wasmMsgs(), true)
		require.ErrorContains(t, err, "fee params are missing")

		meter, err := simulationMeter(t, nil, ctx, bankMsgs(), true)
		require.NoError(t, err)
		require.Equal(t, unlimitedGas, meter.Limit())
	})

	t.Run("authz exec nested too deep to classify", func(t *testing.T) {
		k, ctx := simulationKeeper(t, cappedFeeParams(t))
		msg := wasmMsgs()[0]
		for i := 0; i <= maxFeeExecDepth; i++ {
			msg = execOf(msg)
		}
		_, err := simulationMeter(t, k, ctx, []sdk.Msg{msg}, true)
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "nested MsgExec exceeds max depth")
	})
}

// Reading the params costs gas on the meter it is read with. The decorator
// reads them on a meter of its own, so a transaction that keeps its meter
// gets the same simulated gas as before.
func TestSimulationGroupGas_ParamsReadIsNotChargedToTheTransaction(t *testing.T) {
	k, ctx := simulationKeeper(t, cappedFeeParams(t))

	probe := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err := k.GetParams(probe)
	require.NoError(t, err)
	require.NotZero(t, probe.GasMeter().GasConsumed(), "the params read must cost gas for this test to mean anything")

	own := storetypes.NewInfiniteGasMeter()
	meter, err := simulationMeter(t, k, ctx.WithGasMeter(own), bankMsgs(), true)
	require.NoError(t, err)
	require.Same(t, own, meter)
	require.Zero(t, own.GasConsumed())
}

// The limited meter is an ordinary SDK gas meter: gas past the limit panics
// with ErrorOutOfGas, which BaseApp turns into an out-of-gas error.
func TestSimulationGroupGas_GasPastTheLimitIsOutOfGas(t *testing.T) {
	k, ctx := simulationKeeper(t, cappedFeeParams(t))
	meter, err := simulationMeter(t, k, ctx, wasmMsgs(), true)
	require.NoError(t, err)

	meter.ConsumeGas(groupGasCeiling, "at the limit")
	require.False(t, meter.IsPastLimit())
	require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "past the limit"}, func() {
		meter.ConsumeGas(1, "past the limit")
	})
}

// In the ante order the params cache comes after this decorator, so its
// off-meter read leaves the handler's first params read charged in Simulate,
// as the fee checker's read is in the block.
func TestSimulationGroupGas_HandlerParamsReadStaysChargedBehindTheCache(t *testing.T) {
	k, ctx := simulationKeeper(t, cappedFeeParams(t))
	var handlerGas storetypes.Gas
	terminal := func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
		start := ctx.GasMeter().GasConsumed()
		_, err := k.GetParams(ctx)
		handlerGas = ctx.GasMeter().GasConsumed() - start
		return ctx, err
	}
	chain := sdk.ChainAnteDecorators(SimulationGroupGasDecorator{InferenceKeeper: k}, TxParamsCacheDecorator{}, terminalDecorator(terminal))
	_, err := chain(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()), testFeeTx{msgs: bankMsgs()}, true)
	require.NoError(t, err)
	require.NotZero(t, handlerGas, "the handler's params read must be charged in Simulate")
}

type terminalDecorator sdk.AnteHandler

func (d terminalDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, _ sdk.AnteHandler) (sdk.Context, error) {
	return d(ctx, tx, simulate)
}
