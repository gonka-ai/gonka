package v0_2_18

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// migrateLegacyPayouts moves each outstanding claim once. Read the old store
// in the parent context so the iterator closes before any changes are applied.
func migrateLegacyPayouts(ctx context.Context, k keeper.Keeper) error {
	if initialized, err := k.LastSettledEpoch.Has(ctx); err != nil || initialized {
		return err
	}
	current, found := k.GetEffectiveEpochIndex(ctx)
	if !found {
		return fmt.Errorf("missing effective epoch during payout migration")
	}
	var lastSettled uint64
	if current > 0 {
		lastSettled = current - 1
	}
	// The upgrade runs before EndBlock. Settlement can precede the validator
	// switch even when all hosts have already claimed.
	if next, ok := k.GetUpcomingEpoch(ctx); ok {
		params, err := k.GetParams(ctx)
		if err != nil {
			return err
		}
		if params.EpochParams == nil {
			return fmt.Errorf("missing epoch parameters")
		}
		stages := types.NewEpochContext(*next, *params.EpochParams)
		if sdk.UnwrapSDKContext(ctx).BlockHeight() > stages.EndOfPoCValidation() {
			lastSettled = current
		}
	}
	pruning, err := k.PruningState.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	// A page of overrides may have been removed before the watermark advanced.
	prunedThrough := uint64(max(pruning.ClaimRecipientsPrunedEpoch, 0))
	if current > keeper.ClaimRecipientPruningThreshold {
		prunedThrough = max(prunedThrough, current-keeper.ClaimRecipientPruningThreshold)
	}
	cache, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	var keys keeper.PayoutBatch
	err = k.SettleAmounts.Walk(ctx, nil, func(addr sdk.AccAddress, row types.SettleAmount) (bool, error) {
		if row.EpochIndex > current {
			return false, fmt.Errorf("future settlement epoch %d", row.EpochIndex)
		}
		defaultRecipient := row.Participant
		if prunedThrough > 0 && row.EpochIndex <= prunedThrough {
			// Without an explicit override the original recipient is unknown.
			defaultRecipient = ""
		}
		if err := k.InsertPayout(cache, addr, row, defaultRecipient); err != nil {
			return false, err
		}
		keys.Add(addr, row.EpochIndex)
		lastSettled = max(lastSettled, row.EpochIndex)
		return false, k.SettleAmounts.Remove(cache, addr)
	})
	if err != nil {
		return fmt.Errorf("migrate legacy payouts: %w", err)
	}
	if err := k.LastSettledEpoch.Set(cache, lastSettled); err != nil {
		return err
	}
	// Schedule this upgrade mid-epoch. At settlement height, EndBlock would
	// unlock newly funded schedules and run a second payout batch.
	if err := k.PayRecordedRewards(cache, keys); err != nil {
		k.LogError("Legacy payouts incomplete", types.Settle, "error", err)
		cache.EventManager().EmitEvent(sdk.NewEvent("legacy_payouts_incomplete"))
	}
	commit()
	return nil
}
