package v0_2_18

import (
	"testing"

	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
)

// TestUpgradeName pins the future on-chain proposal name. The governance
// proposal and UpgradeName must stay identical or the handler will not run.
func TestUpgradeName(t *testing.T) {
	require.Equal(t, "v0.2.18", UpgradeName)
}

// Test flow:
// 1. Store params whose PoC block has a nil model-exit schedule list.
// 2. Run the migration and check that the stored list stays empty.
func TestMigrateModelExitSchedulesWritesEmptyList(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.NotNil(t, params.PocParams)
	params.PocParams.ModelExitSchedules = nil
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, migrateModelExitSchedules(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Empty(t, updated.PocParams.ModelExitSchedules)
	require.NoError(t, migrateModelExitSchedules(ctx, k))
}
