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
	keys, err := k.payoutKeys(ctx, r, maxSynchronousPayouts)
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
	state, err := k.getSettlementState(ctx)
	if err != nil {
		return err
	}
	through := current - 1
	r := new(collections.Range[payoutKey])
	if len(state.RetryHost) > 0 {
		through = min(through, state.RetryThrough)
		r.StartExclusive(collections.Join(state.RetryEpoch, sdk.AccAddress(state.RetryHost)))
	}
	r.EndExclusive(collections.PairPrefix[uint64, sdk.AccAddress](through + 1))
	batch, err := k.payoutKeys(ctx, r, payoutBatchSize)
	if err != nil {
		return err
	}
	if err := k.payBatch(ctx, batch); err != nil {
		return err
	}
	if len(batch) == payoutBatchSize {
		last := batch[len(batch)-1]
		state.RetryThrough = through
		state.RetryEpoch = last.K1()
		state.RetryHost = last.K2()
	} else if len(state.RetryHost) > 0 {
		state = types.SettlementState{LastSettledEpoch: state.LastSettledEpoch}
	} else {
		return nil
	}
	return k.settlementState.Set(ctx, state)
}

func (k Keeper) getSettlementState(ctx context.Context) (types.SettlementState, error) {
	state, err := k.settlementState.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return types.SettlementState{}, nil
	}
	return state, err
}

// Close the iterator before any writes. Count failed payments against the limit.
func (k Keeper) payoutKeys(ctx context.Context, r collections.Ranger[payoutKey], limit int) ([]payoutKey, error) {
	it, err := k.PendingPayouts.Iterate(ctx, r)
	if err != nil {
		return nil, err
	}
	var keys []payoutKey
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
	if row.WorkCoins > 0 {
		if err := k.AddTokenomicsData(cache, &types.TokenomicsData{TotalFees: row.WorkCoins}); err != nil {
			return err
		}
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
