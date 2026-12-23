package v0_2_2

import (
	"context"

	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/productscience/inference/x/inference/keeper"
)

func CreateUpgradeHandler(
	mm *module.Manager,
	configurator module.Configurator,
	k keeper.Keeper) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, plan upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {

		k.Logger().Info("starting upgrade to " + UpgradeName)
		if _, ok := fromVM["capability"]; !ok {
			if capMod, ok := mm.Modules["capability"].(module.HasConsensusVersion); ok {
				fromVM["capability"] = capMod.ConsensusVersion()
			}
		}
		toVM, err := mm.RunMigrations(ctx, configurator, fromVM)
		if err != nil {
			return toVM, err
		}

		k.Logger().Info("successfully upgraded to " + UpgradeName)
		return toVM, nil
	}
}
