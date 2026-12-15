package v0_2_17

import (
	"context"
	"strconv"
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
	ctx = ctx.WithChainID(mainnetChainID)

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

// The epoch numbers name the untrusted records only on mainnet. On any
// other chain the step voids nothing and the backfill queues every record.
func TestVoidUntrustedBridgeTransactions_NoOpOffMainnet(t *testing.T) {
	for _, chainID := range []string{"gonka-testnet", ""} {
		k, ctx := keepertest.InferenceKeeper(t)
		ctx = ctx.WithChainID(chainID)
		for _, epoch := range []uint64{312, 462, 463} {
			k.SetBridgeTransaction(ctx, pendingBridgeRecord(epoch, "2644"+strconv.FormatUint(epoch, 10)))
		}

		require.NoError(t, voidUntrustedBridgeTransactions(ctx, k))
		for _, tx := range storedBridgeRecords(t, ctx, k) {
			require.Equal(t, types.BridgeTransactionStatus_BRIDGE_PENDING, tx.Status, "chain %q epoch %d", chainID, tx.EpochIndex)
		}
		n, err := k.BackfillBridgePendingIndex(ctx)
		require.NoError(t, err)
		require.Equal(t, 3, n, "chain %q", chainID)
	}
}

// A record that keeps its voters inline in the stored value, as records
// written before the per-validator sub-keys did, keeps them when voided.
func TestVoidPendingBridgeTransactions_KeepsInlineVoters(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ctx = ctx.WithChainID(mainnetChainID)
	k.SetBridgeTransaction(ctx, pendingBridgeRecord(462, "26443657"))

	// SetBridgeTransaction moves voters to sub-keys. Write the legacy shape directly.
	inline := []string{"gonka1kx9mca3xm8u8ypzfuhmxey66u0ufxhs7nm6wc5", "gonka18w0ph530r2g9jr50mw2jlh88gwypdylrwllahj"}
	it, err := k.BridgeTransactionsMap.Iterate(ctx, nil)
	require.NoError(t, err)
	kvs, err := it.KeyValues()
	it.Close()
	require.NoError(t, err)
	require.Len(t, kvs, 1)
	legacy := kvs[0].Value
	legacy.Validators = inline
	require.NoError(t, k.BridgeTransactionsMap.Set(ctx, kvs[0].Key, legacy))

	require.NoError(t, voidUntrustedBridgeTransactions(ctx, k))

	stored, err := k.BridgeTransactionsMap.Get(ctx, kvs[0].Key)
	require.NoError(t, err)
	require.Equal(t, types.BridgeTransactionStatus_BRIDGE_VOIDED, stored.Status)
	require.Equal(t, inline, stored.Validators)
	require.Equal(t, legacy.TotalValidationPower, stored.TotalValidationPower)
}

func pendingBridgeRecord(epoch uint64, block string) *types.BridgeTransaction {
	return &types.BridgeTransaction{
		ChainId: "ethereum", ContractAddress: "0x972a7a92d92796a98801a8818bcf91f1648f2f68",
		OwnerAddress: "gonka18w0ph530r2g9jr50mw2jlh88gwypdylrwllahj", Amount: "1000000000",
		BlockNumber: block, ReceiptIndex: "1", ReceiptsRoot: "0xroot",
		EpochIndex: epoch, Status: types.BridgeTransactionStatus_BRIDGE_PENDING, TotalValidationPower: 100,
	}
}

func storedBridgeRecords(t *testing.T, ctx context.Context, k keeper.Keeper) []types.BridgeTransaction {
	t.Helper()
	it, err := k.BridgeTransactionsMap.Iterate(ctx, nil)
	require.NoError(t, err)
	defer it.Close()
	values, err := it.Values()
	require.NoError(t, err)
	return values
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
