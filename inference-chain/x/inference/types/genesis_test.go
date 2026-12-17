package types_test

import (
	"testing"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestGenesisState_Validate(t *testing.T) {
	tests := []struct {
		desc     string
		genState *types.GenesisState
		valid    bool
	}{
		{
			desc:     "default is valid",
			genState: types.DefaultGenesis(),
			valid:    true,
		},
		{
			desc: "valid genesis state",
			genState: &types.GenesisState{
				Params: types.DefaultParams(),
				// this line is used by starport scaffolding # types/genesis/validField
			},
			valid: true,
		},
		// this line is used by starport scaffolding # types/genesis/testcase
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			err := tc.genState.Validate()
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestGenesisStateValidateRejectsExtremeDecimalExponents(t *testing.T) {
	t.Run("genesis-only params", func(t *testing.T) {
		state := types.DefaultGenesis()
		state.GenesisOnlyParams.GenesisGuardianMultiplier.Exponent = 19
		require.ErrorIs(t, state.Validate(), types.ErrInvalidDecimalExponent)
	})

	t.Run("model list", func(t *testing.T) {
		state := types.DefaultGenesis()
		state.ModelList = []types.Model{{
			ValidationThreshold: &types.Decimal{Value: 1, Exponent: 19},
		}}
		require.ErrorIs(t, state.Validate(), types.ErrInvalidDecimalExponent)
	})

	t.Run("participant state", func(t *testing.T) {
		state := types.DefaultGenesis()
		state.ParticipantList = []types.Participant{{
			CurrentEpochStats: &types.CurrentEpochStats{
				InvalidLLR: &types.Decimal{Value: 1, Exponent: 19},
			},
		}}
		require.ErrorIs(t, state.Validate(), types.ErrInvalidDecimalExponent)
	})
}

func TestGenesisStateValidate_PolicyUnspecifiedRejected(t *testing.T) {
	state := types.DefaultGenesis()
	state.DevshardVersionPolicies = []*types.DevshardVersionPolicy{{
		Name:      "v1",
		PassCount: types.DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED,
	}}
	require.ErrorContains(t, state.Validate(), "invalid stored pass_count")
}

func TestGenesisStateValidate_ExplicitPassCountMayDifferFromPolicy(t *testing.T) {
	state := types.DefaultGenesis()
	state.DevshardApprovedVersions = []*types.DevshardApprovedVersion{{
		Name:      "v1",
		Binary:    "https://example.com/v1.zip",
		Sha256:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PassCount: types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED,
	}}
	state.DevshardVersionPolicies = []*types.DevshardVersionPolicy{{
		Name:      "v1",
		PassCount: types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED,
	}}
	require.NoError(t, state.Validate())
}

func TestGenesisState_ValidateModelUsageAllowance(t *testing.T) {
	state := types.DefaultGenesis()
	state.ModelList = []types.Model{{Id: "legacy-model"}, {Id: "model"}}
	t.Run("accepts_omitted_allowance", func(t *testing.T) {
		require.NoError(t, state.Validate())
	})
	t.Run("accepts_positive_service_tokens", func(t *testing.T) {
		state.ModelList[1].UsageAllowance = &types.UsageAllowance{ServiceTokens: 1}
		require.NoError(t, state.Validate())
	})
	t.Run("rejects_zero_service_tokens", func(t *testing.T) {
		state.ModelList[1].UsageAllowance = &types.UsageAllowance{PromptTemplate: 64}
		require.ErrorContains(t, state.Validate(), "model_list[1].usage_allowance")
	})
}
