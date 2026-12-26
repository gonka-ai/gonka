package keeper

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"math/bits"
	"slices"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/productscience/inference/x/inference/types"
)

func (k msgServer) SettleDevshardEscrow(goCtx context.Context, msg *types.MsgSettleDevshardEscrow) (*types.MsgSettleDevshardEscrowResponse, error) {
	if err := k.CheckPermission(goCtx, msg, EscrowAllowListPermission); err != nil {
		return nil, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)

	escrow, found := k.GetDevshardEscrow(goCtx, msg.EscrowId)
	if !found {
		return nil, fmt.Errorf("escrow %d not found", msg.EscrowId)
	}

	// A new escrow stores its creation block hash as its sampling seed. Require
	// that block to commit before settlement can inspect the sampled committee;
	// otherwise create+settle can atomically roll back every unfavorable draw.
	// Simulation can carry the last committed header, so enforce this only when
	// finalizing a block. Existing escrows keep their original stored seeds.
	blockHash := ctx.HeaderInfo().Hash
	if ctx.ExecMode() == sdk.ExecModeFinalize && len(blockHash) > 0 && escrow.AppHash == hex.EncodeToString(blockHash) {
		return nil, fmt.Errorf("escrow %d cannot settle in its creation block", msg.EscrowId)
	}

	warmKeyChecker := func(granter, grantee string) (bool, error) {
		return k.HasWarmKeyGrant(goCtx, granter, grantee)
	}
	params, err := k.GetParams(goCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to get params: %w", err)
	}
	devshardParams := params.DevshardEscrowParams
	if devshardParams == nil {
		return nil, fmt.Errorf("devshard escrow params not configured")
	}
	stored, err := k.GetApprovedVersions(goCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to get approved devshard versions: %w", err)
	}
	approved := make([]*types.DevshardApprovedVersion, len(stored))
	for i := range stored {
		approved[i] = &stored[i]
	}
	// Policy store selects verification. DERIVED names always credit
	// assigned-missed-invalid and never log sampled, even when
	// apply_sampled_pass_count is true. The flag only affects SAMPLED names:
	// false keeps derived punishment and logs sampled; true applies sampled.
	passCount, err := k.PassCountFor(goCtx, msg.StateRootAndProtocolVersion)
	if err != nil {
		return nil, fmt.Errorf("failed to get pass_count for version %q: %w", msg.StateRootAndProtocolVersion, err)
	}
	if err := VerifyDevshardSettlement(escrow, msg, devshardParams, approved, warmKeyChecker, passCount); err != nil {
		return nil, err
	}

	if len(escrow.Slots) == 0 {
		return nil, fmt.Errorf("escrow %d has no slots", escrow.Id)
	}
	currentEpochIndex, found := k.GetEffectiveEpochIndex(goCtx)
	if !found {
		return nil, fmt.Errorf("failed to get effective epoch index")
	}
	if currentEpochIndex < escrow.EpochIndex || currentEpochIndex > escrow.EpochIndex+1 {
		return nil, fmt.Errorf("devshard settlement only supports current or previous epoch: current epoch %d, escrow epoch %d", currentEpochIndex, escrow.EpochIndex)
	}

	uniqueAddrs := make([]string, 0, len(escrow.Slots))
	seenAddrs := make(map[string]bool, len(escrow.Slots))
	for _, addr := range escrow.Slots {
		if seenAddrs[addr] {
			continue
		}
		seenAddrs[addr] = true
		uniqueAddrs = append(uniqueAddrs, addr)
	}
	slices.Sort(uniqueAddrs)

	participantByAddr := make(map[string]*types.Participant, len(uniqueAddrs))
	treatAsCurrentEpochSettle := make(map[string]bool, len(uniqueAddrs))
	forfeitPayout := make(map[string]bool, len(uniqueAddrs))
	for _, addr := range uniqueAddrs {
		participant, found := k.GetParticipant(goCtx, addr)
		if !found {
			return nil, fmt.Errorf("participant %s not found", addr)
		}
		participantByAddr[addr] = &participant
		participantAddr, err := sdk.AccAddressFromBech32(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid participant address %s: %w", addr, err)
		}
		excluded, err := k.ExcludedParticipantsMap.Has(ctx, collections.Join(escrow.EpochIndex, participantAddr))
		if err != nil {
			return nil, fmt.Errorf("failed to check participant exclusion for %s in epoch %d: %w", addr, escrow.EpochIndex, err)
		}
		forfeitPayout[addr] = excluded
		if escrow.EpochIndex != currentEpochIndex {
			treatAsCurrentEpochSettle[addr] = false
			continue
		}
		if _, accountsSettled := k.GetEpochPerformanceSummary(goCtx, currentEpochIndex, addr); accountsSettled {
			treatAsCurrentEpochSettle[addr] = false
			continue
		}
		active, err := k.ActiveParticipantsSet.Has(ctx, collections.Join(currentEpochIndex, participantAddr))
		if err != nil {
			return nil, fmt.Errorf("failed to check active participant set for %s: %w", addr, err)
		}
		treatAsCurrentEpochSettle[addr] = active
	}
	touchedParticipants := make(map[string]bool)

	totalSlots := uint64(len(escrow.Slots))
	passPolicy := DevshardPassPolicyFor(passCount, escrow.ValidationRate)
	passPolicy.ApplySampled = devshardParams.GetApplySampledPassCount()
	passPolicy.Logger = k
	feePerSlot := msg.Fees / totalSlots
	remainderFees := msg.Fees % totalSlots

	grossByAddr := make(map[string]uint64)
	for _, hs := range msg.HostStats {
		if int(hs.SlotId) >= len(escrow.Slots) {
			return nil, fmt.Errorf("host_stats slot_id %d out of range", hs.SlotId)
		}
		addr := escrow.Slots[hs.SlotId]

		gross, carry := bits.Add64(grossByAddr[addr], hs.Cost, 0)
		if carry != 0 {
			return nil, fmt.Errorf("validator cost overflow for %s", addr)
		}

		gross, carry = bits.Add64(gross, feePerSlot, 0)
		if carry != 0 {
			return nil, fmt.Errorf("validator fee share overflow for %s", addr)
		}

		if remainderFees > 0 {
			gross, carry = bits.Add64(gross, 1, 0)
			if carry != 0 {
				return nil, fmt.Errorf("validator remainder fee overflow for %s", addr)
			}
			remainderFees--
		}
		grossByAddr[addr] = gross
	}

	if remainderFees != 0 {
		return nil, fmt.Errorf("failed to allocate all remainder fees, %d left", remainderFees)
	}

	var totalGross uint64
	for _, payout := range grossByAddr {
		nextTotal, carry := bits.Add64(totalGross, payout, 0)
		if carry != 0 {
			return nil, fmt.Errorf("total validator payout overflow")
		}
		totalGross = nextTotal
	}
	if totalGross > escrow.Amount {
		return nil, fmt.Errorf("total payout %d exceeds escrow amount %d", totalGross, escrow.Amount)
	}

	netByAddr, err := k.applyWorkCoinsBurn(goCtx, grossByAddr, params.TokenomicsParams.GetWorkCoinsBurnRateBps())
	if err != nil {
		return nil, err
	}

	var governancePayout uint64
	for _, addr := range uniqueAddrs {
		if !forfeitPayout[addr] {
			continue
		}
		nextGovernancePayout, carry := bits.Add64(governancePayout, netByAddr[addr], 0)
		if carry != 0 {
			return nil, fmt.Errorf("forfeited validator payout overflow")
		}
		governancePayout = nextGovernancePayout
	}
	if governancePayout > 0 {
		if governancePayout > math.MaxInt64 {
			return nil, fmt.Errorf("governance payout amount %d exceeds max int64", governancePayout)
		}
		coins, err := types.GetCoins(int64(governancePayout))
		if err != nil {
			return nil, fmt.Errorf("invalid governance payout amount: %w", err)
		}
		memo := fmt.Sprintf("forfeited_work_coins_to_governance:epoch=%d", escrow.EpochIndex)
		if err := k.BankKeeper.SendCoinsFromModuleToModule(goCtx, types.ModuleName, govtypes.ModuleName, coins, memo); err != nil {
			return nil, fmt.Errorf("failed to transfer forfeited work coins to governance: %w", err)
		}
	}

	paidValidators := make(map[string]bool)
	for _, addr := range escrow.Slots {
		payout := netByAddr[addr]
		if payout == 0 || paidValidators[addr] {
			continue
		}
		paidValidators[addr] = true
		if forfeitPayout[addr] {
			continue
		}

		if treatAsCurrentEpochSettle[addr] {
			participant, found := participantByAddr[addr]
			if !found {
				return nil, fmt.Errorf("participant %s not found", addr)
			}
			if err := k.AddToCoinBalance(goCtx, participant, payout, "devshard_settle"); err != nil {
				return nil, err
			}
			touchedParticipants[addr] = true
		} else if err := k.payDevshardParticipant(goCtx, addr, escrow.EpochIndex, payout, "devshard_escrow_payment"); err != nil {
			return nil, fmt.Errorf("pay participant %s for epoch %d: %w", addr, escrow.EpochIndex, err)
		}
	}

	refund := escrow.Amount - totalGross
	if refund > 0 {
		if refund > math.MaxInt64 {
			return nil, fmt.Errorf("refund amount %d exceeds max int64", refund)
		}
		creatorAddr, err := sdk.AccAddressFromBech32(escrow.Creator)
		if err != nil {
			return nil, fmt.Errorf("invalid creator address: %w", err)
		}
		coins, err := types.GetCoins(int64(refund))
		if err != nil {
			return nil, fmt.Errorf("invalid refund amount: %w", err)
		}
		err = k.BankKeeper.SendCoinsFromModuleToAccount(goCtx, types.ModuleName, creatorAddr, coins, "devshard_escrow_refund")
		if err != nil {
			return nil, fmt.Errorf("failed to refund creator: %w", err)
		}
	}

	recordWork, err := k.workEpochOpen(goCtx, escrow.EpochIndex)
	if err != nil {
		return nil, err
	}
	// Aggregate host stats per validator per epoch (deterministic: iterate msg.HostStats by slot_id order)
	seenValidators := make(map[string]bool)
	for _, hs := range msg.HostStats {
		addr := escrow.Slots[hs.SlotId]
		participantAddr, err := sdk.AccAddressFromBech32(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid participant address %s: %w", addr, err)
		}
		_, seen := seenValidators[addr]
		firstForValidator := !seen
		adjusted := *hs
		assignedToSlot := uint64(0)
		if treatAsCurrentEpochSettle[addr] {
			var err error
			if recordWork && hs.Cost > 0 {
				key := additionalWorkKey(escrow.EpochIndex, escrow.ModelId, msg.StateRootAndProtocolVersion, addr)
				if err := k.addWorkValue(goCtx, key, hs.Cost); err != nil {
					return nil, err
				}
			}
			assignedToSlot, err = types.DevshardAssignedForSettlement(msg.StateRootAndProtocolVersion, msg.Nonce, totalSlots, hs)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve assigned count for slot %d: %w", hs.SlotId, err)
			}
		}
		// TODO: waive only challenge-window misses. Host stats are epoch totals, so all misses are waived for now.
		adjusted, assignedToSlot = k.WaiveDevshardMissesForActiveChallenge(goCtx, addr, adjusted, assignedToSlot)
		if err := k.UpdateDevshardHostEpochStats(goCtx, escrow.EpochIndex, participantAddr, adjusted, firstForValidator); err != nil {
			return nil, fmt.Errorf("failed to aggregate host stats: %w", err)
		}
		if treatAsCurrentEpochSettle[addr] {
			participant, found := participantByAddr[addr]
			if !found {
				return nil, fmt.Errorf("participant %s not found", addr)
			}
			if err := AggregateDevshardHostStatsIntoCurrentEpochStats(participant, adjusted, assignedToSlot, totalSlots, passPolicy); err != nil {
				return nil, fmt.Errorf("failed to aggregate host stats into participant epoch stats: %w", err)
			}
			touchedParticipants[addr] = true
		}
		if firstForValidator {
			seenValidators[addr] = true
		}
	}

	touchedAddrs := make([]string, 0, len(touchedParticipants))
	for addr := range touchedParticipants {
		touchedAddrs = append(touchedAddrs, addr)
	}
	slices.Sort(touchedAddrs)
	for _, addr := range touchedAddrs {
		participant := participantByAddr[addr]
		if err := k.SetParticipant(goCtx, *participant); err != nil {
			return nil, fmt.Errorf("failed to update participant %s: %w", addr, err)
		}
	}

	escrow.Settled = true
	if err := k.SetDevshardEscrow(goCtx, escrow); err != nil {
		return nil, fmt.Errorf("failed to update escrow: %w", err)
	}

	ctx.EventManager().EmitEvent(sdk.NewEvent(
		"devshard_escrow_settled",
		sdk.NewAttribute("escrow_id", fmt.Sprint(escrow.Id)),
		sdk.NewAttribute("state_root_and_protocol_version", msg.StateRootAndProtocolVersion),
		sdk.NewAttribute("settler", msg.Settler),
		sdk.NewAttribute("total_payout", fmt.Sprint(totalGross)),
		sdk.NewAttribute("fees", fmt.Sprint(msg.Fees)),
		sdk.NewAttribute("remainder", fmt.Sprint(refund)),
	))

	return &types.MsgSettleDevshardEscrowResponse{}, nil
}
