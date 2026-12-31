// Package v0_2_18 holds the v0.2.18 upgrade handler.
//
// The capability, crisis, nft, params, and ICS-29 fee stores are deleted
// before this handler runs. The handler cancels unfinished channel upgrades,
// unwraps ICS-29 channel versions, drops unconvertible denom traces, sweeps
// the feeibc module account into the community pool, stamps unpolicied
// approved devshard versions as derived, and writes tape thresholds.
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

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func CreateUpgradeHandler(
	mm *module.Manager,
	configurator module.Configurator,
	k keeper.Keeper,
	channelKeeper ChannelVersionKeeper,
	ibcStore corestore.KVStoreService,
	transferStore corestore.KVStoreService,
	bank BalanceKeeper,
	distr CommunityPoolFunder,
	fees FeeParamsKeeper,
) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		k.LogInfo("starting upgrade", types.Upgrades, "version", UpgradeName)

		sdkCtx := sdk.UnwrapSDKContext(ctx)

		// Any account could create IBC state on v0.2.17 that would stop the
		// ibc-go v11 migrations in RunMigrations. None of these steps fails on
		// state that v0.2.17 could store:
		//   - cancel unfinished channel upgrades, before another step writes the channel end in the v11 format, which has no upgrade sequence;
		//   - unwrap ICS-29 fee versions, leave every other version as is;
		//   - remove denom traces the transfer migration cannot convert.
		if err := reopenUpgradingChannels(sdkCtx, channelKeeper, ibcStore, k); err != nil {
			return fromVM, err
		}
		unwrapICS29ChannelVersions(sdkCtx, channelKeeper, k)
		dropUnconvertibleDenomTraces(sdkCtx, transferStore, k)

		if err := sweepFeeIBCBalance(ctx, bank, distr, k); err != nil {
			return fromVM, err
		}

		if err := migrateLegacyPruningLimits(ctx, k); err != nil {
			return fromVM, err
		}

		// v0.2.16 already moved approved names into the store and then ran, so
		// it cannot stamp policy rows. Names approved before pass_count
		// (mainnet v4.1 / v4.2) stay DERIVED.
		if err := stampUnpoliciedApprovedVersionsDerived(ctx, k); err != nil {
			return fromVM, err
		}
		if err := setTapeThresholds(ctx, k); err != nil {
			return fromVM, err
		}

		setLegacyModuleVersions(fromVM, k)

		toVM, err := mm.RunMigrations(ctx, configurator, fromVM)
		if err != nil {
			return toVM, err
		}

		// After the migrations, so that a fee tree a migration writes is the
		// one the group is added to.
		if err := enableGovernanceFeeGroup(ctx, fees, k); err != nil {
			return toVM, err
		}

		k.LogInfo("successfully upgraded", types.Upgrades, "version", UpgradeName)
		return toVM, nil
	}
}

// stampUnpoliciedApprovedVersionsDerived writes a DERIVED policy for every
// approved name that has none. Names that already have a policy are left
// unchanged, including their approved-version row.
func stampUnpoliciedApprovedVersionsDerived(ctx context.Context, k keeper.Keeper) error {
	versions, err := k.GetApprovedVersions(ctx)
	if err != nil {
		return err
	}
	n := 0
	for _, v := range versions {
		_, ok, err := k.GetVersionPolicy(ctx, v.Name)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		v.PassCount = types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED
		if err := k.SetVersionPolicy(ctx, types.DevshardVersionPolicy{Name: v.Name, PassCount: v.PassCount}); err != nil {
			return err
		}
		if err := k.SetApprovedVersion(ctx, v); err != nil {
			return err
		}
		n++
	}
	k.LogInfo("stamped unpolicied approved devshard versions as derived", types.Upgrades, "count", n)
	return nil
}

// migrateLegacyPruningLimits replaces legacy non-positive limits before
// parameter validation. Positive custom limits are preserved.
func migrateLegacyPruningLimits(ctx context.Context, k keeper.Keeper) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}

	defaults := types.DefaultEpochParams()
	if params.EpochParams == nil {
		params.EpochParams = defaults
		return k.SetParams(ctx, params)
	}

	changed := false
	if params.EpochParams.InferencePruningMax <= 0 {
		params.EpochParams.InferencePruningMax = defaults.InferencePruningMax
		changed = true
	}
	if params.EpochParams.PocPruningMax <= 0 {
		params.EpochParams.PocPruningMax = defaults.PocPruningMax
		changed = true
	}
	if !changed {
		return nil
	}
	return k.SetParams(ctx, params)
}
