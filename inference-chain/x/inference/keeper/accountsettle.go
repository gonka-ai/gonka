package keeper

import (
	"context"
	"fmt"
	"math"
	"math/bits"

	"cosmossdk.io/collections"
	"cosmossdk.io/log/v2"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/types"

	"github.com/shopspring/decimal"
)

type SettleParameters struct {
	TotalSubsidyPaid   int64 `json:"total_subsidy_paid"`
	TotalSubsidySupply int64 `json:"total_subsidy_supply"`
}

func totalForfeitedWorkCoins(participants []types.Participant) (int64, error) {
	var total int64
	for _, participant := range participants {
		if participant.Status != types.ParticipantStatus_INVALID && participant.Status != types.ParticipantStatus_INACTIVE {
			continue
		}
		if participant.CoinBalance <= 0 {
			continue
		}
		if participant.CoinBalance > math.MaxInt64-total {
			return 0, fmt.Errorf("forfeited work coin total exceeds int64")
		}
		total += participant.CoinBalance
	}
	return total, nil
}

func (k *Keeper) GetSettleParameters(ctx context.Context) (*SettleParameters, error) {
	tokenomicsData, found := k.GetTokenomicsData(ctx)
	if !found {
		return nil, fmt.Errorf("tokenomics data not found")
	}
	genesisOnlyParams, found := k.GetGenesisOnlyParams(ctx)
	if !found {
		return nil, fmt.Errorf("genesis only params not found")
	}
	normalizedTotalSuply := sdk.NormalizeCoin(sdk.NewInt64Coin(genesisOnlyParams.SupplyDenom, genesisOnlyParams.StandardRewardAmount))
	return &SettleParameters{
		TotalSubsidyPaid:   int64(tokenomicsData.TotalSubsidies),
		TotalSubsidySupply: normalizedTotalSuply.Amount.Int64(),
	}, nil
}

type bitcoinRewardInputs struct {
	Participants       []types.Participant
	EpochGroupData     types.EpochGroupData
	Params             types.Params
	ValidationParams   *types.ValidationParams
	SettleParameters   *SettleParameters
	ParticipantMLNodes map[string]map[string][]*types.MLNodeInfo
	RewardTransfers    []*types.DelegationRewardTransfer
	RewardPenalties    []*types.DelegationRewardPenalty
}

func (k *Keeper) loadBitcoinRewardInputs(ctx context.Context, epochIndex uint64) (*bitcoinRewardInputs, bool, error) {
	activeParticipants, found := k.GetActiveParticipants(ctx, epochIndex)
	if !found {
		return nil, false, nil
	}
	activeParticipantAddresses := make([]string, len(activeParticipants.Participants))
	for i, participant := range activeParticipants.Participants {
		activeParticipantAddresses[i] = participant.Index
	}
	allParticipants := k.GetParticipants(ctx, activeParticipantAddresses)

	data, found := k.GetEpochGroupData(ctx, epochIndex, "")
	if !found {
		return nil, true, types.ErrCurrentEpochGroupNotFound
	}

	params, err := k.GetParams(ctx)
	if err != nil {
		return nil, true, err
	}

	settleParameters, err := k.GetSettleParameters(ctx)
	if err != nil {
		return nil, true, err
	}

	participantMLNodes := k.AggregateMLNodesFromModelSubgroups(ctx, epochIndex, data.ValidationWeights)
	rewardTransfers, err := k.GetDelegationRewardTransfersForEpoch(ctx, epochIndex)
	if err != nil {
		return nil, true, err
	}
	rewardPenalties, err := k.GetDelegationRewardPenaltiesForEpoch(ctx, epochIndex)
	if err != nil {
		return nil, true, err
	}
	validationParams := params.ValidationParams
	if validationParams == nil {
		validationParams = types.DefaultValidationParams()
		k.LogWarn("ValidationParams not found, using default ones", types.Settle)
	}

	if graceParams, ok := k.GetPunishmentGraceEpoch(ctx, epochIndex); ok && graceParams.BinomTestP0 != nil {
		graceValidationParams := *validationParams
		graceValidationParams.BinomTestP0 = graceParams.BinomTestP0
		validationParams = &graceValidationParams
		k.LogInfo("using grace BinomTestP0", types.Settle, "epoch", epochIndex)
	}

	return &bitcoinRewardInputs{
		Participants:       allParticipants,
		EpochGroupData:     data,
		Params:             params,
		ValidationParams:   validationParams,
		SettleParameters:   settleParameters,
		ParticipantMLNodes: participantMLNodes,
		RewardTransfers:    rewardTransfers,
		RewardPenalties:    rewardPenalties,
	}, true, nil
}

func CheckAndPunishForDowntimeForParticipants(participants []types.Participant, rewards map[string]uint64, p0 *types.Decimal, logger log.Logger) map[string]struct{} {
	failed := make(map[string]struct{})
	for _, participant := range participants {
		reward, passed := CheckAndPunishForDowntimeForParticipant(participant, rewards[participant.Address], p0, logger)
		rewards[participant.Address] = reward
		if !passed {
			failed[participant.Address] = struct{}{}
		}
	}
	return failed
}

func CheckAndPunishForDowntimeForParticipant(participant types.Participant, reward uint64, p0 *types.Decimal, logger log.Logger) (uint64, bool) {
	totalRequests := participant.CurrentEpochStats.InferenceCount + participant.CurrentEpochStats.MissedRequests
	missedRequests := participant.CurrentEpochStats.MissedRequests
	logger.Info("Checking downtime for participant", "participant", participant.Address, "totalRequests", totalRequests, "missedRequests", missedRequests, "reward", reward)
	finalReward, passed := CheckAndPunishForDowntime(totalRequests, missedRequests, reward, p0)
	logger.Info("Final reward after downtime check", "participant", participant.Address, "finalReward", finalReward)
	return finalReward, passed
}

func CheckAndPunishForDowntime(total, missed, reward uint64, p0 *types.Decimal) (uint64, bool) {
	if total == 0 {
		return reward, true
	}
	passed, err := calculations.MissedStatTest(int(missed), int(total), p0.ToDecimal())
	if err != nil {
		return reward, true
	}
	if !passed {
		return 0, false
	}
	return reward, true
}

// AggregateMLNodesFromModelSubgroups builds a map of participant addresses to their
// per-model MLNodes by collecting MLNode data from all model-specific subgroups.
// Model identity is preserved so callers can apply per-model coefficients.
func (k *Keeper) AggregateMLNodesFromModelSubgroups(ctx context.Context, epochIndex uint64, validationWeights []*types.ValidationWeight) map[string]map[string][]*types.MLNodeInfo {
	nodes, err := k.aggregateEpochModelNodes(ctx, epochIndex, validationWeights)
	if err != nil {
		for _, models := range nodes {
			clear(models)
		}
	}
	for _, weight := range validationWeights {
		if weight != nil {
			k.LogInfo("Settlement: Aggregated MLNodes for participant", types.Settle,
				"participant", weight.MemberAddress,
				"numModels", len(nodes[weight.MemberAddress]))
		}
	}
	return nodes
}

func (k Keeper) aggregateEpochModelNodes(ctx context.Context, epochIndex uint64, weights []*types.ValidationWeight) (map[string]map[string][]*types.MLNodeInfo, error) {
	nodes := make(map[string]map[string][]*types.MLNodeInfo, len(weights))
	for _, weight := range weights {
		if weight != nil {
			nodes[weight.MemberAddress] = make(map[string][]*types.MLNodeInfo)
		}
	}
	err := k.EpochGroupDataMap.Walk(ctx, collections.NewPrefixedPairRange[uint64, string](epochIndex),
		func(_ collections.Pair[uint64, string], subgroup types.EpochGroupData) (bool, error) {
			if subgroup.ModelId == "" {
				return false, nil
			}
			for _, member := range subgroup.ValidationWeights {
				if member == nil {
					continue
				}
				if models, found := nodes[member.MemberAddress]; found {
					if _, seen := models[subgroup.ModelId]; !seen {
						models[subgroup.ModelId] = member.MlNodes
					}
				}
			}
			return false, nil
		})
	return nodes, err
}

func (k *Keeper) SettleAccounts(ctx context.Context, currentEpochIndex uint64, previousEpochIndex uint64) (map[string]struct{}, error) {
	if currentEpochIndex == 0 {
		k.LogInfo("SettleAccounts Skipped For Epoch 0", types.Settle, "currentEpochIndex", currentEpochIndex, "skipping")
		return nil, nil
	}

	// Close funding even if settlement fails and the chain advances.
	closeErr := k.WorkOpenEpoch.Remove(ctx)
	if closeErr != nil {
		k.LogError("Failed to close work funding", types.Settle, "epoch", currentEpochIndex, "error", closeErr)
	}

	k.LogInfo("SettleAccounts", types.Settle, "currentEpochIndex", currentEpochIndex)
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	blockHeight := sdkCtx.BlockHeight()
	inputs, found, err := k.loadBitcoinRewardInputs(ctx, currentEpochIndex)
	if !found {
		k.LogError("Active participants not found", types.Settle, "currentEpochIndex", currentEpochIndex)
		return nil, nil
	}
	if err != nil {
		k.LogError("Error loading bitcoin reward inputs", types.Settle, "error", err)
		return nil, err
	}
	allParticipants := inputs.Participants

	k.LogInfo("Block height", types.Settle, "height", blockHeight)
	k.LogInfo("Got all participants", types.Settle, "participants", len(allParticipants))

	data := inputs.EpochGroupData
	k.LogInfo("Settling for block", types.Settle, "height", currentEpochIndex)
	seedSigMap := make(map[string]string)
	for _, seedSig := range data.MemberSeedSignatures {
		seedSigMap[seedSig.MemberAddress] = seedSig.Signature
	}

	// Check governance flag to determine which reward system to use
	params := inputs.Params
	var amounts []*SettleResult
	var rewardAmount int64
	var governanceRewardAmount int64
	settleParameters := inputs.SettleParameters
	k.LogInfo("Settle parameters", types.Settle, "parameters", settleParameters)

	// Use Bitcoin-style fixed reward system with its own parameters
	k.LogInfo("Using Bitcoin-style reward system", types.Settle)

	var bitcoinResult BitcoinResult
	amounts, bitcoinResult, err = GetBitcoinSettleAmountsWithTransfers(
		allParticipants,
		&data,
		params.BitcoinRewardParams,
		inputs.ValidationParams,
		settleParameters,
		inputs.ParticipantMLNodes,
		inputs.RewardTransfers,
		inputs.RewardPenalties,
		k.Logger(),
	)
	if err != nil {
		k.LogError("Error getting Bitcoin settle amounts", types.Settle, "error", err)
		return nil, err
	}
	if bitcoinResult.Amount < 0 {
		k.LogError("Bitcoin reward amount is negative", types.Settle, "amount", bitcoinResult.Amount)
		return nil, types.ErrNegativeRewardAmount
	}
	k.LogInfo("Bitcoin reward amount", types.Settle, "amount", bitcoinResult.Amount)
	rewardAmount = bitcoinResult.Amount
	governanceRewardAmount = bitcoinResult.GovernanceAmount
	governanceWorkCoins, err := totalForfeitedWorkCoins(allParticipants)
	if err != nil {
		return nil, err
	}

	// Commit payouts and balance resets together.
	cacheCtx, writeFn := sdkCtx.CacheContext()
	if closeErr == nil {
		if err := k.applyAdditionalWorkCoins(
			cacheCtx, currentEpochIndex, allParticipants, amounts,
			params.TokenomicsParams.GetWorkCoinsBurnRateBps(),
		); err != nil {
			k.LogError("Failed to distribute additional work coins", types.Settle, "epoch", currentEpochIndex, "error", err)
		}
	}

	err = k.MintRewardCoins(cacheCtx, rewardAmount, "reward_distribution")
	if err != nil {
		k.LogError("Error minting reward coins", types.Settle, "error", err)
		return nil, err
	}
	if err := k.AddTokenomicsData(cacheCtx, &types.TokenomicsData{TotalSubsidies: uint64(rewardAmount)}); err != nil {
		k.LogError("Error updating tokenomics data", types.Settle, "error", err)
		return nil, err
	}

	// In Bitcoin reward system, any undistributed rewards (e.g. downtime punishments or rounding)
	// are transferred to governance instead of being redistributed to other participants.
	if params.BitcoinRewardParams.UseBitcoinRewards && governanceRewardAmount > 0 {
		coins, err := types.GetCoins(governanceRewardAmount)
		if err != nil {
			return nil, err
		}
		memo := fmt.Sprintf("bitcoin_reward_to_governance:epoch=%d", currentEpochIndex)
		if err := k.BankKeeper.SendCoinsFromModuleToModule(cacheCtx, types.ModuleName, govtypes.ModuleName, coins, memo); err != nil {
			k.LogError("Error transferring undistributed bitcoin rewards to governance", types.Settle, "error", err, "amount", governanceRewardAmount)
			return nil, err
		}
		k.LogInfo("Transferred undistributed bitcoin rewards to governance", types.Settle, "amount", governanceRewardAmount)
	}

	// Work coins are user fees already held by the inference module. Invalid and inactive participants
	// cannot claim them, so transfer them separately from minted reward remainders.
	if governanceWorkCoins > 0 {
		coins, err := types.GetCoins(governanceWorkCoins)
		if err != nil {
			return nil, err
		}
		memo := fmt.Sprintf("forfeited_work_coins_to_governance:epoch=%d", currentEpochIndex)
		if err := k.BankKeeper.SendCoinsFromModuleToModule(cacheCtx, types.ModuleName, govtypes.ModuleName, coins, memo); err != nil {
			k.LogError("Error transferring forfeited work coins to governance", types.Settle, "error", err, "amount", governanceWorkCoins)
			return nil, err
		}
		k.LogInfo("Transferred forfeited work coins to governance", types.Settle, "amount", governanceWorkCoins)
	}

	k.LogInfo("Checking downtime for participants", types.Settle, "participants", len(allParticipants))

	for i, participant := range allParticipants {
		// amount should have the same order as participants
		amount := amounts[i]

		if participant.Status == types.ParticipantStatus_ACTIVE {
			participant.EpochsCompleted += 1
		}
		k.SafeLogSubAccountTransaction(cacheCtx, types.ModuleName, participant.Address, "balance", participant.CoinBalance, "settling")
		participant.CoinBalance = 0
		participant.CurrentEpochStats.EarnedCoins = 0
		k.LogInfo("Participant CoinBalance reset", types.Balances, "address", participant.Address)
		epochPerformance := types.EpochPerformanceSummary{
			EpochIndex:            currentEpochIndex,
			ParticipantId:         participant.Address,
			InferenceCount:        participant.CurrentEpochStats.InferenceCount,
			MissedRequests:        participant.CurrentEpochStats.MissedRequests,
			EarnedCoins:           amount.Settle.WorkCoins,
			RewardedCoins:         amount.Settle.RewardCoins,
			ValidatedInferences:   participant.CurrentEpochStats.ValidatedInferences,
			InvalidatedInferences: participant.CurrentEpochStats.InvalidatedInferences,
			Claimed:               false,
		}
		err = k.SetEpochPerformanceSummary(cacheCtx, epochPerformance)
		if err != nil {
			return nil, err
		}
		participant.CurrentEpochStats = types.NewCurrentEpochStats()
		err := k.SetParticipant(cacheCtx, participant)
		if err != nil {
			return nil, err
		}
	}

	for _, amount := range amounts {
		// TODO: Check if we have to store 0 or error settle amount as well, as it store seed signature, which we may use somewhere
		if amount.Error != nil {
			k.LogError("Error calculating settle amounts", types.Settle, "error", amount.Error, "participant", amount.Settle.Participant)
			continue
		}
		// checked add: a wrapping sum to 0 would skip a real payout
		paymentSum, paymentCarry := bits.Add64(amount.Settle.WorkCoins, amount.Settle.RewardCoins, 0)
		if paymentCarry == 0 && paymentSum == 0 {
			k.LogDebug("No payment needed for participant", types.Settle, "address", amount.Settle.Participant)
			continue
		}

		seedSignature, found := seedSigMap[amount.Settle.Participant]
		if found {
			amount.Settle.SeedSignature = seedSignature
		}

		amount.Settle.EpochIndex = currentEpochIndex
		k.LogInfo("Settle for participant", types.Settle, "rewardCoins", amount.Settle.RewardCoins, "workCoins", amount.Settle.WorkCoins, "address", amount.Settle.Participant)
		if err := k.SetSettleAmountWithGovernanceTransfer(cacheCtx, *amount.Settle); err != nil {
			k.LogError("Error writing settle amount", types.Settle, "error", err, "participant", amount.Settle.Participant)
			return nil, err
		}
	}

	// All current-epoch mutations succeeded — commit atomically.
	writeFn()

	// Old settle cleanup is independent of current-epoch settlement.
	// A failure here should not roll back current participants' rewards.
	if previousEpochIndex > 0 {
		k.LogInfo("Transferring old settle amounts", types.Settle, "previousEpochIndex", previousEpochIndex)
		if err := k.TransferOldSettleAmountsToGovernance(ctx, previousEpochIndex); err != nil {
			k.LogError("Error transferring old settle amounts to governance (non-fatal, will retry next epoch)",
				types.Settle, "error", err, "previousEpochIndex", previousEpochIndex)
			// Non-fatal: old settle cleanup is independent of current-epoch settlement.
			// The unclaimed amounts remain in the module account and can be transferred
			// on the next epoch's settlement pass.
		}
	}

	return bitcoinResult.FailedMissRate, nil
}

type DistributedCoinInfo struct {
	totalWork       int64
	totalRewardCoin int64
}

func (rc *DistributedCoinInfo) calculateDistribution(participantWorkDone int64) int64 {
	if participantWorkDone == 0 {
		return 0
	}
	if rc.totalWork == 0 {
		return 0
	}
	wd := decimal.NewFromInt(participantWorkDone)
	tw := decimal.NewFromInt(rc.totalWork)
	tr := decimal.NewFromInt(rc.totalRewardCoin)
	bonusCoins := wd.Div(tw).Mul(tr)
	return bonusCoins.IntPart()
}

type SettleResult struct {
	Settle                  *types.SettleAmount
	Error                   error
	ParticipantRewardWeight uint64
	ParticipantFullWeight   uint64
	TotalRewardWeight       uint64
}
