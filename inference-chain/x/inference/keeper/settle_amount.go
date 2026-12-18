package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

type payoutKey = collections.Pair[uint64, sdk.AccAddress]

// The single-host query returns the oldest unpaid epoch. SettleAmountAll
// exposes all epochs, with pagination.
func (k Keeper) GetSettleAmount(ctx context.Context, participant string) (types.SettleAmount, bool) {
	addr, err := sdk.AccAddressFromBech32(participant)
	if err != nil {
		return types.SettleAmount{}, false
	}
	legacy, legacyErr := k.SettleAmounts.Get(ctx, addr)
	it, err := k.PayoutsByHost.Iterate(ctx, collections.NewPrefixedPairRange[sdk.AccAddress, uint64](addr))
	if err != nil {
		return types.SettleAmount{}, false
	}
	defer it.Close()
	if !it.Valid() {
		return legacy, legacyErr == nil
	}
	key, err := it.Key()
	if err != nil {
		return types.SettleAmount{}, false
	}
	if legacyErr == nil && legacy.EpochIndex <= key.K2() {
		return legacy, true
	}
	row, err := k.PendingPayouts.Get(ctx, collections.Join(key.K2(), addr))
	return row, err == nil
}

func (k Keeper) recordPayout(ctx sdk.Context, row types.SettleAmount, params types.Params) error {
	addr, err := sdk.AccAddressFromBech32(row.Participant)
	if err != nil {
		return err
	}
	legacy, err := k.SettleAmounts.Get(ctx, addr)
	if err == nil && legacy.EpochIndex == row.EpochIndex {
		return fmt.Errorf("existing legacy payment for %s", row.Participant)
	}
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.insertPayout(ctx, addr, row, params); err != nil {
		return err
	}
	k.SafeLogSubAccountTransaction(ctx, types.ModuleName, row.Participant, types.SettleSubAccount, row.GetTotalCoins(), "awaiting payment")
	k.SafeLogSubAccountTransactionUint(ctx, row.Participant, types.ModuleName, types.OwedSubAccount, row.WorkCoins, "moved to settled")
	return nil
}

// Called inside the settlement or migration cache. Snapshot routing and terms
// before overrides are pruned or a later maintenance window replaces this one.
func (k Keeper) insertPayout(ctx sdk.Context, addr sdk.AccAddress, row types.SettleAmount, params types.Params) error {
	if row.Participant != addr.String() || params.TokenomicsParams == nil {
		return fmt.Errorf("invalid settlement for %s", addr)
	}
	key := collections.Join(row.EpochIndex, addr)
	exists, err := k.PendingPayouts.Has(ctx, key)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("duplicate payment for %s epoch %d", addr, row.EpochIndex)
	}
	if row.Recipient == "" {
		recipient, err := k.ResolveClaimRecipientAddress(ctx, row.Participant, row.EpochIndex)
		if err != nil {
			return err
		}
		row.Recipient = recipient.String()
	}
	row.SeedSignature = ""
	row.LastClaimAttempt = 0
	row.WorkVestingPeriod = params.TokenomicsParams.WorkVestingPeriod
	row.RewardVestingPeriod = params.TokenomicsParams.RewardVestingPeriod
	row.MaintenanceCredit, err = k.earnedMaintenanceCredit(ctx, addr, row.EpochIndex)
	if err != nil {
		return err
	}
	if err = k.PendingPayouts.Set(ctx, key, row); err != nil {
		return err
	}
	return k.PayoutsByHost.Set(ctx, collections.Join(addr, row.EpochIndex))
}
