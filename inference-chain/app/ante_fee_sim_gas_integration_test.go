package app_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/client"
	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/feegrant"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	v1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/cosmos/cosmos-sdk/x/gov/types/v1beta1"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

const simFeeKeyName = "voter"

type simFeeFixture struct {
	app        *app.App
	kr         keyring.Keyring
	voter      sdk.AccAddress
	proposalID uint64
}

func setupSimFeeFixture(t *testing.T) simFeeFixture {
	t.Helper()
	testApp := createTestApp(t)
	ctx := testApp.NewNextBlockContext(cmtproto.Header{
		Height:  testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})

	kr := keyring.NewInMemory(testApp.AppCodec())
	record, _, err := kr.NewMnemonic(simFeeKeyName, keyring.English, sdk.FullFundraiserPath, keyring.DefaultBIP39Passphrase, hd.Secp256k1)
	require.NoError(t, err)
	pub, err := record.GetPubKey()
	require.NoError(t, err)
	voter := sdk.AccAddress(pub.Address())
	fundAccount(t, ctx, testApp, voter, pub)

	govModuleAddr := authtypes.NewModuleAddress(govtypes.ModuleName)
	content, err := v1.NewLegacyContent(v1beta1.NewTextProposal("sim fee", "sim fee"), govModuleAddr.String())
	require.NoError(t, err)
	proposal, err := testApp.GovKeeper.SubmitProposal(ctx, []sdk.Msg{content}, "", "sim fee", "sim fee", voter, false)
	require.NoError(t, err)
	require.NoError(t, testApp.GovKeeper.ActivateVotingPeriod(ctx, proposal))

	commitBlock(t, testApp, nil)

	return simFeeFixture{app: testApp, kr: kr, voter: voter, proposalID: proposal.Id}
}

func commitBlock(t *testing.T, testApp *app.App, txs [][]byte) []*abci.ExecTxResult {
	t.Helper()
	res, err := testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: testApp.LastBlockHeight() + 1,
		Time:   time.Now().UTC(),
		Txs:    txs,
	})
	require.NoError(t, err)
	_, err = testApp.Commit()
	require.NoError(t, err)
	return res.TxResults
}

func (f simFeeFixture) nextBlockContext() sdk.Context {
	return f.app.NewNextBlockContext(cmtproto.Header{
		Height:  f.app.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})
}

type factoryOpt func(clienttx.Factory) clienttx.Factory

func (f simFeeFixture) factory(t *testing.T, gas uint64, gasPrices string, opts ...factoryOpt) clienttx.Factory {
	t.Helper()
	acc := f.app.AccountKeeper.GetAccount(f.app.NewContext(true), f.voter)
	require.NotNil(t, acc)
	fac := clienttx.Factory{}.
		WithTxConfig(f.app.TxConfig()).
		WithKeybase(f.kr).
		WithFromName(simFeeKeyName).
		WithSimulateAndExecute(true).
		WithChainID(TallyTestChainID).
		WithAccountNumber(acc.GetAccountNumber()).
		WithSequence(acc.GetSequence()).
		WithSignMode(signing.SignMode_SIGN_MODE_DIRECT).
		WithGas(gas).
		WithGasPrices(gasPrices)
	for _, opt := range opts {
		fac = opt(fac)
	}
	return fac
}

func (f simFeeFixture) simulateBytes(t *testing.T, bz []byte) uint64 {
	t.Helper()
	gasInfo, _, err := f.app.Simulate(bz)
	require.NoError(t, err)
	return gasInfo.GasUsed
}

func (f simFeeFixture) simulateCLI(t *testing.T, msgs []sdk.Msg, gasPrices string, opts ...factoryOpt) uint64 {
	t.Helper()
	bz, err := f.factory(t, 0, gasPrices, opts...).BuildSimTx(msgs...)
	require.NoError(t, err)
	return f.simulateBytes(t, bz)
}

func (f simFeeFixture) rawBuilder(t *testing.T, msgs []sdk.Msg, fee sdk.Coins, gas uint64) (clienttx.Factory, client.TxBuilder) {
	t.Helper()
	fac := f.factory(t, gas, "")
	builder, err := fac.BuildUnsignedTx(msgs...)
	require.NoError(t, err)
	builder.SetFeeAmount(fee)
	return fac, builder
}

func (f simFeeFixture) simulateRaw(t *testing.T, msgs []sdk.Msg, fee sdk.Coins, gas uint64) uint64 {
	t.Helper()
	_, builder := f.rawBuilder(t, msgs, fee, gas)
	record, err := f.kr.Key(simFeeKeyName)
	require.NoError(t, err)
	pub, err := record.GetPubKey()
	require.NoError(t, err)
	require.NoError(t, builder.SetSignatures(signing.SignatureV2{
		PubKey:   pub,
		Data:     &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT},
		Sequence: f.factory(t, 0, "").Sequence(),
	}))
	bz, err := f.app.TxConfig().TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	return f.simulateBytes(t, bz)
}

func (f simFeeFixture) sign(t *testing.T, fac clienttx.Factory, builder client.TxBuilder) []byte {
	t.Helper()
	require.NoError(t, clienttx.Sign(context.Background(), fac, simFeeKeyName, builder, true))
	bz, err := f.app.TxConfig().TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	return bz
}

func (f simFeeFixture) finalizeBytes(t *testing.T, bz []byte) *abci.ExecTxResult {
	t.Helper()
	results := commitBlock(t, f.app, [][]byte{bz})
	require.Len(t, results, 1)
	return results[0]
}

func (f simFeeFixture) finalize(t *testing.T, msgs []sdk.Msg, gas uint64, gasPrices string, opts ...factoryOpt) *abci.ExecTxResult {
	t.Helper()
	fac := f.factory(t, gas, gasPrices, opts...)
	builder, err := fac.BuildUnsignedTx(msgs...)
	require.NoError(t, err)
	return f.finalizeBytes(t, f.sign(t, fac, builder))
}

func (f simFeeFixture) finalizeRaw(t *testing.T, msgs []sdk.Msg, fee sdk.Coins, gas uint64) *abci.ExecTxResult {
	t.Helper()
	fac, builder := f.rawBuilder(t, msgs, fee, gas)
	return f.finalizeBytes(t, f.sign(t, fac, builder))
}

func (f simFeeFixture) voteMsg() []sdk.Msg {
	return []sdk.Msg{v1.NewMsgVote(f.voter, f.proposalID, v1.OptionYes, "")}
}

func (f simFeeFixture) setVoterBalance(t *testing.T, amount int64) {
	t.Helper()
	ctx := f.nextBlockContext()
	balance := f.app.BankKeeper.GetBalance(ctx, f.voter, inferencetypes.BaseCoin)
	excess := balance.Amount.Sub(math.NewInt(amount))
	require.True(t, excess.IsPositive())
	require.NoError(t, f.app.BankKeeper.SendCoinsFromAccountToModule(ctx, f.voter, inferencetypes.TopRewardPoolAccName, sdk.NewCoins(sdk.NewCoin(inferencetypes.BaseCoin, excess))))
	commitBlock(t, f.app, nil)
}

func (f simFeeFixture) mintToVoter(t *testing.T, coins sdk.Coins) {
	t.Helper()
	ctx := f.nextBlockContext()
	require.NoError(t, f.app.BankKeeper.MintCoins(ctx, inferencetypes.TopRewardPoolAccName, coins))
	require.NoError(t, f.app.BankKeeper.SendCoinsFromModuleToAccount(ctx, inferencetypes.TopRewardPoolAccName, f.voter, coins))
	commitBlock(t, f.app, nil)
}

func (f simFeeFixture) enableGovernanceFee(t *testing.T, price uint64) {
	t.Helper()
	ctx := f.nextBlockContext()
	params, err := f.app.InferenceKeeper.GetParams(ctx)
	require.NoError(t, err)
	fp := inferencetypes.DefaultFeeParams()
	require.Nil(t, fp.GroupByName(inferencetypes.FeeGroupGovernance))
	fp.Groups = append(fp.Groups, &inferencetypes.FeeGroup{Name: inferencetypes.FeeGroupGovernance, MinGasPrice: price})
	fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, inferencetypes.FeeGroupGovernance)
	params.FeeParams = fp
	require.NoError(t, f.app.InferenceKeeper.SetParams(ctx, params))
	commitBlock(t, f.app, nil)
}

func adjusted(gas uint64, adjustment float64) uint64 {
	return uint64(adjustment * float64(gas))
}

func requireTightEstimate(t *testing.T, simulated uint64, res *abci.ExecTxResult, slack uint64) {
	t.Helper()
	t.Logf("simulated=%d finalized=%d", simulated, res.GasUsed)
	require.Equal(t, uint32(0), res.Code, res.Log)
	require.LessOrEqual(t, uint64(res.GasUsed), simulated)
	require.Less(t, simulated-uint64(res.GasUsed), slack)
}

const estimateSlack = 3_000

func TestFeeDeductSimGas_VoluntarilyPaidVoteFitsCLIEstimate(t *testing.T) {
	f := setupSimFeeFixture(t)
	msgs := f.voteMsg()

	simulated := f.simulateCLI(t, msgs, "1ngonka")
	requireTightEstimate(t, simulated, f.finalize(t, msgs, simulated, "1ngonka"), estimateSlack)
}

func TestFeeDeductSimGas_FreeVoteIsNotOverestimated(t *testing.T) {
	f := setupSimFeeFixture(t)
	msgs := f.voteMsg()

	simulated := f.simulateCLI(t, msgs, "")
	requireTightEstimate(t, simulated, f.finalize(t, msgs, simulated, ""), estimateSlack)
}

func TestFeeDeductSimGas_ZeroCoinFeeWithGasLimitOnFreeVoteIsNotOverestimated(t *testing.T) {
	f := setupSimFeeFixture(t)
	msgs := f.voteMsg()
	zero := sdk.Coins{sdk.NewInt64Coin(inferencetypes.BaseCoin, 0)}

	simulated := f.simulateRaw(t, msgs, zero, 100_000)
	requireTightEstimate(t, simulated, f.finalizeRaw(t, msgs, zero, 100_000), estimateSlack)
}

func TestFeeDeductSimGas_MalformedZeroFeeSimulates(t *testing.T) {
	for name, fee := range map[string]sdk.Coins{
		"duplicate": {sdk.NewInt64Coin(inferencetypes.BaseCoin, 0), sdk.NewInt64Coin(inferencetypes.BaseCoin, 0)},
		"invalid":   {sdk.Coin{Denom: "0?", Amount: math.ZeroInt()}},
	} {
		t.Run(name, func(t *testing.T) {
			f := setupSimFeeFixture(t)
			msgs := f.voteMsg()

			simulated := f.simulateRaw(t, msgs, fee, 0)
			requireTightEstimate(t, simulated, f.finalizeRaw(t, msgs, fee, simulated), estimateSlack)
		})
	}
}

func TestFeeDeductSimGas_PayerWithoutFeeDenomIsNotCharged(t *testing.T) {
	f := setupSimFeeFixture(t)
	msgs := f.voteMsg()

	free := f.simulateCLI(t, msgs, "")
	missing := f.simulateCLI(t, msgs, "1ustake")
	t.Logf("free=%d missing-denom=%d", free, missing)
	require.Less(t, missing, free+200)
}

func TestFeeDeductSimGas_EnabledGroupWithEmptySimFeeFits(t *testing.T) {
	f := setupSimFeeFixture(t)
	f.enableGovernanceFee(t, 1)
	msgs := f.voteMsg()

	simulated := f.simulateCLI(t, msgs, "")
	requireTightEstimate(t, simulated, f.finalize(t, msgs, simulated, "1ngonka"), estimateSlack)
}

func TestFeeDeductSimGas_LowBalanceVoteSucceedsAtCLIAdjustment(t *testing.T) {
	f := setupSimFeeFixture(t)
	f.setVoterBalance(t, 150_000)
	msgs := f.voteMsg()

	simulated := f.simulateCLI(t, msgs, "1ngonka")
	res := f.finalize(t, msgs, adjusted(simulated, 1.5), "1ngonka")
	t.Logf("simulated=%d finalized=%d", simulated, res.GasUsed)
	require.Equal(t, uint32(0), res.Code, res.Log)
	require.LessOrEqual(t, uint64(res.GasUsed), simulated)
}

func TestFeeDeductSimGas_BalanceBoundariesFitEstimate(t *testing.T) {
	for _, balance := range []int64{999_999, 1_000_000, 1_000_001} {
		t.Run(math.NewInt(balance).String(), func(t *testing.T) {
			f := setupSimFeeFixture(t)
			f.setVoterBalance(t, balance)
			msgs := f.voteMsg()

			simulated := f.simulateCLI(t, msgs, "1ngonka")
			requireTightEstimate(t, simulated, f.finalize(t, msgs, simulated, "1ngonka"), estimateSlack)
		})
	}
}

func TestFeeDeductSimGas_LargeMultiDenomFeesFitEstimate(t *testing.T) {
	for _, n := range []int{1, 2, 6, 12} {
		t.Run(fmt.Sprintf("%d-denoms", n), func(t *testing.T) {
			f := setupSimFeeFixture(t)
			var coins sdk.Coins
			prices := make([]string, 0, n)
			for i := 0; i < n; i++ {
				denom := fmt.Sprintf("udenom%c", 'a'+i)
				coins = coins.Add(sdk.NewCoin(denom, math.NewInt(999_999_999_999_999_999)))
				prices = append(prices, "10000000000"+denom)
			}
			f.mintToVoter(t, coins)
			msgs := f.voteMsg()
			gasPrices := strings.Join(prices, ",")

			simulated := f.simulateCLI(t, msgs, gasPrices)
			requireTightEstimate(t, simulated, f.finalize(t, msgs, simulated, gasPrices), estimateSlack*uint64(n))
		})
	}
}

func TestFeeDeductSimGas_SimulateSpendAllSucceeds(t *testing.T) {
	f := setupSimFeeFixture(t)
	balance := f.app.BankKeeper.GetBalance(f.app.NewContext(true), f.voter, inferencetypes.BaseCoin)
	recipient := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	f.simulateCLI(t, []sdk.Msg{banktypes.NewMsgSend(f.voter, recipient, sdk.NewCoins(balance))}, "1ngonka")
}

func TestFeeDeductSimGas_PaidVoteWithFeeInSimulationFits(t *testing.T) {
	f := setupSimFeeFixture(t)
	msgs := f.voteMsg()

	bz, err := f.factory(t, 200_000, "1ngonka").BuildSimTx(msgs...)
	require.NoError(t, err)
	simulated := f.simulateBytes(t, bz)
	requireTightEstimate(t, simulated, f.finalize(t, msgs, simulated, "1ngonka"), estimateSlack)
}

func TestFeeDeductSimGas_FeeGranterPaysVoteWithinEstimate(t *testing.T) {
	f := setupSimFeeFixture(t)
	ctx := f.nextBlockContext()
	granterKey := secp256k1.GenPrivKey()
	granter := sdk.AccAddress(granterKey.PubKey().Address())
	fundAccount(t, ctx, f.app, granter, granterKey.PubKey())
	limit := sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 10_000_000))
	require.NoError(t, f.app.FeeGrantKeeper.GrantAllowance(ctx, granter, f.voter, &feegrant.BasicAllowance{SpendLimit: limit}))
	commitBlock(t, f.app, nil)
	f.setVoterBalance(t, 1)
	msgs := f.voteMsg()
	withGranter := func(fac clienttx.Factory) clienttx.Factory { return fac.WithFeeGranter(granter) }

	simulated := f.simulateCLI(t, msgs, "1ngonka", withGranter)
	requireTightEstimate(t, simulated, f.finalize(t, msgs, simulated, "1ngonka", withGranter), estimateSlack)
}

func TestFeeDeductSimGas_VestingPayerWithMostlyLockedCoinsFits(t *testing.T) {
	f := setupSimFeeFixture(t)
	ctx := f.nextBlockContext()
	acc := f.app.AccountKeeper.GetAccount(ctx, f.voter)
	base := authtypes.NewBaseAccount(f.voter, acc.GetPubKey(), acc.GetAccountNumber(), acc.GetSequence())
	balance := f.app.BankKeeper.GetBalance(ctx, f.voter, inferencetypes.BaseCoin)
	locked := sdk.NewCoins(sdk.NewCoin(inferencetypes.BaseCoin, balance.Amount.Sub(math.NewInt(200_000))))
	start := ctx.BlockTime().Unix()
	vesting, err := vestingtypes.NewContinuousVestingAccount(base, locked, start, start+365*24*3600)
	require.NoError(t, err)
	f.app.AccountKeeper.SetAccount(ctx, vesting)
	commitBlock(t, f.app, nil)
	spendable := f.app.BankKeeper.SpendableCoin(f.app.NewContext(true), f.voter, inferencetypes.BaseCoin)
	t.Logf("balance=%s spendable=%s", balance, spendable)
	require.True(t, spendable.Amount.LT(math.NewInt(1_000_000)))
	msgs := f.voteMsg()

	simulated := f.simulateCLI(t, msgs, "1ngonka")
	requireTightEstimate(t, simulated, f.finalize(t, msgs, simulated, "1ngonka"), estimateSlack)
}

func TestFeeDeductSimGas_UnreadableParamsFail(t *testing.T) {
	f := setupSimFeeFixture(t)
	_, builder := f.rawBuilder(t, f.voteMsg(), nil, 0)
	ctx := f.nextBlockContext()
	ctx.KVStore(f.app.GetKey(inferencetypes.StoreKey)).Set(inferencetypes.ParamsKey, []byte{0xff})
	_, err := f.app.InferenceKeeper.GetParams(ctx)
	require.Error(t, err)

	d := app.NewFeeDeductSimGasDecorator(&f.app.InferenceKeeper, f.app.AccountKeeper, f.app.BankKeeper)
	_, err = d.AnteHandle(ctx, builder.GetTx(), true, func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
		t.Error("the next decorator must not be called")
		return ctx, nil
	})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
}
