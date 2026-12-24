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

// TestInitInferenceAppForTestnet_WritesReachCommittedState reopens a committed
// chain with the options that the in-place-testnet command sets and runs one
// block. The validator, its signing info and the scheduled upgrade have to be
// in the state that the block executes on and commits.
func TestInitInferenceAppForTestnet_WritesReachCommittedState(t *testing.T) {
	const upgradeName = "testnet-init-test"

	db := dbm.NewMemDB()
	height := createTestAppOnDB(t, db).LastBlockHeight() + 1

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

	_, err = testnetApp.SlashingKeeper.GetValidatorSigningInfo(committed, consAddr)
	require.NoError(t, err)

	doneHeight, err := testnetApp.UpgradeKeeper.GetDoneHeight(committed, upgradeName)
	require.NoError(t, err)
	require.Equal(t, height, doneHeight)
}
