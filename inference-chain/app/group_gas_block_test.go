package app_test

import (
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// These tests run the WASM block budget through the real app: CheckTx,
// PrepareProposal, ProcessProposal, FinalizeBlock and Commit, with signed
// transactions and real balances. The unit tests in group_gas_test.go and
// group_gas_proposal_test.go cannot show what BaseApp does with the ante
// branch, the fee deduction, or the transient store at commit.
//
// Every transaction here is a MsgExecuteContract to an address with no
// contract. It passes ante and then fails in the wasm handler. That is the
// case the code comment describes: the handler failed, and the transaction
// still paid its fee and still holds its declared gas in the block budget.

const (
	blockTestGasPrice  = int64(1000)
	blockTestSixM      = uint64(6_000_000)
	blockTestFourM     = uint64(4_000_000)
	blockBudgetRefusal = "block wasm gas 6000000+6000000 exceeds 10000000"
	// noSuchContract is the wasm handler's error for a call to an address
	// with no contract. Seeing it means the transaction passed ante.
	noSuchContract = "no such contract"
)

type groupGasBlockFixture struct {
	testApp *app.App
	keys    []cryptotypes.PrivKey
	addrs   []sdk.AccAddress
}

// setupGroupGasBlock builds the app, funds n accounts, and prices and enables
// the WASM and IBC groups as the v0.2.17 upgrade does.
func setupGroupGasBlock(t *testing.T, n int) groupGasBlockFixture {
	t.Helper()
	testApp := createTestApp(t)
	ctx := testApp.NewUncachedContext(false, cmtproto.Header{
		Height:  testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})

	f := groupGasBlockFixture{testApp: testApp}
	for i := 0; i < n; i++ {
		key := secp256k1.GenPrivKey()
		addr := sdk.AccAddress(key.PubKey().Address())
		fundAccount(t, ctx, testApp, addr, key.PubKey())
		f.keys = append(f.keys, key)
		f.addrs = append(f.addrs, addr)
	}

	params, err := testApp.InferenceKeeper.GetParams(ctx)
	require.NoError(t, err)
	fp := inferencetypes.DefaultFeeParams()
	for _, name := range []string{inferencetypes.FeeGroupWasm, inferencetypes.FeeGroupIBC} {
		group := fp.GroupByName(name)
		require.NotNil(t, group)
		require.Equal(t, inferencetypes.MaxGroupGas, group.MaxGas)
		group.MinGasPrice = uint64(blockTestGasPrice)
		fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, name)
	}
	require.NoError(t, fp.Validate())
	params.FeeParams = fp
	require.NoError(t, testApp.InferenceKeeper.SetParams(ctx, params))

	f.commitBlock(t, nil)
	return f
}

func (f groupGasBlockFixture) nextHeight() int64 { return f.testApp.LastBlockHeight() + 1 }

// committed reads state as of the last commit.
func (f groupGasBlockFixture) committed() sdk.Context {
	return f.testApp.NewUncachedContext(false, cmtproto.Header{
		Height:  f.testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})
}

func (f groupGasBlockFixture) finalize(t *testing.T, txs [][]byte) *abci.ResponseFinalizeBlock {
	t.Helper()
	resp, err := f.testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.nextHeight(),
		Time:   time.Now().UTC(),
		Txs:    txs,
	})
	require.NoError(t, err)
	require.Len(t, resp.TxResults, len(txs))
	return resp
}

func (f groupGasBlockFixture) commit(t *testing.T) {
	t.Helper()
	_, err := f.testApp.Commit()
	require.NoError(t, err)
}

func (f groupGasBlockFixture) commitBlock(t *testing.T, txs [][]byte) *abci.ResponseFinalizeBlock {
	t.Helper()
	resp := f.finalize(t, txs)
	f.commit(t)
	return resp
}

func (f groupGasBlockFixture) balance(ctx sdk.Context, i int) math.Int {
	return f.testApp.BankKeeper.GetBalance(ctx, f.addrs[i], inferencetypes.BaseCoin).Amount
}

func (f groupGasBlockFixture) sequence(ctx sdk.Context, i int) uint64 {
	return f.testApp.AccountKeeper.GetAccount(ctx, f.addrs[i]).GetSequence()
}

func (f groupGasBlockFixture) wasmGasUsed(t *testing.T, ctx sdk.Context) uint64 {
	t.Helper()
	used, err := f.testApp.InferenceKeeper.BlockFeeGroupGasUsed(ctx, inferencetypes.FeeGroupWasm)
	require.NoError(t, err)
	return used
}

func wasmFee(gas uint64) math.Int { return math.NewIntFromUint64(gas).MulRaw(blockTestGasPrice) }

// signWasmTx signs a contract call from account i that declares gas and
// carries fee, at the account's committed sequence.
func (f groupGasBlockFixture) signWasmTx(t *testing.T, i int, gas uint64, fee math.Int) []byte {
	t.Helper()
	acc := f.testApp.AccountKeeper.GetAccount(f.committed(), f.addrs[i])
	require.NotNil(t, acc)

	noContract := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	msg := &wasmtypes.MsgExecuteContract{
		Sender:   f.addrs[i].String(),
		Contract: noContract.String(),
		Msg:      wasmtypes.RawContractMessage(`{}`),
	}
	fees := sdk.NewCoins()
	if fee.IsPositive() {
		fees = sdk.NewCoins(sdk.NewCoin(inferencetypes.BaseCoin, fee))
	}
	tx, err := simtestutil.GenSignedMockTx(
		rand.New(rand.NewSource(1)),
		f.testApp.TxConfig(),
		[]sdk.Msg{msg},
		fees,
		gas,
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

func requireNotGroupGasRefusal(t *testing.T, log string) {
	t.Helper()
	require.NotContains(t, log, "exceeds wasm maximum")
	require.NotContains(t, log, "block wasm gas")
	require.NotContains(t, log, "insufficient fee")
}

// Two paid 6M transactions from two accounts, in one block and then the next.
//
//   - CheckTx admits both and ProcessProposal accepts a block with both: only
//     the per-transaction ceiling applies there.
//   - FinalizeBlock passes the first through ante and refuses the second in
//     ante. The second pays no fee and keeps its sequence.
//   - The counter holds the first transaction's 6M until Commit and is empty
//     after it. The refused transaction, byte for byte, then passes ante in
//     the next block.
func TestGroupGasBlockBudget_SecondTxRefusedInAnteAndBudgetResetsNextBlock(t *testing.T) {
	f := setupGroupGasBlock(t, 2)
	fee := wasmFee(blockTestSixM)
	tx1 := f.signWasmTx(t, 0, blockTestSixM, fee)
	tx2 := f.signWasmTx(t, 1, blockTestSixM, fee)

	before := f.committed()
	balance0, balance1 := f.balance(before, 0), f.balance(before, 1)
	sequence0, sequence1 := f.sequence(before, 0), f.sequence(before, 1)
	require.Zero(t, f.wasmGasUsed(t, before))

	for _, tx := range [][]byte{tx1, tx2} {
		resp, err := f.testApp.CheckTx(&abci.RequestCheckTx{Tx: tx})
		require.NoError(t, err)
		require.Equal(t, uint32(0), resp.Code, "CheckTx applies the ceiling only; log=%q", resp.Log)
	}

	processed, err := f.testApp.ProcessProposal(&abci.RequestProcessProposal{
		Height: f.nextHeight(),
		Time:   time.Now().UTC(),
		Txs:    [][]byte{tx1, tx2},
	})
	require.NoError(t, err)
	require.Equal(t, abci.ResponseProcessProposal_ACCEPT, processed.Status,
		"a proposal of individually valid transactions is accepted")

	// Block N.
	resp := f.finalize(t, [][]byte{tx1, tx2})
	first, second := resp.TxResults[0], resp.TxResults[1]

	// The first passed ante and failed in the handler: no contract there.
	require.NotEqual(t, uint32(0), first.Code)
	require.Contains(t, first.Log, noSuchContract)
	requireNotGroupGasRefusal(t, first.Log)

	// The second was refused in ante for the block budget.
	require.Equal(t, inferencetypes.ErrFeeGroupBlockGasExceeded.ABCICode(), second.Code, "log=%q", second.Log)
	require.Equal(t, inferencetypes.ErrFeeGroupBlockGasExceeded.Codespace(), second.Codespace)
	require.Contains(t, second.Log, blockBudgetRefusal)
	require.NotContains(t, second.Log, "out of gas")

	inBlock := f.testApp.NewContext(false)
	require.Equal(t, blockTestSixM, f.wasmGasUsed(t, inBlock),
		"the first transaction holds its declared gas although its handler failed")
	require.True(t, f.balance(inBlock, 0).Equal(balance0.Sub(fee)), "the first transaction pays its fee although its handler failed")
	require.Equal(t, sequence0+1, f.sequence(inBlock, 0))
	require.True(t, f.balance(inBlock, 1).Equal(balance1), "the refused transaction is charged nothing")
	require.Equal(t, sequence1, f.sequence(inBlock, 1), "the refused transaction keeps its sequence")

	f.commit(t)

	after := f.committed()
	require.Zero(t, f.wasmGasUsed(t, after), "the counter is empty after Commit")
	require.True(t, f.balance(after, 0).Equal(balance0.Sub(fee)))
	require.True(t, f.balance(after, 1).Equal(balance1))

	// Block N+1: the same bytes that were refused now pass ante.
	resp = f.finalize(t, [][]byte{tx2})
	retried := resp.TxResults[0]
	require.Contains(t, retried.Log, noSuchContract)
	requireNotGroupGasRefusal(t, retried.Log)

	inNextBlock := f.testApp.NewContext(false)
	require.Equal(t, blockTestSixM, f.wasmGasUsed(t, inNextBlock))
	require.True(t, f.balance(inNextBlock, 1).Equal(balance1.Sub(fee)), "it pays its fee in the block that takes it")
	require.Equal(t, sequence1+1, f.sequence(inNextBlock, 1))

	f.commit(t)
	require.Zero(t, f.wasmGasUsed(t, f.committed()))
}

// A transaction that fails ante after the reservation was written does not
// hold the budget: BaseApp drops its ante branch. Here the first transaction
// declares 6M and pays no fee, and the 6M transaction after it still fits.
func TestGroupGasBlockBudget_TxThatFailsAnteHoldsNoBudget(t *testing.T) {
	f := setupGroupGasBlock(t, 3)
	fee := wasmFee(blockTestSixM)
	unpaid := f.signWasmTx(t, 0, blockTestSixM, math.ZeroInt())
	tx1 := f.signWasmTx(t, 1, blockTestSixM, fee)
	tx2 := f.signWasmTx(t, 2, blockTestSixM, fee)

	before := f.committed()
	balance0, balance1, balance2 := f.balance(before, 0), f.balance(before, 1), f.balance(before, 2)

	resp := f.finalize(t, [][]byte{unpaid, tx1, tx2})

	require.Equal(t, sdkerrors.ErrInsufficientFee.ABCICode(), resp.TxResults[0].Code, "log=%q", resp.TxResults[0].Log)
	requireNotGroupGasRefusal(t, resp.TxResults[1].Log)
	require.Contains(t, resp.TxResults[2].Log, blockBudgetRefusal)

	inBlock := f.testApp.NewContext(false)
	require.Equal(t, blockTestSixM, f.wasmGasUsed(t, inBlock), "only the transaction that passed ante is counted")
	require.True(t, f.balance(inBlock, 0).Equal(balance0))
	require.True(t, f.balance(inBlock, 1).Equal(balance1.Sub(fee)))
	require.True(t, f.balance(inBlock, 2).Equal(balance2))
	f.commit(t)
}

// Declared gas above the ceiling is refused by CheckTx and by FinalizeBlock,
// with no fee charged and nothing reserved. Simulation does not refuse declared
// gas: the SDK fee decorator skips the fee checker when it simulates, so the
// same bytes get past ante and reach the wasm handler. Simulation limits the
// gas meter instead (SimulationGroupGasDecorator).
func TestGroupGasCeiling_RefusedInCheckAndFinalizeButNotInSimulation(t *testing.T) {
	f := setupGroupGasBlock(t, 1)
	overCeiling := inferencetypes.MaxGroupGas + 1
	tx := f.signWasmTx(t, 0, overCeiling, wasmFee(overCeiling))
	const refusal = "declared gas 10000001 exceeds wasm maximum 10000000"

	check, err := f.testApp.CheckTx(&abci.RequestCheckTx{Tx: tx})
	require.NoError(t, err)
	require.Equal(t, sdkerrors.ErrInvalidGasLimit.ABCICode(), check.Code, "log=%q", check.Log)
	require.Contains(t, check.Log, refusal)
	require.NotContains(t, check.Log, "out of gas")
	require.Equal(t, 0, f.testApp.Mempool().CountTx(), "a refused transaction must not enter the mempool")

	_, _, err = f.testApp.Simulate(tx)
	require.ErrorContains(t, err, noSuchContract, "simulation must get past ante to the wasm handler")
	require.NotContains(t, err.Error(), "exceeds wasm maximum")
	require.NotErrorIs(t, err, sdkerrors.ErrInvalidGasLimit)

	before := f.committed()
	balance0, sequence0 := f.balance(before, 0), f.sequence(before, 0)

	resp := f.finalize(t, [][]byte{tx})
	require.Equal(t, sdkerrors.ErrInvalidGasLimit.ABCICode(), resp.TxResults[0].Code, "log=%q", resp.TxResults[0].Log)
	require.Contains(t, resp.TxResults[0].Log, refusal)
	require.NotContains(t, resp.TxResults[0].Log, "out of gas")

	inBlock := f.testApp.NewContext(false)
	require.Zero(t, f.wasmGasUsed(t, inBlock))
	require.True(t, f.balance(inBlock, 0).Equal(balance0), "a transaction refused for the ceiling is charged nothing")
	require.Equal(t, sequence0, f.sequence(inBlock, 0))
	f.commit(t)
}

// PrepareProposal with the app's own handler: the mempool holds three paid
// transactions of 6M, 6M and 4M. The proposal keeps what fits 10M, so the
// block it proposes has no transaction that FinalizeBlock would refuse.
func TestGroupGasPrepareProposal_LeavesOutWhatTheBlockBudgetWouldRefuse(t *testing.T) {
	f := setupGroupGasBlock(t, 3)
	tx1 := f.signWasmTx(t, 0, blockTestSixM, wasmFee(blockTestSixM))
	tx2 := f.signWasmTx(t, 1, blockTestSixM, wasmFee(blockTestSixM))
	tx3 := f.signWasmTx(t, 2, blockTestFourM, wasmFee(blockTestFourM))
	all := [][]byte{tx1, tx2, tx3}

	for _, tx := range all {
		resp, err := f.testApp.CheckTx(&abci.RequestCheckTx{Tx: tx})
		require.NoError(t, err)
		require.Equal(t, uint32(0), resp.Code, "log=%q", resp.Log)
	}

	proposal, err := f.testApp.PrepareProposal(&abci.RequestPrepareProposal{
		Height:     f.nextHeight(),
		Time:       time.Now().UTC(),
		MaxTxBytes: 1_000_000,
		Txs:        all,
	})
	require.NoError(t, err)

	require.Len(t, proposal.Txs, 2, "one of the two 6M transactions is left out")
	require.Contains(t, proposal.Txs, tx3, "the 4M transaction fits beside one 6M transaction")
	sixes := 0
	for _, tx := range proposal.Txs {
		if string(tx) == string(tx1) || string(tx) == string(tx2) {
			sixes++
		}
	}
	require.Equal(t, 1, sixes)

	resp := f.finalize(t, proposal.Txs)
	for _, result := range resp.TxResults {
		requireNotGroupGasRefusal(t, result.Log)
	}
	require.Equal(t, inferencetypes.MaxGroupGas, f.wasmGasUsed(t, f.testApp.NewContext(false)))
	f.commit(t)
}
