package v0_2_18

import (
	"context"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestEnableGovernanceFeeGroup_PricesGovernanceMessages(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = types.DefaultFeeParams()
	require.NoError(t, k.SetParams(ctx, params))

	governance := []sdk.Msg{
		&govv1.MsgSubmitProposal{},
		&govv1.MsgVote{},
		&govv1.MsgVoteWeighted{},
		&govv1.MsgDeposit{},
		&govv1.MsgCancelProposal{},
		&upgradetypes.MsgSoftwareUpgrade{},
		&types.MsgUpdateParams{},
	}
	for _, msg := range governance {
		require.Equal(t, uint64(0),
			params.FeeParams.EnabledPayingPrice([]sdk.Msg{msg}, types.IsNetworkDuty), sdk.MsgTypeURL(msg))
	}

	// Twice: the second run must change nothing.
	require.NoError(t, enableGovernanceFeeGroup(ctx, k, discardLogger{}))
	require.NoError(t, enableGovernanceFeeGroup(ctx, k, discardLogger{}))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.NoError(t, updated.FeeParams.Validate())
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupGovernance},
		updated.FeeParams.EnabledFeeGroups)
	group := updated.FeeParams.GroupByName(types.FeeGroupGovernance)
	require.NotNil(t, group)
	require.Equal(t, governanceMinGasPriceNgonka, group.MinGasPrice)
	require.Equal(t, uint64(0), group.MaxGas)
	for _, msg := range governance {
		require.Equal(t, governanceMinGasPriceNgonka,
			updated.FeeParams.EnabledPayingPrice([]sdk.Msg{msg}, types.IsNetworkDuty), sdk.MsgTypeURL(msg))
	}

	// The bridge group stays off, and the cosmos price is not touched.
	require.NotContains(t, updated.FeeParams.EnabledFeeGroups, types.FeeGroupBridge)
	require.Equal(t, uint64(0),
		updated.FeeParams.EnabledPayingPrice([]sdk.Msg{&types.MsgBridgeExchange{}}, types.IsNetworkDuty))
	require.Equal(t, uint64(1),
		updated.FeeParams.EnabledPayingPrice([]sdk.Msg{&banktypes.MsgSend{}}, types.IsNetworkDuty))
}

func TestEnableGovernanceFeeGroup_KeepsExistingPrice(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := types.DefaultFeeParams()
	fp.Groups = append(fp.Groups, &types.FeeGroup{Name: types.FeeGroupGovernance, MinGasPrice: 7})
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, enableGovernanceFeeGroup(ctx, k, discardLogger{}))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Contains(t, updated.FeeParams.EnabledFeeGroups, types.FeeGroupGovernance)
	require.Equal(t, uint64(7), updated.FeeParams.GroupByName(types.FeeGroupGovernance).MinGasPrice)
}

// The groups other upgrades enabled, and their prices and ceilings, are left
// as they are.
func TestEnableGovernanceFeeGroup_LeavesOtherGroupsAlone(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := types.DefaultFeeParams()
	fp.GroupByName(types.FeeGroupWasm).MinGasPrice = 1000
	fp.GroupByName(types.FeeGroupIBC).MinGasPrice = 1000
	fp.Groups = append(fp.Groups, &types.FeeGroup{Name: types.FeeGroupDevshard, MinGasPrice: 1})
	fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, types.FeeGroupWasm, types.FeeGroupIBC, types.FeeGroupDevshard)
	require.NoError(t, fp.Validate())
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, enableGovernanceFeeGroup(ctx, k, discardLogger{}))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{
		types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupWasm, types.FeeGroupIBC,
		types.FeeGroupDevshard, types.FeeGroupGovernance,
	}, updated.FeeParams.EnabledFeeGroups)
	for _, name := range []string{types.FeeGroupWasm, types.FeeGroupIBC} {
		group := updated.FeeParams.GroupByName(name)
		require.Equal(t, uint64(1000), group.MinGasPrice, name)
		require.Equal(t, types.MaxGroupGas, group.MaxGas, name)
	}
	require.Equal(t, uint64(1), updated.FeeParams.GroupByName(types.FeeGroupDevshard).MinGasPrice)
}

// fakeFeeParams holds the params in memory. It starts with no fee tree, as a
// chain that never stored one.
type fakeFeeParams struct {
	params types.Params
}

func (f *fakeFeeParams) GetParams(context.Context) (types.Params, error) {
	return f.params, nil
}

func (f *fakeFeeParams) SetParams(_ context.Context, params types.Params) error {
	f.params = params
	return nil
}
