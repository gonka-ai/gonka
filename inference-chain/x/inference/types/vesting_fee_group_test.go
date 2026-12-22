package types_test

import (
	"fmt"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/types"
)

// The compiled list is the three messages that create a vesting account.
func TestVestingCreateMsgTypeURLs(t *testing.T) {
	require.Equal(t, []string{
		sdk.MsgTypeURL(&vestingtypes.MsgCreateVestingAccount{}),
		sdk.MsgTypeURL(&vestingtypes.MsgCreatePermanentLockedAccount{}),
		sdk.MsgTypeURL(&vestingtypes.MsgCreatePeriodicVestingAccount{}),
	}, types.VestingCreateMsgTypeURLs)
	for _, typeURL := range types.VestingCreateMsgTypeURLs {
		require.Equal(t, types.FeeGroupVesting, types.CompiledFeeGroupForTypeURL(typeURL), typeURL)
	}
}

func TestVestingFeeGroup(t *testing.T) {
	group := types.VestingFeeGroup()
	require.Equal(t, types.FeeGroupVesting, group.Name)
	require.Equal(t, uint64(100), group.MinGasPrice)
	require.Equal(t, uint64(4_000_000), group.MaxGas)
	require.Len(t, group.Msgs, len(types.VestingCreateMsgTypeURLs))
	for i, rule := range group.Msgs {
		require.Equal(t, types.VestingCreateMsgTypeURLs[i], rule.TypeUrl)
		require.Equal(t, uint64(1_000), rule.GetMsgBytes().GetGasPerUnit(), rule.TypeUrl)
	}
}

// A chain started from genesis has the vesting group enabled. The tree that
// module migration 14 installs is unchanged.
func TestGenesisFeeParams(t *testing.T) {
	fp := types.GenesisFeeParams()
	require.NoError(t, fp.Validate())
	require.NoError(t, fp.RequireCappedGroups())
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupVesting}, fp.EnabledFeeGroups)
	require.Equal(t, types.VestingFeeGroup(), fp.GroupByName(types.FeeGroupVesting))
	require.Equal(t, fp, types.DefaultParams().FeeParams)

	migrated := types.DefaultFeeParams()
	require.Nil(t, migrated.GroupByName(types.FeeGroupVesting))
	require.False(t, migrated.IsGroupEnabled(types.FeeGroupVesting))

	// A vesting-create transaction pays the vesting price and is held to the
	// vesting ceiling.
	create := &vestingtypes.MsgCreatePeriodicVestingAccount{}
	require.Equal(t, types.VestingMinGasPriceNgonka, fp.EnabledPayingPrice([]sdk.Msg{create}, nil))
	capped, err := fp.CappedGroups([]sdk.Msg{create})
	require.NoError(t, err)
	require.Len(t, capped, 1)
	require.Equal(t, types.VestingMaxGas, capped[0].MaxGas)
}

func TestMsgBytesRuleValidate(t *testing.T) {
	withRule := func(typeURL string, gasPerUnit uint64) *types.FeeParams {
		fp := types.DefaultFeeParams()
		group := fp.GroupByName(types.CompiledFeeGroupForTypeURL(typeURL))
		if group == nil {
			group = &types.FeeGroup{Name: types.CompiledFeeGroupForTypeURL(typeURL)}
			fp.Groups = append(fp.Groups, group)
		}
		group.Msgs = append(group.Msgs, &types.MsgGasRule{
			TypeUrl: typeURL,
			Func:    &types.MsgGasRule_MsgBytes{MsgBytes: &types.MsgBytesParams{GasPerUnit: gasPerUnit}},
		})
		return fp
	}
	periodic := sdk.MsgTypeURL(&vestingtypes.MsgCreatePeriodicVestingAccount{})

	require.NoError(t, withRule(periodic, 0).Validate(), "a zero rate is a rule that charges nothing")
	require.NoError(t, withRule(periodic, types.MaxGasPerUnit).Validate())
	require.ErrorContains(t, withRule(periodic, types.MaxGasPerUnit+1).Validate(), "msg_bytes.gas_per_unit")

	// The rule is not tied to vesting messages.
	require.NoError(t, withRule(sdk.MsgTypeURL(&banktypes.MsgSend{}), 10).Validate())

	// One msg_bytes rule per message type.
	fp := withRule(periodic, 10)
	group := fp.GroupByName(types.FeeGroupVesting)
	group.Msgs = append(group.Msgs, &types.MsgGasRule{
		TypeUrl: periodic,
		Func:    &types.MsgGasRule_MsgBytes{MsgBytes: &types.MsgBytesParams{GasPerUnit: 20}},
	})
	require.ErrorContains(t, fp.Validate(), `duplicate fee func "msg_bytes"`)

	// A nil body is refused.
	fp = types.DefaultFeeParams()
	fp.Groups = append(fp.Groups, &types.FeeGroup{
		Name: types.FeeGroupVesting,
		Msgs: []*types.MsgGasRule{{TypeUrl: periodic, Func: &types.MsgGasRule_MsgBytes{}}},
	})
	require.ErrorContains(t, fp.Validate(), "msg_bytes is nil")
}

func TestClampFeeTreeSafetyLimits_MsgBytes(t *testing.T) {
	fp := types.GenesisFeeParams()
	rule := fp.GroupByName(types.FeeGroupVesting).Msgs[0]
	rule.GetMsgBytes().GasPerUnit = types.MaxGasPerUnit + 1
	require.Error(t, fp.Validate())
	require.True(t, types.ClampFeeTreeSafetyLimits(fp))
	require.Equal(t, types.MaxGasPerUnit, rule.GetMsgBytes().GasPerUnit)
	require.NoError(t, fp.Validate())
}

func TestTxAdmissionParams(t *testing.T) {
	def := types.DefaultTxAdmissionParams()
	require.NoError(t, def.Validate())
	require.Equal(t, uint64(8192), def.MaxSignerAccountBytes)
	require.Equal(t, []string{"/cosmos.vesting."}, def.ContractBlockedMsgPrefixes)
	require.Equal(t, def, types.DefaultParams().TxAdmissionParams)
	require.NoError(t, types.DefaultParams().Validate())

	// Stored params from before the field existed read as the defaults.
	var missing *types.TxAdmissionParams
	require.NoError(t, missing.Validate())
	require.Equal(t, types.DefaultMaxSignerAccountBytes, missing.SignerAccountBytesLimit())
	require.Equal(t, []string{"/cosmos.vesting."}, missing.BlockedContractMsgPrefixes())

	// A stored empty list blocks nothing.
	require.Empty(t, (&types.TxAdmissionParams{MaxSignerAccountBytes: 8192}).BlockedContractMsgPrefixes())

	valid := func(mutate func(*types.TxAdmissionParams)) error {
		p := types.DefaultTxAdmissionParams()
		mutate(p)
		return p.Validate()
	}
	require.NoError(t, valid(func(p *types.TxAdmissionParams) { p.MaxSignerAccountBytes = types.MinSignerAccountBytes }))
	require.ErrorContains(t, valid(func(p *types.TxAdmissionParams) { p.MaxSignerAccountBytes = types.MinSignerAccountBytes - 1 }),
		"max_signer_account_bytes")
	require.ErrorContains(t, valid(func(p *types.TxAdmissionParams) { p.MaxSignerAccountBytes = 0 }),
		"max_signer_account_bytes")

	require.NoError(t, valid(func(p *types.TxAdmissionParams) { p.ContractBlockedMsgPrefixes = nil }))
	for name, prefixes := range map[string][]string{
		"empty":            {""},
		"only a slash":     {"/"},
		"no leading slash": {"cosmos.vesting."},
		"duplicate":        {"/cosmos.vesting.", "/cosmos.vesting."},
		"too long":         {"/" + strings.Repeat("a", types.MaxContractBlockedMsgPrefixLen)},
	} {
		require.ErrorContains(t, valid(func(p *types.TxAdmissionParams) { p.ContractBlockedMsgPrefixes = prefixes }),
			"contract_blocked_msg_prefixes", name)
	}
	tooMany := make([]string, types.MaxContractBlockedMsgPrefixes+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("/type%d.", i)
	}
	require.ErrorContains(t, valid(func(p *types.TxAdmissionParams) { p.ContractBlockedMsgPrefixes = tooMany }),
		"contract_blocked_msg_prefixes")

	// Params.Validate reaches the new field.
	params := types.DefaultParams()
	params.TxAdmissionParams.MaxSignerAccountBytes = 1
	require.ErrorContains(t, params.Validate(), "max_signer_account_bytes")
}
