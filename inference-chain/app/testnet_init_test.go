package app_test

import (
	"context"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	abci "github.com/cometbft/cometbft/abci/types"
	cmted25519 "github.com/cometbft/cometbft/crypto/ed25519"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/server"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
)

// Test flow:
//  1. Commit a chain with two genesis validators and check that both are in the power index and the last validator powers.
//  2. Reopen it with the options that the in-place-testnet command sets and run one block.
//  3. Check that the committed state has the new validator only: in the validator list, the power index and the last validator powers.
//  4. Check that its signing info is stored and that the scheduled upgrade ran at that block.
func TestInitInferenceAppForTestnet_WritesReachCommittedState(t *testing.T) {
	const upgradeName = "testnet-init-test"

	db := dbm.NewMemDB()
	genesisApp := createTestAppOnDB(t, db, 2)
	height := genesisApp.LastBlockHeight() + 1
	genesisState := genesisApp.NewUncachedContext(false, cmtproto.Header{ChainID: TallyTestChainID})
	require.Len(t, powerIndexOperators(t, genesisApp, genesisState), 2)
	require.Len(t, lastPowerOperators(t, genesisApp, genesisState), 2)

	pubKey := cmted25519.GenPrivKey().PubKey()
	consAddr := sdk.ConsAddress(pubKey.Address())
	operator := sdk.ValAddress("testnet_operator____").String()

	testnetApp, err := app.New(
		log.NewNopLogger(), db, true,
		simtestutil.AppOptionsMap{
			flags.FlagHome:                  t.TempDir(),
			server.FlagInvCheckPeriod:       uint(0),
			server.KeyIsTestnet:             true,
			server.KeyNewValAddr:            pubKey.Address(),
			server.KeyUserPubKey:            pubKey,
			server.KeyNewOpAddr:             operator,
			server.KeyTriggerTestnetUpgrade: upgradeName,
		},
		[]wasmkeeper.Option{},
		baseapp.SetChainID(TallyTestChainID),
	)
	require.NoError(t, err)
	testnetApp.UpgradeKeeper.SetUpgradeHandler(upgradeName,
		func(_ context.Context, _ upgradetypes.Plan, vm module.VersionMap) (module.VersionMap, error) {
			return vm, nil
		})

	_, err = testnetApp.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height, Time: time.Now().UTC()})
	require.NoError(t, err)
	_, err = testnetApp.Commit()
	require.NoError(t, err)

	committed := testnetApp.NewUncachedContext(false, cmtproto.Header{Height: height, ChainID: TallyTestChainID})

	validators, err := testnetApp.StakingKeeper.GetAllValidators(committed)
	require.NoError(t, err)
	require.Len(t, validators, 1)
	require.Equal(t, operator, validators[0].OperatorAddress)
	require.True(t, validators[0].IsBonded())
	require.Equal(t, []string{operator}, powerIndexOperators(t, testnetApp, committed))
	require.Equal(t, []string{operator}, lastPowerOperators(t, testnetApp, committed))

	_, err = testnetApp.SlashingKeeper.GetValidatorSigningInfo(committed, consAddr)
	require.NoError(t, err)

	doneHeight, err := testnetApp.UpgradeKeeper.GetDoneHeight(committed, upgradeName)
	require.NoError(t, err)
	require.Equal(t, height, doneHeight)
}

// powerIndexOperators returns the operator of every entry in the staking power index.
func powerIndexOperators(t *testing.T, a *app.App, ctx sdk.Context) []string {
	t.Helper()
	iterator, err := a.StakingKeeper.ValidatorsPowerStoreIterator(ctx)
	require.NoError(t, err)
	defer iterator.Close()

	var operators []string
	for ; iterator.Valid(); iterator.Next() {
		operators = append(operators, sdk.ValAddress(iterator.Value()).String())
	}
	return operators
}

// lastPowerOperators returns the operator of every stored last validator power.
func lastPowerOperators(t *testing.T, a *app.App, ctx sdk.Context) []string {
	t.Helper()
	var operators []string
	err := a.StakingKeeper.IterateLastValidatorPowers(ctx, func(operator sdk.ValAddress, _ int64) bool {
		operators = append(operators, operator.String())
		return false
	})
	require.NoError(t, err)
	return operators
}
