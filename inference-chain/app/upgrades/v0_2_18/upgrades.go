// Package v0_2_18 holds the v0.2.18 upgrade handler.
//
// The capability module is not registered in this binary. Do not read it from
// the module manager: a production version map that omits the entry must not
// panic. RunMigrations only visits modules this binary still has.
//
// If later work bumps a module ConsensusVersion, it must also register the
// corresponding migration in app/upgrades.go's registerMigrations().
package v0_2_18

import (
	"context"

	corestore "cosmossdk.io/core/store"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	"github.com/productscience/inference/x/inference/types"
)

func CreateUpgradeHandler(
	mm *module.Manager,
	configurator module.Configurator,
	logger upgradeLogger,
	channelKeeper ChannelVersionKeeper,
	ibcStore corestore.KVStoreService,
	transferStore corestore.KVStoreService,
	bank BalanceKeeper,
	distr CommunityPoolFunder,
	fees FeeParamsKeeper,
) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		logger.LogInfo("starting upgrade", types.Upgrades, "version", UpgradeName)

		sdkCtx := sdk.UnwrapSDKContext(ctx)

		// Any account could create IBC state on v0.2.17 that would stop the
		// ibc-go v11 migrations in RunMigrations. None of these steps fails on
		// state that v0.2.17 could store:
		//   - cancel unfinished channel upgrades, before another step writes the channel end in the v11 format, which has no upgrade sequence;
		//   - unwrap ICS-29 fee versions, leave every other version as is;
		//   - remove denom traces the transfer migration cannot convert.
		if err := reopenUpgradingChannels(sdkCtx, channelKeeper, ibcStore, logger); err != nil {
			return fromVM, err
		}
		unwrapICS29ChannelVersions(sdkCtx, channelKeeper, logger)
		dropUnconvertibleDenomTraces(sdkCtx, transferStore, logger)

		if err := sweepFeeIBCBalance(ctx, bank, distr, logger); err != nil {
			return fromVM, err
		}

		setLegacyModuleVersions(fromVM, logger)

		toVM, err := mm.RunMigrations(ctx, configurator, fromVM)
		if err != nil {
			return toVM, err
		}

		// After the migrations, so that a fee tree a migration writes is the
		// one the group is added to.
		if err := enableGovernanceFeeGroup(ctx, fees, logger); err != nil {
			return toVM, err
		}

		logger.LogInfo("successfully upgraded", types.Upgrades, "version", UpgradeName)
		return toVM, nil
	}
}
