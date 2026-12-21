package seed_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"

	"devshard/testenv/mockchain/grpcface"
	"devshard/testenv/mockchain/seed"
)

// Test flow:
//  1. Load a mock chain configuration with a pinned model and six distinct allowance values.
//  2. Query the seeded epoch group before and after rollover and round-trip both replies through protobuf.
//  3. Check that the model pin and every allowance field survive in both epochs.
func TestLoad_CarriesModelUsageAllowanceAcrossEpochs(t *testing.T) {
	t.Parallel()
	const (
		epochIndex    = 1
		model         = "test/allowance"
		repository    = "test/model"
		privateFile   = 0o600
		configuration = `participants:
  - address: gonka1abc
epoch_groups:
  - epoch_index: %d
    model_id: %s
    hf_repo: %s
    usage_allowance:
      service_tokens: %d
      tool_call_header: %d
      argument_header: %d
      prompt_template: %d
      input_spread: %d
      thinking_kwarg: %s
`
	)
	expected := &inferencetypes.UsageAllowance{
		ServiceTokens: 8, ToolCallHeader: 14, ArgumentHeader: 3,
		PromptTemplate: 128, InputSpread: 96, ThinkingKwarg: "thinking",
	}
	data := fmt.Sprintf(configuration, epochIndex, model, repository,
		expected.ServiceTokens, expected.ToolCallHeader, expected.ArgumentHeader,
		expected.PromptTemplate, expected.InputSpread, expected.ThinkingKwarg)
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(data), privateFile))
	store, err := seed.Load(path)
	require.NoError(t, err)
	server := grpcface.NewInferenceServer(store)
	checkSnapshot := func(epoch uint64) {
		t.Helper()
		reply, err := server.EpochGroupData(t.Context(), &inferencetypes.QueryGetEpochGroupDataRequest{
			EpochIndex: epoch, ModelId: model,
		})
		require.NoError(t, err)
		encoded, err := reply.Marshal()
		require.NoError(t, err)
		var decoded inferencetypes.QueryGetEpochGroupDataResponse
		require.NoError(t, decoded.Unmarshal(encoded))
		snapshot := decoded.EpochGroupData.ModelSnapshot
		require.NotNil(t, snapshot)
		require.Equal(t, repository, snapshot.HfRepo)
		require.Equal(t, expected, snapshot.UsageAllowance)
	}
	checkSnapshot(epochIndex)
	store.AdvanceEpochWithoutCatchUp()
	checkSnapshot(epochIndex + 1)
}
