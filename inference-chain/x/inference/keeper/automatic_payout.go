package keeper

import (
	"context"
	"errors"
	"fmt"
	"math"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
	vesting "github.com/productscience/inference/x/streamvesting/types"
)

const (
	payoutBatchSize       = 8
	maxSynchronousPayouts = 999
)

// DistributeRewards runs after the vesting unlock so new schedules cannot
// release their first installment in the epoch that earned them.
//
// Performance assumes fewer than 1,000 participants and typical 180-epoch
// schedules. In a local in-memory app with 999 existing schedules, payouts
// took ~0.4 s at 180 epochs and ~5 s at 3,650. Rebenchmark before raising
// the limit or extending vesting. Unlocking old schedules costs extra.
// Any excess or failed payments stay pending for the bounded retry pass.
func (k Keeper) DistributeRewards(ctx sdk.Context, epoch uint64) error {
	r := collections.NewPrefixedPairRange[uint64, sdk.AccAddress](epoch)
	keys, err := payoutKeys(ctx, k.PendingPayouts, r, maxSynchronousPayouts)
	if err != nil {
		return err
	}
	return k.payBatch(ctx, keys)
}

// RetryPayouts visits only prior epochs and migrated obligations. Freeze the
// upper epoch for each pass so new arrivals cannot starve earlier failures.
func (k Keeper) RetryPayouts(ctx sdk.Context) error {
	current, ok := k.GetEffectiveEpochIndex(ctx)
	if !ok || current == 0 {
		return nil
	}
	if err := k.migratePayouts(ctx, current); err != nil {
		k.LogError("Legacy payout migration failed", types.Settle, "error", err)
	}
	through := current - 1
	r := new(collections.Range[payoutKey])
	cursor, err := k.payoutCursor.Get(ctx)
	if err == nil {
		through = min(through, cursor.K1())
		r.StartExclusive(collections.Join(cursor.K2(), cursor.K3()))
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	r.EndExclusive(collections.PairPrefix[uint64, sdk.AccAddress](through + 1))
	batch, err := payoutKeys(ctx, k.PendingPayouts, r, payoutBatchSize)
	if err != nil {
		return err
	}
	if err := k.payBatch(ctx, batch); err != nil {
		return err
	}
	if len(batch) == payoutBatchSize {
		last := batch[len(batch)-1]
		return k.payoutCursor.Set(ctx, collections.Join3(through, last.K1(), last.K2()))
	}
	if cursor.K3() != nil {
		return k.payoutCursor.Remove(ctx)
	}
	return nil
}

// Close the iterator before any writes. Count failed payments against the limit.
func payoutKeys[K any](ctx context.Context, rows collections.Map[K, types.SettleAmount], r collections.Ranger[K], limit int) ([]K, error) {
	it, err := rows.Iterate(ctx, r)
	if err != nil {
		return nil, err
	}
	var keys []K
	for ; it.Valid() && len(keys) < limit; it.Next() {
		key, err := it.Key()
		if err != nil {
			it.Close()
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, it.Close()
}

// Drain the frozen participant-only store incrementally. Moving a row never
// mints coins, resets balances or books settlement a second time.
func (k Keeper) migratePayouts(ctx sdk.Context, current uint64) error {
	r := new(collections.Range[sdk.AccAddress])
	cursor, err := k.legacyPayoutCursor.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	first := errors.Is(err, collections.ErrNotFound)
	if len(cursor.K2()) > 0 {
		r.StartExclusive(cursor.K2())
	}
	batch, err := payoutKeys(ctx, k.SettleAmounts, r, payoutBatchSize)
	if err != nil {
		return err
	}
	if len(batch) == 0 && len(cursor.K2()) == 0 {
		return nil
	}
	// Only history pruned before activation is ambiguous. During migration
	// the pruner saves any override directly on the legacy row.
	prunedThrough := cursor.K1()
	if first {
		pruning, err := k.PruningState.Get(ctx)
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return err
		}
		// The old pruner could delete a page before advancing its watermark.
		// Freeze the entire potentially pruned range at activation.
		if current > math.MaxInt64 {
			return fmt.Errorf("invalid activation epoch %d", current)
		}
		prunedThrough = max(pruning.ClaimRecipientsPrunedEpoch, int64(current)-int64(ClaimRecipientPruningThreshold))
	}
	for _, addr := range batch {
		if err := k.migratePayout(ctx, addr, prunedThrough); err != nil {
			k.LogError("Legacy payment deferred", types.Settle, "participant", addr, "error", err)
		}
	}
	var after []byte
	if len(batch) == payoutBatchSize {
		after = batch[len(batch)-1]
	}
	return k.legacyPayoutCursor.Set(ctx, collections.Join(prunedThrough, after))
}

func (k Keeper) migratePayout(ctx sdk.Context, addr sdk.AccAddress, prunedThrough int64) error {
	row, err := k.SettleAmounts.Get(ctx, addr)
	if err != nil {
		return err
	}
	if row.Recipient == "" {
		recipient, found, err := k.GetClaimRecipientForEpoch(ctx, addr, row.EpochIndex)
		if err != nil {
			return err
		}
		if found {
			row.Recipient = recipient
		} else if prunedThrough <= 0 || row.EpochIndex > uint64(prunedThrough) {
			row.Recipient = addr.String()
		}
		// An empty recipient identifies a debt with ambiguous pre-upgrade
		// routing. Keep it visible and unpaid until reconciled.
	}
	cache, commit := ctx.CacheContext()
	if err := k.insertPayout(cache, addr, row); err != nil {
		return err
	}
	if err := k.SettleAmounts.Remove(cache, addr); err != nil {
		return err
	}
	commit()
	return nil
}

func (k Keeper) payBatch(ctx sdk.Context, batch []payoutKey) error {
	if len(batch) == 0 {
		return nil
	}
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	periods := params.TokenomicsParams
	if periods == nil || periods.WorkVestingPeriod > vesting.MaxVestingEpochs || periods.RewardVestingPeriod > vesting.MaxVestingEpochs {
		return fmt.Errorf("invalid payout vesting periods")
	}
	for _, key := range batch {
		if err := k.paySettlement(ctx, key, periods); err != nil {
			k.LogError("Payment deferred", types.Settle, "participant", key.K2(), "epoch", key.K1(), "error", err)
		}
	}
	return nil
}

// Use the terms in effect when paid, as the former claim transaction did.
func (k Keeper) paySettlement(ctx sdk.Context, key payoutKey, periods *types.TokenomicsParams) error {
	row, err := k.PendingPayouts.Get(ctx, key)
	if err != nil {
		return err
	}
	if row.EpochIndex != key.K1() || row.Participant != key.K2().String() {
		return fmt.Errorf("payment key mismatch")
	}
	if row.Recipient == "" {
		return fmt.Errorf("recipient history unavailable")
	}
	if row.WorkCoins > math.MaxInt64 || row.RewardCoins > math.MaxInt64 {
		return fmt.Errorf("payment exceeds int64")
	}
	cache, commit := ctx.CacheContext()
	if err := k.PayParticipantFromEscrow(cache, row.Recipient, int64(row.WorkCoins), "work_coins:"+row.Participant, &periods.WorkVestingPeriod); err != nil {
		return err
	}
	if err := k.PayParticipantFromModule(cache, row.Recipient, int64(row.RewardCoins), types.ModuleName, "reward_coins:"+row.Participant, &periods.RewardVestingPeriod); err != nil {
		return err
	}
	if err := k.AddTokenomicsData(cache, &types.TokenomicsData{TotalFees: row.WorkCoins}); err != nil {
		return err
	}
	hostKey := collections.Join(key.K2(), key.K1())
	summary, err := k.EpochPerformanceSummaries.Get(cache, hostKey)
	if err == nil {
		if summary.Claimed {
			return fmt.Errorf("payment already recorded")
		}
		summary.Claimed = true
		if err := k.EpochPerformanceSummaries.Set(cache, hostKey, summary); err != nil {
			return err
		}
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.PayoutsByHost.Remove(cache, hostKey); err != nil {
		return err
	}
	if err := k.PendingPayouts.Remove(cache, key); err != nil {
		return err
	}
	commit()
	return nil
}
