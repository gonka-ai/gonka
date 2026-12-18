package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

// MigrateLegacyPayouts moves each outstanding claim once. Read the old store
// in the parent context so the iterator closes before any changes are applied.
func (k Keeper) MigrateLegacyPayouts(ctx context.Context) error {
	state, err := k.getSettlementState(ctx)
	if err != nil {
		return err
	}
	current, found := k.GetEffectiveEpochIndex(ctx)
	if !found {
		return fmt.Errorf("missing effective epoch during payout migration")
	}
	if current > 0 {
		state.LastSettledEpoch = max(state.LastSettledEpoch, current-1)
	}
	pruning, err := k.PruningState.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	// A page of overrides may have been removed before the watermark advanced.
	prunedThrough := uint64(max(pruning.ClaimRecipientsPrunedEpoch, 0))
	if current > ClaimRecipientPruningThreshold {
		prunedThrough = max(prunedThrough, current-ClaimRecipientPruningThreshold)
	}
	cache, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	err = k.SettleAmounts.Walk(ctx, nil, func(addr sdk.AccAddress, row types.SettleAmount) (bool, error) {
		defaultRecipient := row.Participant
		if prunedThrough > 0 && row.EpochIndex <= prunedThrough {
			// Without an explicit override the original recipient is unknown.
			defaultRecipient = ""
		}
		if err := k.insertPayout(cache, addr, row, defaultRecipient); err != nil {
			return false, err
		}
		return false, k.SettleAmounts.Remove(cache, addr)
	})
	if err != nil {
		return fmt.Errorf("migrate legacy payouts: %w", err)
	}
	if err := k.settlementState.Set(cache, state); err != nil {
		return err
	}
	commit()
	return nil
}
