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

const maxSynchronousPayouts = 999

// PayoutBatch contains only newly recorded debts in settlement order.
type PayoutBatch []payoutKey

func (batch *PayoutBatch) Add(host sdk.AccAddress, epoch uint64) {
	// Keep one extra key to report excess without growing the batch further.
	if len(*batch) <= maxSynchronousPayouts {
		*batch = append(*batch, collections.Join(host, epoch))
	}
}

// PayRecordedRewards runs after vesting unlocks so a new schedule cannot
// release its first installment in the same epoch.
//
// Performance assumes fewer than 1,000 participants and typical 180-epoch
// schedules. In a local in-memory app with 999 existing schedules, payouts
// took ~0.4 s at 180 epochs and ~5 s at 3,650. Rebenchmark before raising
// the limit or extending vesting. Unlocking old schedules costs extra.
// Failed or excess payments stay recorded for explicit recovery.
func (k Keeper) PayRecordedRewards(ctx sdk.Context, batch PayoutBatch) error {
	if len(batch) == 0 {
		return nil
	}
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	periods := params.TokenomicsParams
	if periods == nil {
		return fmt.Errorf("invalid payout vesting periods")
	}
	for i, key := range batch {
		if i == maxSynchronousPayouts {
			return fmt.Errorf("payout limit reached, unprocessed rewards remain pending")
		}
		if err := k.paySettlement(ctx, key, periods); err != nil {
			k.LogError("Reward payment failed", types.Settle, "participant", key.K1().String(), "epoch", key.K2(), "error", err)
			ctx.EventManager().EmitEvent(sdk.NewEvent("reward_payment_failed",
				sdk.NewAttribute("participant", key.K1().String()),
				sdk.NewAttribute("epoch", fmt.Sprint(key.K2())),
			))
		}
	}
	return nil
}

// Check the final recipient before funding vesting. The bank would otherwise
// detect a blocked recipient only when the first installment unlocks.
func (k Keeper) validatePayoutRecipient(address string) error {
	recipient, err := sdk.AccAddressFromBech32(address)
	if err != nil {
		return err
	}
	if k.BankView.BlockedAddr(recipient) {
		return fmt.Errorf("blocked recipient")
	}
	return nil
}

// Use the terms in effect when paid, as the former claim transaction did.
func (k Keeper) paySettlement(ctx sdk.Context, key payoutKey, periods *types.TokenomicsParams) error {
	row, err := k.PendingPayouts.Get(ctx, key)
	if err != nil {
		return err
	}
	if row.EpochIndex != key.K2() || row.Participant != key.K1().String() {
		return fmt.Errorf("payment key mismatch")
	}
	if row.Recipient == "" {
		return fmt.Errorf("recipient history unavailable")
	}
	if err := k.validatePayoutRecipient(row.Recipient); err != nil {
		return err
	}
	if (row.WorkCoins > 0 && periods.WorkVestingPeriod > vesting.MaxVestingEpochs) ||
		(row.RewardCoins > 0 && periods.RewardVestingPeriod > vesting.MaxVestingEpochs) {
		return fmt.Errorf("invalid payout vesting period")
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
	summary, err := k.EpochPerformanceSummaries.Get(cache, key)
	if err == nil {
		if summary.Claimed {
			return fmt.Errorf("payment already recorded")
		}
		summary.Claimed = true
		if err := k.EpochPerformanceSummaries.Set(cache, key, summary); err != nil {
			return err
		}
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.PendingPayouts.Remove(cache, key); err != nil {
		return err
	}
	commit()
	return nil
}
