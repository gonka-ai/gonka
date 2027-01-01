package app

import (
	"context"
	"errors"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/collections"
	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/store/v2"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"

	"github.com/productscience/inference/testutil"
	keepertest "github.com/productscience/inference/testutil/keeper"
	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

type fixedAuthParams struct{}

func (fixedAuthParams) GetParams(context.Context) authtypes.Params { return authtypes.DefaultParams() }

type simSend struct {
	from   sdk.AccAddress
	module string
	amt    sdk.Coins
}

type recordingBank struct {
	balances sdk.Coins
	sends    []simSend
	fail     bool
}

func (b *recordingBank) SendCoinsFromAccountToModule(_ context.Context, from sdk.AccAddress, module string, amt sdk.Coins) error {
	b.sends = append(b.sends, simSend{from: from, module: module, amt: amt})
	if b.fail {
		return errors.New("insufficient funds")
	}
	return nil
}

func (b *recordingBank) SpendableCoin(_ context.Context, _ sdk.AccAddress, denom string) sdk.Coin {
	return sdk.NewCoin(denom, b.balances.AmountOf(denom))
}

type simPayerTx struct {
	testFeeTx
	payer   sdk.AccAddress
	granter sdk.AccAddress
}

func (t simPayerTx) FeePayer() []byte { return t.payer }
func (t simPayerTx) FeeGranter() []byte {
	if t.granter == nil {
		return nil
	}
	return t.granter
}

var (
	simTestPayer   = sdk.AccAddress("sim-fee-payer-______")
	simTestGranter = sdk.AccAddress("sim-fee-granter-____")
	zeroNgonkaFee  = sdk.Coins{sdk.NewInt64Coin(inferencetypes.BaseCoin, 0)}
	millionNgonka  = sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1_000_000))
)

func newSimFeeDecorator(bank *recordingBank) FeeDeductSimGasDecorator {
	return FeeDeductSimGasDecorator{auth: fixedAuthParams{}, bank: bank}
}

func simFeeContext(t *testing.T) sdk.Context {
	t.Helper()
	db := dbm.NewMemDB()
	ms := store.NewCommitMultiStore(db, log.NewTestLogger(t))
	require.NoError(t, ms.LoadLatestVersion())
	return sdk.NewContext(ms.CacheMultiStore(), cmtproto.Header{Height: 100}, false, log.NewNopLogger())
}

func runSimFee(t *testing.T, d FeeDeductSimGasDecorator, ctx sdk.Context, tx sdk.Tx, simulate bool) storetypes.Gas {
	t.Helper()
	ctx = ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	nextCalled := false
	_, err := d.AnteHandle(ctx, tx, simulate, func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
		nextCalled = true
		return ctx, nil
	})
	require.NoError(t, err)
	require.True(t, nextCalled)
	return ctx.GasMeter().GasConsumed()
}

func simFeeError(t *testing.T, d FeeDeductSimGasDecorator, ctx sdk.Context, tx sdk.Tx) error {
	t.Helper()
	_, err := d.AnteHandle(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()), tx, true, func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
		t.Error("the next decorator must not be called")
		return ctx, nil
	})
	return err
}

func paramsReadGas(t *testing.T, k *inferencemodulekeeper.Keeper, ctx sdk.Context) storetypes.Gas {
	t.Helper()
	ctx = ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.NotZero(t, ctx.GasMeter().GasConsumed())
	return ctx.GasMeter().GasConsumed()
}

func zeroFeeTx(fee sdk.Coins) simPayerTx {
	return simPayerTx{payer: simTestPayer, testFeeTx: testFeeTx{fee: fee}}
}

func TestFeeDeductSimGasDecorator_ZeroCoinFeeChargesTransferAndPadding(t *testing.T) {
	bank := &recordingBank{balances: millionNgonka}
	gas := runSimFee(t, newSimFeeDecorator(bank), simFeeContext(t), zeroFeeTx(zeroNgonkaFee), true)

	require.Len(t, bank.sends, 1)
	require.Equal(t, simTestPayer, bank.sends[0].from)
	require.Equal(t, ante.FeeRecipientModule, bank.sends[0].module)
	require.Equal(t, sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)), bank.sends[0].amt)
	require.Equal(t, storetypes.Gas(16*10+7*30), gas)
}

func TestFeeDeductSimGasDecorator_PaddingGrowsWithBalanceDigits(t *testing.T) {
	small := runSimFee(t, newSimFeeDecorator(&recordingBank{balances: millionNgonka}), simFeeContext(t), zeroFeeTx(zeroNgonkaFee), true)
	big := sdk.NewCoins(sdk.NewCoin(inferencetypes.BaseCoin, math.NewInt(999_999_999_999_999_999)))
	large := runSimFee(t, newSimFeeDecorator(&recordingBank{balances: big}), simFeeContext(t), zeroFeeTx(zeroNgonkaFee), true)

	require.Equal(t, storetypes.Gas(11*10+11*30), large-small)
}

func TestFeeDeductSimGasDecorator_ModelsEveryZeroCoinDenom(t *testing.T) {
	bank := &recordingBank{balances: sdk.NewCoins(sdk.NewInt64Coin("uabc", 5), sdk.NewInt64Coin(inferencetypes.BaseCoin, 5))}
	fee := sdk.Coins{sdk.NewInt64Coin("uabc", 0), sdk.NewInt64Coin(inferencetypes.BaseCoin, 0)}
	runSimFee(t, newSimFeeDecorator(bank), simFeeContext(t), zeroFeeTx(fee), true)

	require.Len(t, bank.sends, 1)
	require.Equal(t, sdk.NewCoins(sdk.NewInt64Coin("uabc", 1), sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)), bank.sends[0].amt)
}

func TestFeeDeductSimGasDecorator_MalformedZeroFeeIsIgnored(t *testing.T) {
	for name, fee := range map[string]sdk.Coins{
		"duplicate": {sdk.NewInt64Coin(inferencetypes.BaseCoin, 0), sdk.NewInt64Coin(inferencetypes.BaseCoin, 0)},
		"invalid":   {sdk.Coin{Denom: "0?", Amount: math.ZeroInt()}},
	} {
		t.Run(name, func(t *testing.T) {
			bank := &recordingBank{balances: millionNgonka}
			gas := runSimFee(t, newSimFeeDecorator(bank), simFeeContext(t), zeroFeeTx(fee), true)

			require.Empty(t, bank.sends)
			require.Zero(t, gas)
		})
	}
}

func TestFeeDeductSimGasDecorator_ZeroCoinWithGasLimitIsNotAnEstimate(t *testing.T) {
	bank := &recordingBank{balances: millionNgonka}
	tx := simPayerTx{payer: simTestPayer, testFeeTx: testFeeTx{fee: zeroNgonkaFee, gas: 100_000}}
	gas := runSimFee(t, newSimFeeDecorator(bank), simFeeContext(t), tx, true)

	require.Empty(t, bank.sends)
	require.Zero(t, gas)
}

func TestFeeDeductSimGasDecorator_PayerWithoutFeeDenomIsSkipped(t *testing.T) {
	bank := &recordingBank{balances: millionNgonka}
	gas := runSimFee(t, newSimFeeDecorator(bank), simFeeContext(t), zeroFeeTx(sdk.Coins{sdk.NewInt64Coin("ustake", 0)}), true)

	require.Empty(t, bank.sends)
	require.Zero(t, gas)
}

func TestFeeDeductSimGasDecorator_ChargesGranterWhenSet(t *testing.T) {
	bank := &recordingBank{balances: millionNgonka}
	tx := simPayerTx{payer: simTestPayer, granter: simTestGranter, testFeeTx: testFeeTx{fee: zeroNgonkaFee}}
	runSimFee(t, newSimFeeDecorator(bank), simFeeContext(t), tx, true)

	require.Len(t, bank.sends, 1)
	require.Equal(t, simTestGranter, bank.sends[0].from)
}

func TestFeeDeductSimGasDecorator_EmptyFeeFollowsFeeGroup(t *testing.T) {
	for name, tc := range map[string]struct {
		msgs  []sdk.Msg
		sends int
		extra storetypes.Gas
	}{
		"paying group":   {msgs: bankMsgs(), sends: 1, extra: 29*10 + 7*30},
		"paying in exec": {msgs: []sdk.Msg{execOf(bankMsgs()...)}, sends: 1, extra: 29*10 + 7*30},
		"free group":     {msgs: []sdk.Msg{&govv1.MsgVote{}}},
	} {
		t.Run(name, func(t *testing.T) {
			k, ctx := simulationKeeper(t, inferencetypes.DefaultFeeParams())
			bank := &recordingBank{balances: millionNgonka}
			d := newSimFeeDecorator(bank)
			d.ik = k
			tx := zeroFeeTx(nil)
			tx.msgs = tc.msgs
			gas := runSimFee(t, d, ctx, tx, true)

			require.Len(t, bank.sends, tc.sends)
			require.Equal(t, paramsReadGas(t, k, ctx)+tc.extra, gas)
		})
	}
}

func TestFeeDeductSimGasDecorator_UnclassifiableMsgExecFails(t *testing.T) {
	k, ctx := simulationKeeper(t, inferencetypes.DefaultFeeParams())
	bank := &recordingBank{balances: millionNgonka}
	d := newSimFeeDecorator(bank)
	d.ik = k
	tx := zeroFeeTx(nil)
	tx.msgs = []sdk.Msg{execOf()}

	err := simFeeError(t, d, ctx, tx)
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "empty MsgExec")
	require.Empty(t, bank.sends)
}

func TestFeeDeductSimGasDecorator_LiquidityPoolBypassChargesOnlyParamsRead(t *testing.T) {
	k, ctx := simulationKeeper(t, inferencetypes.DefaultFeeParams())
	require.NoError(t, k.SetLiquidityPool(ctx, inferencetypes.LiquidityPool{Address: testPoolAddress, CodeId: 2}))
	require.NoError(t, k.SetWrappedTokenCodeID(ctx, 1))
	require.NoError(t, k.SetIBCTradeApprovedToken(ctx, inferencetypes.BridgeTokenReference{
		ChainId:         "cosmoshub-4",
		ContractAddress: "ibc/USDT",
	}))
	require.NoError(t, k.SetIBCTokenMetadata(ctx, "cosmoshub-4", "ibc/USDT", inferencetypes.BridgeTokenMetadata{
		Name: "Tether", Symbol: "USDT", Decimals: 6,
	}))
	bank := &recordingBank{balances: millionNgonka}
	d := newSimFeeDecorator(bank)
	d.ik = k
	tx := zeroFeeTx(zeroNgonkaFee)
	tx.msgs = []sdk.Msg{&wasmtypes.MsgExecuteContract{
		Sender:   "gonka1sender",
		Contract: testPoolAddress,
		Msg:      []byte(`{"purchase_with_native":{}}`),
		Funds:    ibcCoins(1_000),
	}}

	var gas storetypes.Gas
	_, err := LiquidityPoolFeeBypassDecorator{InferenceKeeper: k}.AnteHandle(ctx, tx, true, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		require.True(t, IsNetworkDutyBypassed(ctx))
		gas = runSimFee(t, d, ctx, tx, simulate)
		return ctx, nil
	})
	require.NoError(t, err)

	require.Empty(t, bank.sends)
	require.Equal(t, paramsReadGas(t, k, ctx), gas)
}

func TestFeeDeductSimGasDecorator_NonZeroFeeIsLeftToSDK(t *testing.T) {
	bank := &recordingBank{balances: millionNgonka}
	tx := simPayerTx{payer: simTestPayer, testFeeTx: testFeeTx{fee: sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 5)), gas: 5}}
	gas := runSimFee(t, newSimFeeDecorator(bank), simFeeContext(t), tx, true)

	require.Empty(t, bank.sends)
	require.Zero(t, gas)
}

func TestFeeDeductSimGasDecorator_SkipsOutsideSimulate(t *testing.T) {
	bank := &recordingBank{balances: millionNgonka}
	gas := runSimFee(t, newSimFeeDecorator(bank), simFeeContext(t), zeroFeeTx(zeroNgonkaFee), false)

	require.Empty(t, bank.sends)
	require.Zero(t, gas)
}

func TestFeeDeductSimGasDecorator_SkipsFeeBypassedTx(t *testing.T) {
	bank := &recordingBank{balances: millionNgonka}
	ctx := simFeeContext(t).WithValue(networkDutyFeeBypassKey{}, true)
	gas := runSimFee(t, newSimFeeDecorator(bank), ctx, zeroFeeTx(zeroNgonkaFee), true)

	require.Empty(t, bank.sends)
	require.Zero(t, gas)
}

func TestFeeDeductSimGasDecorator_BypassedDutyMatchesFeeCheckerGas(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.Participants.Set(ctx, sdk.MustAccAddressFromBech32(testutil.Creator),
		inferencetypes.Participant{Index: testutil.Creator, Address: testutil.Creator, Weight: -1}))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, dutyTestEpoch))
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(dutyTestEpoch, sdk.MustAccAddressFromBech32(testutil.Creator))))
	cdc := testMsgCodec(t)
	bypass := NetworkDutyFeeBypassDecorator{InferenceKeeper: &k, Codec: cdc}
	tx := zeroFeeTx(zeroNgonkaFee)
	tx.msgs = []sdk.Msg{&inferencetypes.MsgClaimRewards{Creator: testutil.Creator}}

	checkerCtx := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err := bypass.AnteHandle(checkerCtx, tx, false, func(ctx sdk.Context, tx sdk.Tx, _ bool) (sdk.Context, error) {
		require.True(t, IsNetworkDutyBypassed(ctx))
		_, _, err := GonkaFeeChecker(&k, cdc)(ctx, tx)
		return ctx, err
	})
	require.NoError(t, err)

	bank := &recordingBank{balances: millionNgonka}
	d := newSimFeeDecorator(bank)
	d.ik = &k
	var simulated storetypes.Gas
	_, err = bypass.AnteHandle(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()), tx, true, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		simulated = runSimFee(t, d, ctx, tx, simulate)
		return ctx, nil
	})
	require.NoError(t, err)

	require.Empty(t, bank.sends)
	require.NotZero(t, simulated)
	require.Equal(t, checkerCtx.GasMeter().GasConsumed(), simulated)
}

func TestFeeDeductSimGasDecorator_FailedTransferFails(t *testing.T) {
	bank := &recordingBank{balances: millionNgonka, fail: true}
	err := simFeeError(t, newSimFeeDecorator(bank), simFeeContext(t), zeroFeeTx(zeroNgonkaFee))

	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFunds)
	require.Len(t, bank.sends, 1)
}

func TestNewFeeDeductSimGasDecorator_RejectsBankWithoutSpendableCoin(t *testing.T) {
	type sendOnly struct{ feeSimAuthParams }
	require.Nil(t, NewFeeDeductSimGasDecorator(nil, fixedAuthParams{}, sendOnly{}).bank)
	require.NotNil(t, NewFeeDeductSimGasDecorator(nil, fixedAuthParams{}, &recordingBank{}).bank)
}
