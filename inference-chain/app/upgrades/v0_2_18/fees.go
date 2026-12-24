package v0_2_18

import (
	"context"
	"slices"

	"github.com/productscience/inference/x/inference/types"
)

// governanceMinGasPriceNgonka is the activation price for the governance fee
// group. It is the cosmos group rate.
const governanceMinGasPriceNgonka uint64 = 1

// FeeParamsKeeper reads and writes the inference params, which hold the fee
// groups.
type FeeParamsKeeper interface {
	GetParams(ctx context.Context) (types.Params, error)
	SetParams(ctx context.Context, params types.Params) error
}

// enableGovernanceFeeGroup turns on the governance fee group at
// governanceMinGasPriceNgonka. From the upgrade height a proposal, a vote, a
// deposit and every other message of the group pays for its declared gas, as
// a bank send does. A price already stored for the group is kept. The group
// has no gas ceiling. The bridge group is not changed here.
func enableGovernanceFeeGroup(ctx context.Context, k FeeParamsKeeper, logger upgradeLogger) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if params.FeeParams == nil {
		params.FeeParams = types.DefaultFeeParams()
	}
	fp := params.FeeParams
	group := fp.GroupByName(types.FeeGroupGovernance)
	if group == nil {
		group = &types.FeeGroup{Name: types.FeeGroupGovernance, MinGasPrice: governanceMinGasPriceNgonka}
		fp.Groups = append(fp.Groups, group)
	} else if group.MinGasPrice == 0 {
		group.MinGasPrice = governanceMinGasPriceNgonka
	}
	if !slices.Contains(fp.EnabledFeeGroups, types.FeeGroupGovernance) {
		fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, types.FeeGroupGovernance)
	}
	if err := fp.Validate(); err != nil {
		return err
	}
	logger.LogInfo("enabled governance fee group", types.Upgrades,
		"min_gas_price", group.MinGasPrice,
		"enabled_fee_groups", fp.EnabledFeeGroups)
	return k.SetParams(ctx, params)
}
