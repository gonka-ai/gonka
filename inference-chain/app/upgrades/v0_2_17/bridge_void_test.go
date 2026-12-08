package v0_2_17

import (
	"context"
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// Mainnet shape at height 7,433,364: pending records before the incident
// (319, 418, 461), after it (462, 463), and fake receipts (312). Run in the
// handler's order, the void step leaves only the pre-incident records for
// the backfill and the EndBlock re-check.
func TestVoidUntrustedBridgeTransactions_BeforeBackfill(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)

	type seed struct {
		epoch  uint64
		block  string
		owner  string
		status types.BridgeTransactionStatus
	}
	const wgnk = "0x972a7a92d92796a98801a8818bcf91f1648f2f68"
	owner := "gonka18w0ph530r2g9jr50mw2jlh88gwypdylrwllahj"
	seeds := []seed{
		{319, "25473317", owner, types.BridgeTransactionStatus_BRIDGE_PENDING},
		{418, "26149258", owner, types.BridgeTransactionStatus_BRIDGE_PENDING},
		{461, "26442974", owner, types.BridgeTransactionStatus_BRIDGE_PENDING},
		{462, "26443657", owner, types.BridgeTransactionStatus_BRIDGE_PENDING},
		{462, "26449217", owner, types.BridgeTransactionStatus_BRIDGE_PENDING},
		{462, "26443700", owner, types.BridgeTransactionStatus_BRIDGE_COMPLETED},
		{463, "26450600", owner, types.BridgeTransactionStatus_BRIDGE_PENDING},
		{312, "99999999", "gonka1kx9mca3xm8u8ypzfuhmxey66u0ufxhs7nm6wc5", types.BridgeTransactionStatus_BRIDGE_PENDING},
	}
	ids := make([]string, len(seeds))
	for i, s := range seeds {
		contract := wgnk
		if s.epoch == 312 {
			contract = "0x0000000000000000000000000000000000000001"
		}
		tx := &types.BridgeTransaction{
			ChainId: "ethereum", ContractAddress: contract, OwnerAddress: s.owner,
			Amount: "1000000000", BlockNumber: s.block, ReceiptIndex: "1", ReceiptsRoot: "0xroot",
			EpochIndex: s.epoch, Status: s.status, TotalValidationPower: 100,
			Validators: []string{"gonka1kx9mca3xm8u8ypzfuhmxey66u0ufxhs7nm6wc5"},
		}
		k.SetBridgeTransaction(ctx, tx)
		ids[i] = tx.Id
	}

	require.NoError(t, voidUntrustedBridgeTransactions(ctx, k))
	n, err := k.BackfillBridgePendingIndex(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, n, "only the 319, 418 and 461 records are indexed")

	status := func(i int) types.BridgeTransactionStatus {
		all, err := k.BridgeTransactionsMap.Iterate(ctx, nil)
		require.NoError(t, err)
		defer all.Close()
		values, err := all.Values()
		require.NoError(t, err)
		for _, v := range values {
			if v.Id == ids[i] {
				return v.Status
			}
		}
		t.Fatalf("record %s not found", ids[i])
		return 0
	}
	want := []types.BridgeTransactionStatus{
		types.BridgeTransactionStatus_BRIDGE_PENDING,
		types.BridgeTransactionStatus_BRIDGE_PENDING,
		types.BridgeTransactionStatus_BRIDGE_PENDING,
		types.BridgeTransactionStatus_BRIDGE_VOIDED,
		types.BridgeTransactionStatus_BRIDGE_VOIDED,
		types.BridgeTransactionStatus_BRIDGE_COMPLETED,
		types.BridgeTransactionStatus_BRIDGE_VOIDED,
		types.BridgeTransactionStatus_BRIDGE_VOIDED,
	}
	for i := range seeds {
		require.Equal(t, want[i], status(i), "epoch %d block %s", seeds[i].epoch, seeds[i].block)
	}

	for _, e := range []uint64{312, 462, 463} {
		marked, err := k.BridgeRecheckEpochs.Has(ctx, e)
		require.NoError(t, err)
		require.False(t, marked, "epoch %d must not be queued for the re-check", e)
		require.Zero(t, pendingIndexCount(t, ctx, k, e), "epoch %d must have no pending index entry", e)
	}
	for _, e := range []uint64{319, 418, 461} {
		marked, err := k.BridgeRecheckEpochs.Has(ctx, e)
		require.NoError(t, err)
		require.True(t, marked, "epoch %d is queued for the re-check", e)
		require.Equal(t, 1, pendingIndexCount(t, ctx, k, e))
	}

	events := ctx.EventManager().Events()
	reasons := map[string]int{}
	for _, ev := range events {
		if ev.Type != keeper.EventTypeBridgeTransactionVoided {
			continue
		}
		for _, a := range ev.Attributes {
			if a.Key == "reason" {
				reasons[a.Value]++
			}
		}
	}
	require.Equal(t, map[string]int{bridgeIncidentVoidReason: 3, bridgeInvalidReceiptVoidReason: 1}, reasons)

	// A second run finds nothing left to void.
	again, err := k.VoidPendingBridgeTransactions(ctx, bridgeIncidentEpochs, bridgeIncidentVoidReason)
	require.NoError(t, err)
	require.Zero(t, again)
}

func pendingIndexCount(t *testing.T, ctx context.Context, k keeper.Keeper, epoch uint64) int {
	t.Helper()
	it, err := k.BridgePendingByEpoch.Iterate(ctx, collections.NewPrefixedPairRange[uint64, string](epoch))
	require.NoError(t, err)
	defer it.Close()
	keys, err := it.Keys()
	require.NoError(t, err)
	return len(keys)
}
