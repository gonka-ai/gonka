package app_test

import (
	"encoding/json"
	"math/rand"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/CosmWasm/wasmd/x/wasm/keeper/testdata"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// These tests simulate contract calls through the real app and the real
// wasmvm, with wasmd's hackatom test contract. Its cpu_loop call never
// returns: it stops only when the VM runs out of gas.

// simulationDeadline fails a test whose simulation does not return. Without a
// gas limit a looping contract runs until the process is killed.
const simulationDeadline = 2 * time.Minute

// signMsgs signs msgs from account i with zero declared gas and no fee, the
// way a client asks for a gas estimate.
func (f groupGasBlockFixture) signMsgs(t *testing.T, i int, msgs ...sdk.Msg) []byte {
	t.Helper()
	acc := f.testApp.AccountKeeper.GetAccount(f.committed(), f.addrs[i])
	require.NotNil(t, acc)
	tx, err := simtestutil.GenSignedMockTx(
		rand.New(rand.NewSource(1)),
		f.testApp.TxConfig(),
		msgs,
		sdk.NewCoins(),
		0,
		TallyTestChainID,
		[]uint64{acc.GetAccountNumber()},
		[]uint64{acc.GetSequence()},
		f.keys[i],
	)
	require.NoError(t, err)
	bz, err := f.testApp.TxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	return bz
}

// setupLoopingContract builds the app with one funded account, sets
// block.max_gas to -1 as on mainnet, and stores and instantiates hackatom.
func setupLoopingContract(t *testing.T) (f groupGasBlockFixture, codeID uint64, contract sdk.AccAddress) {
	t.Helper()
	f = setupGroupGasBlock(t, 1)
	f.unlimitedBlockGas(t)
	codeID, contract = f.storeHackatom(t)
	return f, codeID, contract
}

// unlimitedBlockGas sets block.max_gas to -1, the mainnet value. The test app
// starts at 100,000,000, and wasmd's LimitSimulationGasDecorator limits a
// simulation to block.max_gas when it is set. Left at that value, a looping
// contract would stop at 100,000,000 with or without the group limit.
func (f groupGasBlockFixture) unlimitedBlockGas(t *testing.T) {
	t.Helper()
	store := f.testApp.ConsensusParamsKeeper.ParamsStore
	params, err := store.Get(f.committed())
	require.NoError(t, err)
	params.Block.MaxGas = -1
	require.NoError(t, store.Set(f.committed(), params))
	f.commitBlock(t, nil)

	params, err = store.Get(f.committed())
	require.NoError(t, err)
	require.Equal(t, int64(-1), params.Block.MaxGas)
}

// storeHackatom stores the hackatom code and instantiates it once, both in
// committed state. Account 0 is the creator.
func (f groupGasBlockFixture) storeHackatom(t *testing.T) (codeID uint64, contract sdk.AccAddress) {
	t.Helper()
	ctx := f.committed()
	contracts := wasmkeeper.NewDefaultPermissionKeeper(&f.testApp.WasmKeeper)

	codeID, _, err := contracts.Create(ctx, f.addrs[0], testdata.HackatomContractWasm(), nil)
	require.NoError(t, err)
	contract, _, err = contracts.Instantiate(ctx, codeID, f.addrs[0], nil, f.hackatomInit(t), "hackatom", nil)
	require.NoError(t, err)

	f.commitBlock(t, nil)
	return codeID, contract
}

func (f groupGasBlockFixture) hackatomInit(t *testing.T) []byte {
	t.Helper()
	bz, err := json.Marshal(map[string]string{
		"verifier":    f.addrs[0].String(),
		"beneficiary": f.addrs[0].String(),
	})
	require.NoError(t, err)
	return bz
}

type simulationResult struct {
	gas sdk.GasInfo
	err error
}

// simulate runs Simulate and fails the test if it does not return in time.
func (f groupGasBlockFixture) simulate(t *testing.T, tx []byte) simulationResult {
	t.Helper()
	done := make(chan simulationResult, 1)
	go func() {
		gas, _, err := f.testApp.Simulate(tx)
		done <- simulationResult{gas: gas, err: err}
	}()
	select {
	case result := <-done:
		return result
	case <-time.After(simulationDeadline):
		t.Fatalf("simulation did not return within %s", simulationDeadline)
		return simulationResult{}
	}
}

// A simulated call into a contract that loops forever stops at the WASM
// group's max_gas. The transaction declares no gas and pays no fee.
func TestSimulationGroupGas_LoopingContractRunsOutOfGas(t *testing.T) {
	f, _, contract := setupLoopingContract(t)

	loop := &wasmtypes.MsgExecuteContract{
		Sender:   f.addrs[0].String(),
		Contract: contract.String(),
		Msg:      wasmtypes.RawContractMessage(`{"cpu_loop":{}}`),
	}
	started := time.Now()
	result := f.simulate(t, f.signMsgs(t, 0, loop))
	t.Logf("looping contract: simulation returned after %s, gas used %d", time.Since(started), result.gas.GasUsed)

	require.ErrorIs(t, result.err, sdkerrors.ErrOutOfGas)
	require.GreaterOrEqual(t, result.gas.GasUsed, inferencetypes.MaxGroupGas, "the whole limit was used")
	require.Less(t, result.gas.GasUsed, 2*inferencetypes.MaxGroupGas, "it must stop at the group limit, not at a larger one")
}

// The limit follows the stored max_gas: with the WASM group lowered to 2M the
// same call stops there.
func TestSimulationGroupGas_LoopingContractStopsAtALoweredLimit(t *testing.T) {
	const lowered = uint64(2_000_000)
	f, _, contract := setupLoopingContract(t)

	ctx := f.committed()
	params, err := f.testApp.InferenceKeeper.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams.GroupByName(inferencetypes.FeeGroupWasm).MaxGas = lowered
	require.NoError(t, params.FeeParams.Validate())
	require.NoError(t, f.testApp.InferenceKeeper.SetParams(ctx, params))
	f.commitBlock(t, nil)

	loop := &wasmtypes.MsgExecuteContract{
		Sender:   f.addrs[0].String(),
		Contract: contract.String(),
		Msg:      wasmtypes.RawContractMessage(`{"cpu_loop":{}}`),
	}
	result := f.simulate(t, f.signMsgs(t, 0, loop))

	require.ErrorIs(t, result.err, sdkerrors.ErrOutOfGas)
	require.GreaterOrEqual(t, result.gas.GasUsed, lowered)
	require.Less(t, result.gas.GasUsed, inferencetypes.MaxGroupGas, "it must stop at the lowered limit, not the compiled one")
}

// A contract call that needs less than the limit simulates as before and
// returns its gas estimate.
func TestSimulationGroupGas_CallUnderTheLimitReturnsItsEstimate(t *testing.T) {
	f, codeID, _ := setupLoopingContract(t)

	instantiate := &wasmtypes.MsgInstantiateContract{
		Sender: f.addrs[0].String(),
		CodeID: codeID,
		Label:  "second instance",
		Msg:    f.hackatomInit(t),
	}
	result := f.simulate(t, f.signMsgs(t, 0, instantiate))

	require.NoError(t, result.err)
	require.NotZero(t, result.gas.GasUsed)
	require.Less(t, result.gas.GasUsed, inferencetypes.MaxGroupGas)
}

// Simulate and the block charge the same ante gas. TxParamsCacheDecorator must follow
// SimulationGroupGasDecorator and SignerAccountSizeDecorator, or their off-meter params
// reads fill the cache.
func TestSimulationGroupGas_AppAnteChargesTheSameGasAsTheBlock(t *testing.T) {
	f := setupGroupGasBlock(t, 2)
	acc := f.testApp.AccountKeeper.GetAccount(f.committed(), f.addrs[0])
	send := banktypes.NewMsgSend(f.addrs[0], f.addrs[1], sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)))
	params, err := f.testApp.InferenceKeeper.GetParams(f.committed())
	require.NoError(t, err)
	const gas = 1_000_000
	price := params.FeeParams.EnabledPayingPrice([]sdk.Msg{send}, inferencetypes.IsNetworkDuty)
	fee := sdk.NewCoins(sdk.NewCoin(inferencetypes.BaseCoin, sdkmath.NewIntFromUint64(gas*price)))
	signed, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), f.testApp.TxConfig(),
		[]sdk.Msg{send}, fee, gas, TallyTestChainID,
		[]uint64{acc.GetAccountNumber()}, []uint64{acc.GetSequence()}, f.keys[0])
	require.NoError(t, err)

	anteGas := func(simulate bool) storetypes.Gas {
		ctx, _ := f.committed().CacheContext()
		cp, err := f.testApp.ConsensusParamsKeeper.ParamsStore.Get(ctx)
		require.NoError(t, err)
		ctx, err = f.testApp.AnteHandler()(ctx.WithConsensusParams(cp), signed, simulate)
		require.NoError(t, err)
		return ctx.GasMeter().GasConsumed()
	}
	block := anteGas(false)
	require.NotZero(t, block)
	require.Equal(t, block, anteGas(true))

	// SignerAccountSizeDecorator reads the params off the meter too: a tx still pays for one read.
	paramsRead := func() storetypes.Gas {
		ctx := f.committed().WithGasMeter(storetypes.NewInfiniteGasMeter())
		_, err := f.testApp.InferenceKeeper.GetParams(ctx)
		require.NoError(t, err)
		return ctx.GasMeter().GasConsumed()
	}
	small := paramsRead()
	for i := 0; i < 20; i++ {
		params.DevshardEscrowParams.AllowedCreatorAddresses = append(params.DevshardEscrowParams.AllowedCreatorAddresses, f.addrs[1].String())
	}
	require.NoError(t, f.testApp.InferenceKeeper.SetParams(f.committed(), params))
	f.commitBlock(t, nil)
	grown := paramsRead() - small
	require.NotZero(t, grown)
	require.Equal(t, block+grown, anteGas(false))
}
