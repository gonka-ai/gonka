package v0_2_18

import (
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	icatypes "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"

	"github.com/productscience/inference/x/inference/types"
)

// Consensus versions that the legacy modules have in the v0.2.17 binary: ibc-go v8.8.0 and wasmd v0.54.12.
const (
	ibcVersionBeforeUpgrade                uint64 = 6
	transferVersionBeforeUpgrade           uint64 = 5
	interchainAccountsVersionBeforeUpgrade uint64 = 3
	wasmVersionBeforeUpgrade               uint64 = 4
)

type moduleVersion struct {
	name    string
	version uint64
}

// legacyModuleVersions lists the legacy modules that hold state, with the version each had before the upgrade. Legacy modules are the ones registerLegacyModules registers outside app wiring.
var legacyModuleVersions = []moduleVersion{
	{ibcexported.ModuleName, ibcVersionBeforeUpgrade},
	{transfertypes.ModuleName, transferVersionBeforeUpgrade},
	{icatypes.ModuleName, interchainAccountsVersionBeforeUpgrade},
	{wasmtypes.ModuleName, wasmVersionBeforeUpgrade},
}

// setLegacyModuleVersions adds to fromVM the version of every legacy module that has no entry, and changes no entry that exists.
// x/upgrade records only the app-wiring modules at genesis, so a chain that has never run an upgrade has no entry for the legacy ones.
// Without one, RunMigrations runs InitGenesis with the default genesis over the module's state and none of its migrations.
func setLegacyModuleVersions(fromVM module.VersionMap, logger upgradeLogger) {
	for _, legacy := range legacyModuleVersions {
		if _, isRecorded := fromVM[legacy.name]; isRecorded {
			continue
		}
		fromVM[legacy.name] = legacy.version
		logger.LogInfo("legacy module version was not recorded, using the version of the previous binary", types.Upgrades,
			"module", legacy.name,
			"version", legacy.version,
		)
	}
}
