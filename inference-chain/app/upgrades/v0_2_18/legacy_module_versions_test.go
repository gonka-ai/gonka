package v0_2_18

import (
	"encoding/json"
	"testing"

	"cosmossdk.io/log/v2"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	store "github.com/cosmos/cosmos-sdk/store/v2"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	icatypes "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"
	"github.com/stretchr/testify/require"
)

func TestSetLegacyModuleVersions(t *testing.T) {
	t.Run("a chain that has never run an upgrade gets the versions of the previous binary", func(t *testing.T) {
		fromVM := module.VersionMap{"bank": 4}

		setLegacyModuleVersions(fromVM, discardLogger{})

		require.Equal(t, module.VersionMap{
			"bank":                   4,
			ibcexported.ModuleName:   ibcVersionBeforeUpgrade,
			transfertypes.ModuleName: transferVersionBeforeUpgrade,
			icatypes.ModuleName:      interchainAccountsVersionBeforeUpgrade,
			wasmtypes.ModuleName:     wasmVersionBeforeUpgrade,
		}, fromVM)
	})

	t.Run("the mainnet version map is left as it is", func(t *testing.T) {
		fromVM := productionVersionMap()

		setLegacyModuleVersions(fromVM, discardLogger{})

		require.Equal(t, productionVersionMap(), fromVM)
	})

	t.Run("a recorded version is kept even when it differs", func(t *testing.T) {
		const recordedVersion uint64 = 2
		fromVM := module.VersionMap{ibcexported.ModuleName: recordedVersion}

		setLegacyModuleVersions(fromVM, discardLogger{})

		require.Equal(t, recordedVersion, fromVM[ibcexported.ModuleName])
	})
}

// Test flow:
//  1. Register a module under the IBC module name with two migrations and a genesis initialiser that record their calls.
//  2. Run the handler on a version map that has no entry for that module, as on a chain that has never run an upgrade.
//  3. Check that both migrations ran and the genesis initialiser did not.
func TestHandlerMigratesLegacyModuleWithoutRecordedVersion(t *testing.T) {
	db := dbm.NewMemDB()
	ms := store.NewCommitMultiStore(db, log.NewNopLogger())
	ctx := sdk.NewContext(ms, cmtproto.Header{Height: 1}, false, log.NewNopLogger())
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	cfg := module.NewConfigurator(cdc, nil, nil)

	const migrationsToCurrentVersion = 2
	calls := &recordedModuleCalls{}
	manager := module.NewManager(recordingModule{
		name:             ibcexported.ModuleName,
		consensusVersion: ibcVersionBeforeUpgrade + migrationsToCurrentVersion,
		calls:            calls,
	})
	for step := uint64(0); step < migrationsToCurrentVersion; step++ {
		fromVersion := ibcVersionBeforeUpgrade + step
		require.NoError(t, cfg.RegisterMigration(ibcexported.ModuleName, fromVersion, func(sdk.Context) error {
			calls.migratedFromVersions = append(calls.migratedFromVersions, fromVersion)
			return nil
		}))
	}

	fromVM := productionVersionMap()
	delete(fromVM, ibcexported.ModuleName)
	handler := CreateUpgradeHandler(manager, cfg, discardLogger{}, &fakeChannelKeeper{}, emptyStoreService(ibcexported.StoreKey), emptyStoreService(transfertypes.StoreKey), &fakeBank{}, &fakeDistr{}, &fakeFeeParams{})

	toVM, err := handler(ctx, upgradetypes.Plan{Name: UpgradeName}, fromVM)

	require.NoError(t, err)
	require.Equal(t, []uint64{ibcVersionBeforeUpgrade, ibcVersionBeforeUpgrade + 1}, calls.migratedFromVersions)
	require.Zero(t, calls.genesisInitialisations)
	require.Equal(t, ibcVersionBeforeUpgrade+migrationsToCurrentVersion, toVM[ibcexported.ModuleName])
}

type recordedModuleCalls struct {
	migratedFromVersions   []uint64
	genesisInitialisations int
}

// recordingModule is a module with genesis and a consensus version that records when RunMigrations initialises it.
type recordingModule struct {
	name             string
	consensusVersion uint64
	calls            *recordedModuleCalls
}

func (m recordingModule) Name() string { return m.name }

func (recordingModule) IsOnePerModuleType() {}

func (recordingModule) IsAppModule() {}

func (recordingModule) RegisterLegacyAminoCodec(*codec.LegacyAmino) {}

func (recordingModule) RegisterInterfaces(codectypes.InterfaceRegistry) {}

func (recordingModule) RegisterGRPCGatewayRoutes(client.Context, *runtime.ServeMux) {}

func (m recordingModule) ConsensusVersion() uint64 { return m.consensusVersion }

func (recordingModule) DefaultGenesis(codec.JSONCodec) json.RawMessage { return json.RawMessage("{}") }

func (recordingModule) ValidateGenesis(codec.JSONCodec, client.TxEncodingConfig, json.RawMessage) error {
	return nil
}

func (m recordingModule) InitGenesis(sdk.Context, codec.JSONCodec, json.RawMessage) {
	m.calls.genesisInitialisations++
}

func (recordingModule) ExportGenesis(sdk.Context, codec.JSONCodec) json.RawMessage {
	return json.RawMessage("{}")
}
