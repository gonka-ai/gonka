package keeper

import (
	"context"
	"fmt"
	"strconv"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

// EventTypeBridgeTransactionVoided is emitted once per inbound record that is voided.
const EventTypeBridgeTransactionVoided = "bridge_transaction_voided"

// VoidPendingBridgeTransactions marks every BRIDGE_PENDING inbound record of
// the given epochs as BRIDGE_VOIDED and drops it from the re-check index.
// A voided record is never completed and pays nothing. It stays in state so
// it can still be queried. Any write error is returned, so a caller can stop
// instead of leaving some records pending.
func (k Keeper) VoidPendingBridgeTransactions(ctx context.Context, epochs []uint64, reason string) (int, error) {
	if len(epochs) == 0 {
		return 0, nil
	}
	targets := make(map[uint64]struct{}, len(epochs))
	for _, e := range epochs {
		targets[e] = struct{}{}
	}

	it, err := k.BridgeTransactionsMap.Iterate(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("iterate bridge transactions: %w", err)
	}
	txs, err := it.Values()
	it.Close()
	if err != nil {
		return 0, fmt.Errorf("read bridge transactions: %w", err)
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	n := 0
	for i := range txs {
		tx := txs[i]
		if tx.Status != types.BridgeTransactionStatus_BRIDGE_PENDING {
			continue
		}
		if _, ok := targets[tx.EpochIndex]; !ok {
			continue
		}
		key, id, _, err := buildBridgeTransactionKey(&tx)
		if err != nil {
			return n, fmt.Errorf("bridge transaction %q: build key: %w", tx.Id, err)
		}
		// Only the status changes. Voters a legacy record keeps inline stay
		// with it; sub-keyed voters are not touched.
		tx.Id = id
		tx.Status = types.BridgeTransactionStatus_BRIDGE_VOIDED
		if err := k.BridgeTransactionsMap.Set(ctx, key, tx); err != nil {
			return n, fmt.Errorf("bridge transaction %q: store voided status: %w", id, err)
		}
		k.removeBridgePending(ctx, tx.EpochIndex, id)

		sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
			EventTypeBridgeTransactionVoided,
			sdk.NewAttribute("id", id),
			sdk.NewAttribute("epoch_index", strconv.FormatUint(tx.EpochIndex, 10)),
			sdk.NewAttribute("chain_id", tx.ChainId),
			sdk.NewAttribute("contract_address", tx.ContractAddress),
			sdk.NewAttribute("owner_address", tx.OwnerAddress),
			sdk.NewAttribute("amount", tx.Amount),
			sdk.NewAttribute("reason", reason),
		))
		n++
	}
	return n, nil
}
