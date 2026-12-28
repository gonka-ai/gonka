package v0_2_17

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// On the tree a v0.2.16 chain stores, the upgrade enables the vesting group
// with its price, its ceiling and a msg_bytes rule for each create message.
func TestEnableVestingFeeGroup_WritesGroupAndRules(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = types.DefaultFeeParams()
	require.Nil(t, params.FeeParams.GroupByName(types.FeeGroupVesting))
	require.NoError(t, k.SetParams(ctx, params))

	// The handler order: the ceilings first, then the group.
	require.NoError(t, ensureGroupGasCeilings(ctx, k))
	require.NoError(t, enableVestingFeeGroup(ctx, k))
	require.NoError(t, enableVestingFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := updated.FeeParams
	require.NoError(t, fp.Validate())
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupVesting}, fp.EnabledFeeGroups)

	group := fp.GroupByName(types.FeeGroupVesting)
	require.Equal(t, types.VestingFeeGroup(), group)
	require.Equal(t, uint64(100), group.MinGasPrice)
	require.Equal(t, uint64(4_000_000), group.MaxGas)
	for _, msg := range []sdk.Msg{
		&vestingtypes.MsgCreateVestingAccount{},
		&vestingtypes.MsgCreatePermanentLockedAccount{},
		&vestingtypes.MsgCreatePeriodicVestingAccount{},
	} {
		_, rules := fp.RulesForTypeURL(sdk.MsgTypeURL(msg))
		require.Len(t, rules, 1, sdk.MsgTypeURL(msg))
		require.Equal(t, uint64(1_000), rules[0].GetMsgBytes().GetGasPerUnit(), sdk.MsgTypeURL(msg))
	}

	// The other groups are as the ceilings step left them.
	require.Equal(t, types.MaxGroupGas, fp.GroupByName(types.FeeGroupWasm).MaxGas)
	require.Equal(t, types.MaxGroupGas, fp.GroupByName(types.FeeGroupIBC).MaxGas)
	require.Zero(t, fp.GroupByName(types.FeeGroupCosmos).MaxGas)
	require.Zero(t, fp.GroupByName(types.FeeGroupEpoch).MaxGas)
}

// A price and a rule already stored are kept. The ceiling is written again,
// because the ceilings step clears it on every group but WASM and IBC.
func TestEnableVestingFeeGroup_KeepsStoredPriceAndRule(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	periodic := sdk.MsgTypeURL(&vestingtypes.MsgCreatePeriodicVestingAccount{})
	fp := types.DefaultFeeParams()
	fp.Groups = append(fp.Groups, &types.FeeGroup{
		Name:        types.FeeGroupVesting,
		MinGasPrice: 7,
		MaxGas:      123,
		Msgs: []*types.MsgGasRule{{
			TypeUrl: periodic,
			Func:    &types.MsgGasRule_MsgBytes{MsgBytes: &types.MsgBytesParams{GasPerUnit: 5}},
		}},
	})
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, ensureGroupGasCeilings(ctx, k))
	cleared, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Zero(t, cleared.FeeParams.GroupByName(types.FeeGroupVesting).MaxGas)

	require.NoError(t, enableVestingFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	group := updated.FeeParams.GroupByName(types.FeeGroupVesting)
	require.Equal(t, uint64(7), group.MinGasPrice)
	require.Equal(t, types.VestingMaxGas, group.MaxGas)
	require.True(t, updated.FeeParams.IsGroupEnabled(types.FeeGroupVesting))
	require.Len(t, group.Msgs, len(types.VestingCreateMsgTypeURLs))
	for _, rule := range group.Msgs {
		want := types.VestingGasPerMsgByte
		if rule.TypeUrl == periodic {
			want = 5
		}
		require.Equal(t, want, rule.GetMsgBytes().GetGasPerUnit(), rule.TypeUrl)
	}
	require.NoError(t, updated.FeeParams.Validate())
}

func TestMigrateTxAdmissionParams(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)

	// A chain from before v0.2.17 has no such field.
	params.TxAdmissionParams = nil
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, migrateTxAdmissionParams(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, types.DefaultTxAdmissionParams(), updated.TxAdmissionParams)
	require.Equal(t, uint64(8192), updated.TxAdmissionParams.MaxSignerAccountBytes)
	require.Equal(t, []string{"/cosmos.vesting."}, updated.TxAdmissionParams.ContractBlockedMsgPrefixes)
	require.NoError(t, updated.Validate())

	// A stored value is left in place.
	updated.TxAdmissionParams = &types.TxAdmissionParams{MaxSignerAccountBytes: 4096}
	require.NoError(t, k.SetParams(ctx, updated))
	require.NoError(t, migrateTxAdmissionParams(ctx, k))
	kept, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(4096), kept.TxAdmissionParams.MaxSignerAccountBytes)
	require.Empty(t, kept.TxAdmissionParams.ContractBlockedMsgPrefixes)
}
