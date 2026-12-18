package keeper

import (
	"errors"
	"fmt"
	"math"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
	vesting "github.com/productscience/inference/x/streamvesting/types"
)

const payoutBatchSize = 8

// ProcessPayouts runs after the previous block's vesting unlock. Freeze the
// upper epoch for each pass so new arrivals cannot starve earlier failures.
func (k Keeper) ProcessPayouts(ctx sdk.Context) error {
	current, ok := k.GetEffectiveEpochIndex(ctx)
	if !ok || current == 0 {
		return nil
	}
	if err := k.migratePayouts(ctx); err != nil {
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
	batch, err := payoutKeys(ctx, k.PendingPayouts, r)
	if err != nil {
		return err
	}
	for _, key := range batch {
		if err := k.paySettlement(ctx, key); err != nil {
			k.LogError("Payment deferred", types.Settle, "participant", key.K2(), "epoch", key.K1(), "error", err)
		}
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
func payoutKeys[K any](ctx sdk.Context, rows collections.Map[K, types.SettleAmount], r *collections.Range[K]) ([]K, error) {
	it, err := rows.Iterate(ctx, r)
	if err != nil {
		return nil, err
	}
	var keys []K
	for ; it.Valid() && len(keys) < payoutBatchSize; it.Next() {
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
func (k Keeper) migratePayouts(ctx sdk.Context) error {
	r := new(collections.Range[sdk.AccAddress])
	cursor, err := k.legacyPayoutCursor.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	first := errors.Is(err, collections.ErrNotFound)
	if len(cursor.K2()) > 0 {
		r.StartExclusive(cursor.K2())
	}
	batch, err := payoutKeys(ctx, k.SettleAmounts, r)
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
		prunedThrough = pruning.ClaimRecipientsPrunedEpoch
	}
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	for _, addr := range batch {
		if err := k.migratePayout(ctx, addr, params, prunedThrough); err != nil {
			k.LogError("Legacy payment deferred", types.Settle, "participant", addr, "error", err)
		}
	}
	var after []byte
	if len(batch) == payoutBatchSize {
		after = batch[len(batch)-1]
	}
	return k.legacyPayoutCursor.Set(ctx, collections.Join(prunedThrough, after))
}

func (k Keeper) migratePayout(ctx sdk.Context, addr sdk.AccAddress, params types.Params, prunedThrough int64) error {
	row, err := k.SettleAmounts.Get(ctx, addr)
	if err != nil {
		return err
	}
	// Never infer the default address if routing history was already gone at upgrade.
	if row.Recipient == "" && prunedThrough > 0 && row.EpochIndex <= uint64(prunedThrough) {
		return fmt.Errorf("recipient history pruned for epoch %d", row.EpochIndex)
	}
	cache, commit := ctx.CacheContext()
	if err := k.insertPayout(cache, addr, row, params); err != nil {
		return err
	}
	if err := k.SettleAmounts.Remove(cache, addr); err != nil {
		return err
	}
	commit()
	return nil
}

func (k Keeper) paySettlement(ctx sdk.Context, key payoutKey) error {
	row, err := k.PendingPayouts.Get(ctx, key)
	if err != nil {
		return err
	}
	if row.EpochIndex != key.K1() || row.Participant != key.K2().String() {
		return fmt.Errorf("payment key mismatch")
	}
	if row.WorkCoins > math.MaxInt64 || row.RewardCoins > math.MaxInt64 {
		return fmt.Errorf("payment exceeds int64")
	}
	if row.WorkVestingPeriod > vesting.MaxVestingEpochs || row.RewardVestingPeriod > vesting.MaxVestingEpochs {
		return fmt.Errorf("vesting period exceeds limit")
	}

	cache, commit := ctx.CacheContext()
	if err := k.PayParticipantFromEscrow(cache, row.Recipient, int64(row.WorkCoins), "work_coins:"+row.Participant, &row.WorkVestingPeriod); err != nil {
		return err
	}
	if err := k.PayParticipantFromModule(cache, row.Recipient, int64(row.RewardCoins), types.ModuleName, "reward_coins:"+row.Participant, &row.RewardVestingPeriod); err != nil {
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
	if err := k.applyMaintenanceCredit(cache, key.K2(), row.MaintenanceCredit); err != nil {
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
