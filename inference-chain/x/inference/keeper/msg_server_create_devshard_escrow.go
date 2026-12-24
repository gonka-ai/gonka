package keeper

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/devshardfees"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/types"
)

func (k msgServer) CreateDevshardEscrow(goCtx context.Context, msg *types.MsgCreateDevshardEscrow) (*types.MsgCreateDevshardEscrowResponse, error) {
	if err := k.CheckPermission(goCtx, msg, EscrowAllowListPermission); err != nil {
		return nil, err
	}

	if msg.ModelId == "" {
		return nil, fmt.Errorf("model_id is required")
	}

	ctx := sdk.UnwrapSDKContext(goCtx)

	ep := k.GetDevshardEscrowParams(goCtx)

	if msg.Amount < ep.MinAmount || msg.Amount > ep.MaxAmount {
		return nil, fmt.Errorf("escrow amount %d out of range [%d, %d]", msg.Amount, ep.MinAmount, ep.MaxAmount)
	}
	createFee, feePerNonce := devshardfees.Resolve(ep.CreateDevshardFee, ep.FeePerNonce)
	if msg.Amount < createFee {
		return nil, fmt.Errorf("escrow amount %d is below create fee %d", msg.Amount, createFee)
	}

	epochIndex, ok := k.GetEffectiveEpochIndex(goCtx)
	if !ok {
		return nil, fmt.Errorf("failed to get effective epoch index")
	}

	epochCount := k.GetDevshardEscrowEpochCount(goCtx, epochIndex)
	if epochCount >= uint64(ep.MaxEscrowsPerEpoch) {
		return nil, fmt.Errorf("epoch %d already has %d escrows (max %d)", epochIndex, epochCount, ep.MaxEscrowsPerEpoch)
	}

	epochGroup, err := k.GetEpochGroup(goCtx, epochIndex, msg.ModelId)
	if err != nil {
		return nil, fmt.Errorf("failed to get epoch group for model %q: %w", msg.ModelId, err)
	}
	if epochGroup.GroupData == nil || len(epochGroup.GroupData.ValidationWeights) == 0 {
		return nil, fmt.Errorf("no validation weights in epoch group for model %q", msg.ModelId)
	}

	challenged := k.challengedAddresses(goCtx)
	weights := make(map[string]int64)
	for _, vw := range epochGroup.GroupData.ValidationWeights {
		if isChallengedAddress(challenged, vw.MemberAddress) {
			continue
		}
		weights[vw.MemberAddress] = vw.Weight
	}
	sortedEntries, totalWeight := calculations.PrepareSortedEntries(weights)
	if totalWeight <= 0 {
		return nil, fmt.Errorf("total weight is zero")
	}

	// The current block hash includes the create transaction, so a creator cannot
	// predict its committee from the previously committed app hash. A proposer
	// can still bias the block hash; this does not provide proposer-proof randomness.
	seed := ctx.HeaderInfo().Hash
	if len(seed) == 0 && ctx.ExecMode() == sdk.ExecModeFinalize {
		return nil, fmt.Errorf("block hash unavailable for devshard slot draw")
	}
	// CheckTx and simulation may have no block hash; their state is discarded.
	seedHex := hex.EncodeToString(seed)

	// We need the escrow ID for slot sampling, but we don't have it yet.
	// Reserve the next counter value first.
	counter, err := k.DevshardEscrowCounter.Get(goCtx)
	if err != nil {
		counter = 0
	}
	if counter == math.MaxUint64 {
		return nil, fmt.Errorf("devshard escrow counter overflow")
	}
	nextID := counter + 1

	slots := calculations.GetSlotsFromSorted(
		seedHex,
		fmt.Sprintf("devshard_escrow:%d", nextID),
		msg.ModelId,
		sortedEntries,
		totalWeight,
		int(ep.GroupSize),
	)

	creatorAddr, err := sdk.AccAddressFromBech32(msg.Creator)
	if err != nil {
		return nil, fmt.Errorf("invalid creator address: %w", err)
	}

	coins, err := types.GetCoins(int64(msg.Amount))
	if err != nil {
		return nil, fmt.Errorf("invalid amount: %w", err)
	}
	err = k.BankKeeper.SendCoinsFromAccountToModule(goCtx, creatorAddr, types.ModuleName, coins, "devshard_escrow_lock")
	if err != nil {
		return nil, fmt.Errorf("failed to lock funds: %w", err)
	}

	escrow := &types.DevshardEscrow{
		Creator:                   msg.Creator,
		Amount:                    msg.Amount,
		Slots:                     slots,
		EpochIndex:                epochIndex,
		AppHash:                   seedHex,
		Settled:                   false,
		TokenPrice:                ep.TokenPrice,
		ModelId:                   msg.ModelId,
		CreateDevshardFee:         createFee,
		FeePerNonce:               feePerNonce,
		InferenceSealGraceNonces:  types.DevshardInferenceSealGraceNoncesForCreate(ep, uint32(len(slots))),
		InferenceSealGraceSeconds: types.DevshardInferenceSealGraceSecondsForCreate(ep),
		AutoSealEveryNNonces:      types.DevshardAutoSealEveryNNoncesForCreate(ep),
		ValidationRate:            types.DevshardValidationRateForCreate(ep),
		RefusalTimeout:            types.DevshardRefusalTimeoutForCreate(ep),
		ExecutionTimeout:          types.DevshardExecutionTimeoutForCreate(ep),
		HeightsyncTimeoutClock:    types.DevshardHeightsyncTimeoutClockForCreate(ep),
		MainnetAnchorHeight:       ctx.BlockHeight(),
		MainnetAnchorHash:         append([]byte(nil), seed...),
		ChatFrameJoin:             types.DevshardChatFrameJoinForCreate(ep),
		ChatFrameSignEvery:        types.DevshardChatFrameSignEveryForCreate(ep),
	}

	id, err := k.storeDevshardEscrow(goCtx, escrow, nextID, epochCount)
	if err != nil {
		return nil, fmt.Errorf("failed to create escrow: %w", err)
	}

	ctx.EventManager().EmitEvent(sdk.NewEvent(
		"devshard_escrow_created",
		sdk.NewAttribute("escrow_id", fmt.Sprint(id)),
		sdk.NewAttribute("creator", msg.Creator),
		sdk.NewAttribute("amount", fmt.Sprint(msg.Amount)),
		sdk.NewAttribute("epoch_index", fmt.Sprint(epochIndex)),
		sdk.NewAttribute("model_id", msg.ModelId),
	))

	return &types.MsgCreateDevshardEscrowResponse{EscrowId: id}, nil
}
