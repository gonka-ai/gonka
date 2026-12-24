package app

import (
	"testing"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// These tests call enforceDeclaredGroupGas and the fee checker directly, on
// the keeper test store. They show what the function does in each exec mode
// and what it leaves in the block counter. They do not run BaseApp: the ante
// branch that BaseApp commits or discards, and the fee deduction itself, are
// SDK code that these tests do not exercise.

const (
	groupGasCeiling = inferencetypes.MaxGroupGas
	sixMillionGas   = uint64(6_000_000)
	fourMillionGas  = uint64(4_000_000)
	groupGasPrice   = uint64(1000)
)

// cappedFeeParams is the fee tree after the v0.2.17 upgrade: the default
// tree's WASM and IBC groups, priced and enabled. The default tree already
// carries both ceilings.
func cappedFeeParams(t *testing.T) *inferencetypes.FeeParams {
	t.Helper()
	fp := inferencetypes.DefaultFeeParams()
	for _, name := range []string{inferencetypes.FeeGroupWasm, inferencetypes.FeeGroupIBC} {
		group := fp.GroupByName(name)
		require.NotNil(t, group, "default tree must carry the %s group", name)
		require.Equal(t, groupGasCeiling, group.MaxGas)
		group.MinGasPrice = groupGasPrice
		fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, name)
	}
	require.NoError(t, fp.Validate())
	return fp
}

// withoutCappedGroups is a tree that has no WASM or IBC group at all, such as
// one written before the upgrade.
func withoutCappedGroups(t *testing.T) *inferencetypes.FeeParams {
	t.Helper()
	fp := inferencetypes.DefaultFeeParams()
	kept := fp.Groups[:0]
	for _, group := range fp.Groups {
		if !inferencetypes.IsRequiredCappedFeeGroup(group.Name) {
			kept = append(kept, group)
		}
	}
	fp.Groups = kept
	require.Nil(t, fp.GroupByName(inferencetypes.FeeGroupWasm))
	require.Nil(t, fp.GroupByName(inferencetypes.FeeGroupIBC))
	return fp
}

func wasmMsgs() []sdk.Msg { return []sdk.Msg{&wasmtypes.MsgExecuteContract{}} }
func ibcMsgs() []sdk.Msg  { return []sdk.Msg{&ibctransfertypes.MsgTransfer{}} }
func bankMsgs() []sdk.Msg { return []sdk.Msg{&banktypes.MsgSend{}} }
func wasmAndIbcMsgs() []sdk.Msg {
	return []sdk.Msg{&wasmtypes.MsgExecuteContract{}, &ibctransfertypes.MsgTransfer{}}
}

func groupGasUsed(t *testing.T, ctx sdk.Context, k *inferencemodulekeeper.Keeper, name string) uint64 {
	t.Helper()
	used, err := k.BlockFeeGroupGasUsed(ctx, name)
	require.NoError(t, err)
	return used
}

// requireOverCeiling checks the refusal for declared gas above a group's
// ceiling. It must not read as "out of gas": a client that raises its gas
// limit on that text would ask for more of the gas that was refused.
func requireOverCeiling(t *testing.T, err error, contains string) {
	t.Helper()
	require.ErrorIs(t, err, sdkerrors.ErrInvalidGasLimit)
	require.NotErrorIs(t, err, sdkerrors.ErrOutOfGas)
	require.ErrorContains(t, err, contains)
	require.NotContains(t, err.Error(), "out of gas")
}

// requireBlockBudgetFull checks the refusal for a full block budget.
func requireBlockBudgetFull(t *testing.T, err error, contains string) {
	t.Helper()
	require.ErrorIs(t, err, inferencetypes.ErrFeeGroupBlockGasExceeded)
	require.NotErrorIs(t, err, sdkerrors.ErrOutOfGas)
	require.ErrorContains(t, err, contains)
	require.NotContains(t, err.Error(), "out of gas")
}

func TestGroupGasTestMessagesAreInTheExpectedGroups(t *testing.T) {
	require.Equal(t, inferencetypes.FeeGroupWasm, inferencetypes.FeeGroupOf(wasmMsgs()[0]))
	require.Equal(t, inferencetypes.FeeGroupIBC, inferencetypes.FeeGroupOf(ibcMsgs()[0]))
	require.Equal(t, inferencetypes.FeeGroupCosmos, inferencetypes.FeeGroupOf(bankMsgs()[0]))
}

// Every mode applies the per-transaction ceiling. Only FinalizeBlock reserves
// the declared gas against the block budget.
//
// The simulate row is the function's own behaviour when it is called. The
// function comment says simulation applies neither limit because the SDK fee
// decorator skips the fee checker when it simulates. That skip is SDK code
// and is not exercised here.
func TestEnforceDeclaredGroupGas_ExecModes(t *testing.T) {
	cases := []struct {
		name     string
		mode     sdk.ExecMode
		reserves bool
	}{
		{name: "check", mode: sdk.ExecModeCheck},
		{name: "recheck", mode: sdk.ExecModeReCheck},
		{name: "simulate", mode: sdk.ExecModeSimulate},
		{name: "prepare proposal", mode: sdk.ExecModePrepareProposal},
		{name: "process proposal", mode: sdk.ExecModeProcessProposal},
		{name: "vote extension", mode: sdk.ExecModeVoteExtension},
		{name: "verify vote extension", mode: sdk.ExecModeVerifyVoteExtension},
		{name: "finalize", mode: sdk.ExecModeFinalize, reserves: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, baseCtx := keepertest.InferenceKeeper(t)
			ctx := baseCtx.WithExecMode(tc.mode)
			fp := cappedFeeParams(t)

			// Per-transaction ceiling: one gas above it is refused in every mode.
			err := enforceDeclaredGroupGas(ctx, &k, fp, wasmMsgs(), groupGasCeiling+1)
			requireOverCeiling(t, err, "declared gas 10000001 exceeds wasm maximum 10000000")
			require.Zero(t, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm), "a refused transaction reserves nothing")

			// The ceiling itself is allowed.
			freshK, freshBase := keepertest.InferenceKeeper(t)
			require.NoError(t, enforceDeclaredGroupGas(freshBase.WithExecMode(tc.mode), &freshK, fp, wasmMsgs(), groupGasCeiling))

			// Block budget: two transactions of 6M each are 12M against 10M.
			require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, wasmMsgs(), sixMillionGas))
			err = enforceDeclaredGroupGas(ctx, &k, fp, wasmMsgs(), sixMillionGas)
			if tc.reserves {
				requireBlockBudgetFull(t, err, "block wasm gas 6000000+6000000 exceeds 10000000")
				require.Equal(t, sixMillionGas, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm),
					"the refused transaction must not add to the counter")
			} else {
				require.NoError(t, err, "only FinalizeBlock applies the block budget")
				require.Zero(t, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm), "only FinalizeBlock reserves")
			}
			require.Zero(t, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupIBC), "a wasm transaction never touches the ibc counter")
		})
	}
}

func TestEnforceDeclaredGroupGas_FinalizeFillsTheBudgetExactly(t *testing.T) {
	k, baseCtx := keepertest.InferenceKeeper(t)
	ctx := baseCtx.WithExecMode(sdk.ExecModeFinalize)
	fp := cappedFeeParams(t)

	require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, wasmMsgs(), sixMillionGas))
	require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, wasmMsgs(), fourMillionGas))
	require.Equal(t, groupGasCeiling, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm))

	err := enforceDeclaredGroupGas(ctx, &k, fp, wasmMsgs(), 1)
	requireBlockBudgetFull(t, err, "block wasm gas 10000000+1 exceeds 10000000")
	require.Equal(t, groupGasCeiling, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm))

	// The IBC budget is separate.
	require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, ibcMsgs(), groupGasCeiling))
	require.Equal(t, groupGasCeiling, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupIBC))
}

// A transaction that touches WASM and IBC has its whole declared gas counted
// against each group. If one group has no room, neither counter moves.
func TestEnforceDeclaredGroupGas_BothGroupsReserveTogetherOrNotAtAll(t *testing.T) {
	k, baseCtx := keepertest.InferenceKeeper(t)
	ctx := baseCtx.WithExecMode(sdk.ExecModeFinalize)
	fp := cappedFeeParams(t)

	require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, wasmAndIbcMsgs(), fourMillionGas))
	require.Equal(t, fourMillionGas, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm))
	require.Equal(t, fourMillionGas, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupIBC))

	// WASM goes to 10M. IBC stays at 4M.
	require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, wasmMsgs(), sixMillionGas))

	// IBC alone would fit (4M+4M). WASM would not (10M+4M).
	err := enforceDeclaredGroupGas(ctx, &k, fp, wasmAndIbcMsgs(), fourMillionGas)
	requireBlockBudgetFull(t, err, "block wasm gas 10000000+4000000 exceeds 10000000")
	require.Equal(t, groupGasCeiling, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm))
	require.Equal(t, fourMillionGas, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupIBC), "no partial reservation")

	// The order of the messages does not matter: IBC first, WASM still full.
	ibcThenWasm := []sdk.Msg{&ibctransfertypes.MsgTransfer{}, &wasmtypes.MsgExecuteContract{}}
	err = enforceDeclaredGroupGas(ctx, &k, fp, ibcThenWasm, fourMillionGas)
	requireBlockBudgetFull(t, err, "block wasm gas 10000000+4000000 exceeds 10000000")
	require.Equal(t, fourMillionGas, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupIBC), "no partial reservation")
}

// Two WASM messages in one transaction count its declared gas once.
func TestEnforceDeclaredGroupGas_RepeatedGroupCountsOnce(t *testing.T) {
	k, baseCtx := keepertest.InferenceKeeper(t)
	ctx := baseCtx.WithExecMode(sdk.ExecModeFinalize)
	fp := cappedFeeParams(t)

	msgs := []sdk.Msg{&wasmtypes.MsgExecuteContract{}, &wasmtypes.MsgExecuteContract{}, &banktypes.MsgSend{}}
	require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, msgs, sixMillionGas))
	require.Equal(t, sixMillionGas, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm))
}

// A group without max_gas has no ceiling and no block budget.
func TestEnforceDeclaredGroupGas_UncappedGroupIsNotLimited(t *testing.T) {
	k, baseCtx := keepertest.InferenceKeeper(t)
	ctx := baseCtx.WithExecMode(sdk.ExecModeFinalize)

	for name, fp := range map[string]*inferencetypes.FeeParams{
		"upgraded tree":         cappedFeeParams(t),
		"default tree":          inferencetypes.DefaultFeeParams(),
		"tree without wasm/ibc": withoutCappedGroups(t),
		"nil tree":              nil,
	} {
		for i := 0; i < 3; i++ {
			require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, bankMsgs(), 5*groupGasCeiling), name)
		}
	}
	require.Zero(t, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupCosmos))
	require.Zero(t, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm))
	require.Zero(t, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupIBC))
}

// The default tree carries both ceilings without pricing or enabling the
// groups. A chain started from genesis, which never runs the v0.2.17 handler,
// therefore accepts contract and IBC transactions and still limits them.
func TestEnforceDeclaredGroupGas_DefaultTreeCarriesBothCeilings(t *testing.T) {
	k, baseCtx := keepertest.InferenceKeeper(t)
	ctx := baseCtx.WithExecMode(sdk.ExecModeFinalize)
	fp := inferencetypes.DefaultFeeParams()
	require.NotContains(t, fp.EnabledFeeGroups, inferencetypes.FeeGroupWasm)
	require.NotContains(t, fp.EnabledFeeGroups, inferencetypes.FeeGroupIBC)

	for _, tc := range []struct {
		group string
		msgs  []sdk.Msg
	}{
		{group: inferencetypes.FeeGroupWasm, msgs: wasmMsgs()},
		{group: inferencetypes.FeeGroupIBC, msgs: ibcMsgs()},
	} {
		requireOverCeiling(t, enforceDeclaredGroupGas(ctx, &k, fp, tc.msgs, groupGasCeiling+1), "exceeds "+tc.group+" maximum 10000000")
		require.NoError(t, enforceDeclaredGroupGas(ctx, &k, fp, tc.msgs, groupGasCeiling))
		requireBlockBudgetFull(t, enforceDeclaredGroupGas(ctx, &k, fp, tc.msgs, 1), "block "+tc.group+" gas 10000000+1 exceeds 10000000")
		require.Equal(t, groupGasCeiling, groupGasUsed(t, ctx, &k, tc.group))
	}
}

// A WASM or IBC message is refused when the stored tree has no ceiling for
// it: the group is absent, its max_gas is 0, or there is no tree. This is the
// state a params proposal can leave behind when it replaces the whole tree
// with one that has no WASM or IBC group.
func TestEnforceDeclaredGroupGas_FailsClosedWithoutACeiling(t *testing.T) {
	zeroCeiling := cappedFeeParams(t)
	zeroCeiling.GroupByName(inferencetypes.FeeGroupWasm).MaxGas = 0
	zeroCeiling.GroupByName(inferencetypes.FeeGroupIBC).MaxGas = 0

	for _, mode := range []sdk.ExecMode{sdk.ExecModeCheck, sdk.ExecModeFinalize} {
		k, baseCtx := keepertest.InferenceKeeper(t)
		ctx := baseCtx.WithExecMode(mode)

		for name, fp := range map[string]*inferencetypes.FeeParams{
			"groups absent": withoutCappedGroups(t),
			"max_gas 0":     zeroCeiling,
		} {
			err := enforceDeclaredGroupGas(ctx, &k, fp, wasmMsgs(), 1)
			require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, name)
			require.ErrorContains(t, err, "wasm fee group ceiling is missing", name)
			err = enforceDeclaredGroupGas(ctx, &k, fp, ibcMsgs(), 1)
			require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, name)
			require.ErrorContains(t, err, "ibc fee group ceiling is missing", name)
			// A capped message fails the whole transaction, whatever else is in it.
			err = enforceDeclaredGroupGas(ctx, &k, fp, []sdk.Msg{&banktypes.MsgSend{}, &wasmtypes.MsgExecuteContract{}}, 1)
			require.ErrorContains(t, err, "wasm fee group ceiling is missing", name)
		}

		err := enforceDeclaredGroupGas(ctx, &k, nil, wasmMsgs(), 1)
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "fee params are missing")
		err = enforceDeclaredGroupGas(ctx, &k, nil, ibcMsgs(), 1)
		require.ErrorContains(t, err, "fee params are missing")

		require.Zero(t, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupWasm))
		require.Zero(t, groupGasUsed(t, ctx, &k, inferencetypes.FeeGroupIBC))
	}
}

// Without a keeper there is no counter. The ceiling still applies.
func TestEnforceDeclaredGroupGas_NilKeeperAppliesTheCeilingOnly(t *testing.T) {
	ctx := newTestContext().WithExecMode(sdk.ExecModeFinalize)
	fp := cappedFeeParams(t)

	requireOverCeiling(t, enforceDeclaredGroupGas(ctx, nil, fp, wasmMsgs(), groupGasCeiling+1), "exceeds wasm maximum")
	for i := 0; i < 3; i++ {
		require.NoError(t, enforceDeclaredGroupGas(ctx, nil, fp, wasmMsgs(), sixMillionGas))
	}
}

// commitTransientStore commits the inference module's transient store, as
// the root store does when a block is committed.
func commitTransientStore(t *testing.T, ctx sdk.Context) {
	t.Helper()
	root, ok := ctx.MultiStore().(*rootmulti.Store)
	require.True(t, ok, "the keeper test context must sit on the root store")
	key, ok := root.StoreKeysByName()[inferencetypes.TransientStoreKey]
	require.True(t, ok, "the transient store must be mounted")
	_, isTransient := key.(*storetypes.TransientStoreKey)
	require.True(t, isTransient)
	// store/v2 no longer exports GetCommitStore; GetStoreByName returns the same commit store.
	committer, ok := root.GetStoreByName(key.Name()).(storetypes.Committer)
	require.True(t, ok, "the transient store must be a committer")
	committer.Commit()
}

func paidWasmTx(gas uint64) testFeeTx {
	return testFeeTx{
		msgs: wasmMsgs(),
		gas:  gas,
		fee:  sdk.NewCoins(sdk.NewCoin(inferencetypes.BaseCoin, math.NewIntFromUint64(gas).MulRaw(int64(groupGasPrice)))),
	}
}

// Two transactions of one block, then the next block, through the fee checker
// that the fee decorator calls.
//
//   - The second transaction is refused before any fee is returned. The SDK
//     fee decorator deducts only what the checker returns, and it returns on
//     the checker's error first, so nothing is charged.
//   - The counter lives in the transient store. Committing the store, which
//     ends the block, clears it, and the refused transaction then fits.
//
// This is the keeper test store, not BaseApp. It does not show the fee
// payer's balance, and it does not show BaseApp discarding the ante branch of
// a refused transaction.
func TestGonkaFeeChecker_SecondTxOfBlockRefusedAndBudgetClearsAtCommit(t *testing.T) {
	k, baseCtx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(baseCtx)
	require.NoError(t, err)
	params.FeeParams = cappedFeeParams(t)
	require.NoError(t, k.SetParams(baseCtx, params))

	checker := GonkaFeeChecker(&k, testMsgCodec(t))
	tx := paidWasmTx(sixMillionGas)

	// CheckTx admits both: the mempool applies the ceiling only.
	check := baseCtx.WithExecMode(sdk.ExecModeCheck)
	for i := 0; i < 2; i++ {
		_, _, err = checker(check, tx)
		require.NoError(t, err)
	}
	require.Zero(t, groupGasUsed(t, check, &k, inferencetypes.FeeGroupWasm))

	// Block N.
	finalize := baseCtx.WithExecMode(sdk.ExecModeFinalize)
	fee, _, err := checker(finalize, tx)
	require.NoError(t, err)
	require.Equal(t, tx.fee, fee, "the first transaction pays its signed fee")

	fee, _, err = checker(finalize, tx)
	requireBlockBudgetFull(t, err, "block wasm gas 6000000+6000000 exceeds 10000000")
	require.Nil(t, fee, "a transaction refused for the block budget is charged nothing")

	fee, _, err = checker(finalize, paidWasmTx(groupGasCeiling+1))
	requireOverCeiling(t, err, "exceeds wasm maximum")
	require.Nil(t, fee, "a transaction refused for the ceiling is charged nothing")

	require.Equal(t, sixMillionGas, groupGasUsed(t, finalize, &k, inferencetypes.FeeGroupWasm))

	// End of block N. The root store commits every mounted store, and
	// committing a transient store empties it. The keeper test store cannot
	// run a whole root commit (its two IAVL stores share one database), so
	// this commits the transient store alone, which is the step that matters.
	commitTransientStore(t, baseCtx)

	// Block N+1: the counter is empty and the refused transaction fits.
	require.Zero(t, groupGasUsed(t, finalize, &k, inferencetypes.FeeGroupWasm))
	require.Zero(t, groupGasUsed(t, finalize, &k, inferencetypes.FeeGroupIBC))
	fee, _, err = checker(finalize, tx)
	require.NoError(t, err)
	require.Equal(t, tx.fee, fee)
	require.Equal(t, sixMillionGas, groupGasUsed(t, finalize, &k, inferencetypes.FeeGroupWasm))
}

// A transaction that reserves gas and is then refused for its fee leaves the
// reservation in the context it was given. Inside BaseApp that context is the
// ante branch, which is discarded when ante fails, so the budget is not held.
// Called outside such a branch, as here, the reservation stays.
func TestGonkaFeeChecker_ReservationIsWrittenBeforeTheFeeIsChecked(t *testing.T) {
	k, baseCtx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(baseCtx)
	require.NoError(t, err)
	params.FeeParams = cappedFeeParams(t)
	require.NoError(t, k.SetParams(baseCtx, params))

	checker := GonkaFeeChecker(&k, testMsgCodec(t))
	underpaid := testFeeTx{msgs: wasmMsgs(), gas: sixMillionGas, fee: sdk.NewCoins()}

	// In an ante branch that is dropped: nothing reaches the block counter.
	finalize := baseCtx.WithExecMode(sdk.ExecModeFinalize)
	branch, _ := finalize.CacheContext()
	_, _, err = checker(branch, underpaid)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	require.Equal(t, sixMillionGas, groupGasUsed(t, branch, &k, inferencetypes.FeeGroupWasm))
	require.Zero(t, groupGasUsed(t, finalize, &k, inferencetypes.FeeGroupWasm), "a dropped ante branch holds no budget")

	// Directly on the block context: the reservation stays.
	_, _, err = checker(finalize, underpaid)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	require.Equal(t, sixMillionGas, groupGasUsed(t, finalize, &k, inferencetypes.FeeGroupWasm))
}
