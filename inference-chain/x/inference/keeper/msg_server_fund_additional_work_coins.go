package keeper

import (
	"context"
	"errors"
	"fmt"
	"math"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/productscience/inference/x/inference/types"
)

// An empty participant stores the funded amount. Other entries store signed
// execution costs. Hex encoding keeps the delimiter unambiguous for arbitrary input bytes.
type workKey = collections.Triple[uint64, string, string]

func additionalWorkKey(epoch uint64, model, version, participant string) workKey {
	return collections.Join3(epoch, fmt.Sprintf("%x/%x", model, version), participant)
}

func (k Keeper) addWorkValue(ctx context.Context, key workKey, amount uint64) error {
	value, err := k.AdditionalWork.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		value = sdkmath.ZeroInt()
	} else if err != nil {
		return err
	}
	value = value.Add(sdkmath.NewIntFromUint64(amount))
	if key.K3() == "" && !value.IsInt64() {
		return fmt.Errorf("additional work pool exceeds int64")
	}
	return k.AdditionalWork.Set(ctx, key, value)
}

func (k Keeper) workEpochOpen(ctx context.Context, epoch uint64) (bool, error) {
	open, err := k.WorkOpenEpoch.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return false, nil
	}
	return epoch > 0 && open == epoch, err
}

func (k msgServer) FundAdditionalWorkCoins(ctx context.Context, msg *types.MsgFundAdditionalWorkCoins) (*types.MsgFundAdditionalWorkCoinsResponse, error) {
	if err := k.CheckPermission(ctx, msg, AccountPermission); err != nil {
		return nil, err
	}
	epoch, ok := k.GetEffectiveEpochIndex(ctx)
	if !ok || epoch == 0 || msg.Epoch != epoch {
		return nil, fmt.Errorf("funding requires the current epoch")
	}
	open, err := k.workEpochOpen(ctx, epoch)
	if err != nil {
		return nil, err
	}
	if !open {
		return nil, fmt.Errorf("additional work funding is closed")
	}
	if msg.Amount == 0 || msg.Amount > math.MaxInt64 {
		return nil, fmt.Errorf("invalid funding amount")
	}
	group, found := k.GetEpochGroupData(ctx, epoch, msg.ModelId)
	if msg.ModelId == "" || !found || len(group.ValidationWeights) == 0 {
		return nil, fmt.Errorf("inactive model")
	}
	if types.ValidateApprovedVersionName(msg.ProtocolVersion) != nil || !k.HasApprovedVersion(ctx, msg.ProtocolVersion) {
		return nil, fmt.Errorf("unapproved protocol version")
	}
	sender, err := sdk.AccAddressFromBech32(msg.Sender)
	if err != nil {
		return nil, err
	}
	coins, err := types.GetCoins(int64(msg.Amount))
	if err != nil {
		return nil, err
	}
	cache, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	if err = k.addWorkValue(cache, additionalWorkKey(epoch, msg.ModelId, msg.ProtocolVersion, ""), msg.Amount); err != nil {
		return nil, err
	}
	if err = k.BankKeeper.SendCoinsFromAccountToModule(cache, sender, types.ModuleName, coins, "additional_work_coins"); err != nil {
		return nil, err
	}
	commit()
	return &types.MsgFundAdditionalWorkCoinsResponse{}, nil
}

// Run once in the account settlement cache, before either claim or direct payout.
// Entries are ordered by pool. Only approved markets and settled slots create rows.
func (k Keeper) applyAdditionalWorkCoins(ctx sdk.Context, epoch uint64, participants []types.Participant, amounts []*SettleResult, rate uint32) error {
	it, err := k.AdditionalWork.Iterate(ctx, collections.NewPrefixedTripleRange[uint64, string, string](epoch))
	if err != nil {
		return err
	}
	rows, err := it.KeyValues()
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	ctx, commit := ctx.CacheContext()
	recipients := make(map[string]*types.SettleAmount, len(amounts))
	for i, a := range amounts {
		if a.Error == nil && participants[i].Status == types.ParticipantStatus_ACTIVE {
			recipients[a.Settle.Participant] = a.Settle
		}
	}
	unallocated := sdkmath.ZeroInt()
	gross := make(map[string]uint64)
	for i := 0; i < len(rows); {
		start := i
		funds, total := sdkmath.ZeroInt(), sdkmath.ZeroInt()
		for i < len(rows) && rows[i].Key.K2() == rows[start].Key.K2() {
			row := rows[i]
			if row.Key.K3() == "" {
				funds = row.Value
			} else {
				total = total.Add(row.Value)
			}
			if err = k.AdditionalWork.Remove(ctx, row.Key); err != nil {
				return err
			}
			i++
		}
		unallocated = unallocated.Add(funds)
		if funds.IsZero() || total.IsZero() {
			continue
		}
		for _, row := range rows[start:i] {
			addr := row.Key.K3()
			if addr == "" || recipients[addr] == nil {
				continue
			}
			// At most uint32 escrows of uint64 cost times an int64 pool fits in 256 bits.
			share := funds.Mul(row.Value).Quo(total).Uint64()
			if share > math.MaxInt64-gross[addr] {
				return fmt.Errorf("additional work coins overflow")
			}
			gross[addr] += share
			unallocated = unallocated.Sub(sdkmath.NewIntFromUint64(share))
		}
	}
	// As with block rewards, transfer unallocated shares and rounding residue to governance.
	if unallocated.IsPositive() {
		if !unallocated.IsInt64() {
			return fmt.Errorf("unallocated work coins exceed int64")
		}
		coins, err := types.GetCoins(unallocated.Int64())
		if err != nil {
			return err
		}
		if err = k.BankKeeper.SendCoinsFromModuleToModule(ctx, types.ModuleName, govtypes.ModuleName, coins, "additional_work_remainder"); err != nil {
			return err
		}
	}
	net, err := k.applyWorkCoinsBurn(ctx, gross, rate)
	if err != nil {
		return err
	}
	// The cache cannot roll back changes to the in-memory settlement amounts.
	for _, result := range amounts {
		a := result.Settle
		extra := net[a.Participant]
		if extra > uint64(math.MaxInt64-a.GetTotalCoins()) {
			return fmt.Errorf("combined work payment exceeds int64")
		}
	}
	for _, result := range amounts {
		a := result.Settle
		extra := net[a.Participant]
		if extra == 0 {
			continue
		}
		a.WorkCoins += extra
		k.SafeLogSubAccountTransactionUint(ctx, types.ModuleName, a.Participant, types.OwedSubAccount, extra, "additional_work_coins")
	}
	commit()
	return nil
}
