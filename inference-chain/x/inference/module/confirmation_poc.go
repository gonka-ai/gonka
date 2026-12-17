package inference

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	mathsdk "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/productscience/inference/x/inference/utils"
	"github.com/shopspring/decimal"
)

var pocDeviationCoeff = decimal.New(909, -3)

var loadChallengeSkipTargets = defaultLoadChallengeSkipTargets

func defaultLoadChallengeSkipTargets(k keeper.Keeper, ctx context.Context, epochIndex uint64) (map[string]struct{}, error) {
	return k.SameEpochChallengeTargets(ctx, epochIndex)
}

// handleConfirmationPoC manages confirmation PoC trigger decisions and phase transitions
func (am AppModule) handleConfirmationPoC(ctx context.Context, blockHeight int64) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)

	// Get current parameters
	params, err := am.keeper.GetParams(ctx)
	if err != nil {
		return fmt.Errorf("failed to get params: %w", err)
	}

	confirmationParams := params.ConfirmationPocParams
	if confirmationParams == nil {
		// Confirmation PoC not configured, skip
		return nil
	}

	// Check if expected confirmations is 0 (feature disabled)
	if confirmationParams.ExpectedConfirmationsPerEpoch == 0 {
		return nil
	}

	epochParams := params.EpochParams
	if epochParams == nil {
		return fmt.Errorf("epoch params not found")
	}

	// Get current epoch context
	currentEpoch, found := am.keeper.GetEffectiveEpoch(ctx)
	if !found || currentEpoch == nil {
		// No epoch yet, skip
		return nil
	}

	epochContext, err := types.NewEpochContextFromEffectiveEpoch(*currentEpoch, *epochParams, blockHeight)
	if err != nil {
		return fmt.Errorf("failed to create epoch context: %w", err)
	}

	// Handle phase transitions for active event
	err = am.handleConfirmationPoCPhaseTransitions(ctx, blockHeight, epochContext, epochParams)
	if err != nil {
		am.LogError("Error handling confirmation PoC phase transitions", types.PoC, "error", err)
		// Continue to check for new triggers
	}

	// Check if we should trigger a new confirmation PoC event
	err = am.checkConfirmationPoCTrigger(ctx, blockHeight, epochContext, epochParams, confirmationParams, sdkCtx)
	if err != nil {
		return fmt.Errorf("failed to check confirmation PoC trigger: %w", err)
	}

	return nil
}

// checkConfirmationPoCTrigger checks if a confirmation PoC event should be triggered
func (am AppModule) checkConfirmationPoCTrigger(
	ctx context.Context,
	blockHeight int64,
	epochContext *types.EpochContext,
	epochParams *types.EpochParams,
	confirmationParams *types.ConfirmationPoCParams,
	sdkCtx sdk.Context,
) error {
	// Don't trigger in early epochs (0, 1) - no confirmation PoC needed
	if epochContext.EpochIndex <= 1 {
		return nil
	}

	// Only trigger during inference phase
	currentPhase := epochContext.GetCurrentPhase(blockHeight)
	if currentPhase != types.InferencePhase {
		return nil
	}

	// Check if there's already an active event
	_, isActive, err := am.keeper.GetActiveConfirmationPoCEvent(ctx)
	if err != nil {
		return fmt.Errorf("failed to get active confirmation PoC event: %w", err)
	}
	if isActive {
		// Already have an active event, don't trigger another
		return nil
	}

	// Check for upgrades within upgrade protection window
	upgradeProtectionWindow := confirmationParams.UpgradeProtectionWindow
	if upgradeProtectionWindow <= 0 {
		upgradeProtectionWindow = 500 // Default to 500 blocks if not set
	}
	// Check if current epoch is a grace epoch with extended protection window
	if graceParams, ok := am.keeper.GetPunishmentGraceEpoch(ctx, epochContext.EpochIndex); ok && graceParams.UpgradeProtectionWindow > 0 {
		upgradeProtectionWindow = graceParams.UpgradeProtectionWindow
		am.LogDebug("using grace UpgradeProtectionWindow", types.PoC, "epoch", epochContext.EpochIndex, "window", upgradeProtectionWindow)
	}
	hasUpgrade, reason, err := am.keeper.HasUpgradeInWindow(ctx, blockHeight, upgradeProtectionWindow)
	if err != nil {
		return fmt.Errorf("failed to check upgrade window: %w", err)
	}
	if hasUpgrade {
		am.LogDebug("Skipping confirmation PoC trigger due to upgrade protection", types.PoC,
			"blockHeight", blockHeight,
			"upgradeProtectionWindow", upgradeProtectionWindow,
			"reason", reason)
		return nil
	}

	// Calculate valid trigger window
	// [SetNewValidators(), NextPoCStart - InferenceValidationCutoff - ConfirmationWindowDuration]
	setNewValidatorsHeight := epochContext.SetNewValidators()
	nextEpochContext := epochContext.NextEpochContext()
	nextPoCStart := nextEpochContext.PocStartBlockHeight

	// Total duration includes all phases (same as regular PoC structure)
	confirmationWindowDuration := epochParams.PocStageDuration +
		epochParams.PocExchangeDuration +
		epochParams.PocValidationDelay +
		epochParams.PocValidationDuration +
		epochParams.SetNewValidatorsDelay +
		epochParams.ConfirmationPocSafetyWindow
	triggerWindowEnd := nextPoCStart - epochParams.InferenceValidationCutoff - confirmationWindowDuration

	if blockHeight < setNewValidatorsHeight || blockHeight > triggerWindowEnd {
		// Outside valid trigger window
		return nil
	}

	triggerWindowLength := triggerWindowEnd - setNewValidatorsHeight + 1
	if triggerWindowLength <= 0 {
		// Invalid window
		return nil
	}

	// Calculate trigger probability using deterministicFloat pattern
	expectedConfirmations := decimal.NewFromInt(int64(confirmationParams.ExpectedConfirmationsPerEpoch))
	windowBlocks := decimal.NewFromInt(triggerWindowLength)
	triggerProbability := expectedConfirmations.Div(windowBlocks)

	// FinalizeBlock supplies the current block's hash. Its proposer can influence this draw.
	blockHash := sdkCtx.HeaderInfo().Hash
	if len(blockHash) < 8 {
		return fmt.Errorf("block hash too short: %d bytes", len(blockHash))
	}

	blockHashSeed := int64(binary.BigEndian.Uint64(blockHash[:8]))
	randFloat := calculations.DeterministicFloat(blockHashSeed, fmt.Sprintf("confirmation_poc_trigger_%d", blockHeight))

	shouldTrigger := randFloat.LessThan(triggerProbability)

	if !shouldTrigger {
		return nil
	}

	// Trigger a new confirmation PoC event
	am.LogInfo("Triggering confirmation PoC event", types.PoC,
		"blockHeight", blockHeight,
		"epochIndex", epochContext.EpochIndex,
		"triggerProbability", triggerProbability.String(),
		"randomValue", randFloat.String())

	// Get next event sequence number for this epoch
	existingEvents, err := am.keeper.GetAllConfirmationPoCEventsForEpoch(ctx, epochContext.EpochIndex)
	if err != nil {
		return fmt.Errorf("failed to get existing events: %w", err)
	}
	eventSequence := uint64(len(existingEvents))

	generationStartHeight := blockHeight + epochParams.ConfirmationPoCGraceBlocks()

	// Create event - only store anchor, calculate rest dynamically via helper methods
	event := types.ConfirmationPoCEvent{
		EpochIndex:            epochContext.EpochIndex,
		EventSequence:         eventSequence,
		TriggerHeight:         blockHeight,
		GenerationStartHeight: generationStartHeight,
		Phase:                 types.ConfirmationPoCPhase_CONFIRMATION_POC_GRACE_PERIOD,
		PocSeedBlockHash:      "", // Will be set when transitioning to GENERATION phase
	}
	epochRecipe, found, err := am.keeper.GetEpochPocRecipe(ctx, event.EpochIndex)
	if err != nil {
		return err
	}
	if !found {
		am.LogInfo("Skipping confirmation before the first frozen regular PoC", types.PoC, "epoch", event.EpochIndex)
		return nil
	}
	recipe, err := epochRecipe.ConfirmationRecipe(&event)
	if err != nil {
		return fmt.Errorf("failed to freeze confirmation PoC recipe: %w", err)
	}
	event.Recipe = recipe
	event.MaintenanceReservationIds, err = am.keeper.SnapshotMaintenanceForConfirmation(ctx, &event)
	if err != nil {
		return fmt.Errorf("failed to snapshot confirmation maintenance reservations: %w", err)
	}

	// Persist the event and its reservation holds together.
	cacheCtx, commit := sdkCtx.CacheContext()
	if err := am.keeper.TrackMaintenanceConfirmation(cacheCtx, &event); err != nil {
		return err
	}
	ctx = cacheCtx

	// Store the event
	err = am.keeper.SetConfirmationPoCEvent(ctx, event)
	if err != nil {
		return fmt.Errorf("failed to store confirmation PoC event: %w", err)
	}

	// Set as active event
	err = am.keeper.SetActiveConfirmationPoCEvent(ctx, event)
	if err != nil {
		return fmt.Errorf("failed to set active confirmation PoC event: %w", err)
	}

	commit()
	am.LogInfo("Created confirmation PoC event", types.PoC,
		"epochIndex", event.EpochIndex,
		"eventSequence", event.EventSequence,
		"triggerHeight", event.TriggerHeight,
		"generationStartHeight", event.GenerationStartHeight,
		"validationEndHeight", event.GetValidationEnd(epochParams),
		"scheme", recipe.Scheme.String(),
		"tracking", recipe.Tracking)

	return nil
}

// handleConfirmationPoCPhaseTransitions manages phase transitions for active confirmation PoC events
func (am AppModule) handleConfirmationPoCPhaseTransitions(
	ctx context.Context,
	blockHeight int64,
	epochContext *types.EpochContext,
	epochParams *types.EpochParams,
) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)

	if epochContext.EpochIndex <= 1 {
		return nil
	}

	activeEvent, isActive, err := am.keeper.GetActiveConfirmationPoCEvent(ctx)
	if err != nil {
		return fmt.Errorf("failed to get active confirmation PoC event: %w", err)
	}
	if !isActive || activeEvent == nil {
		// No active event
		return nil
	}

	// Commit phase, assessment and eligibility together, including when clearance
	// and evaluation happen on the same block.
	sdkCtx, commit := sdkCtx.CacheContext()
	ctx = sdkCtx
	event := *activeEvent
	updated := false
	transitionCount := 0
	var transitions []string

	// GRACE_PERIOD -> GENERATION transition
	if event.ShouldTransitionToGeneration(blockHeight) {
		// Capture block hash from (generation_start_height - 1)
		// At generation_start_height, HeaderInfo().Hash gives us the hash of the previous block
		prevBlockHash := sdkCtx.HeaderInfo().Hash
		event.PocSeedBlockHash = hex.EncodeToString(prevBlockHash)
		event.Phase = types.ConfirmationPoCPhase_CONFIRMATION_POC_GENERATION
		updated = true
		transitionCount++
		transitions = append(transitions, "GRACE_PERIOD->GENERATION")

		// Skip-list load failure leaves the sampled snapshot unfiltered and
		// continues the phase transition. Evaluation loads the skip set again.
		skipSet, err := loadChallengeSkipTargets(am.keeper, ctx, event.EpochIndex)
		if err != nil {
			am.LogError("Confirmation PoC: failed to load challenge skip set", types.PoC,
				"epochIndex", event.EpochIndex, "error", err)
			skipSet = nil
		}

		modelAssigner := NewModelAssigner(am.keeper, am.keeper)
		preservedSnapshot, err := modelAssigner.SamplePreservedForEpisode(ctx, types.Epoch{Index: event.EpochIndex}, event.TriggerHeight)
		if err != nil {
			am.LogError("Confirmation PoC: failed to sample preserved nodes", types.PoC,
				"triggerHeight", event.TriggerHeight, "error", err)
		} else {
			preservedSnapshot = stripChallengeSkipFromPreserved(preservedSnapshot, skipSet)
			if err := am.captureGenerationStartTimestamp(ctx, sdkCtx.BlockTime().Unix(), event.TriggerHeight, preservedSnapshot); err != nil {
				am.LogError("Confirmation PoC: failed to store generation start snapshots", types.PoC,
					"triggerHeight", event.TriggerHeight, "error", err)
			}
		}

		am.LogInfo("Confirmation PoC: GRACE_PERIOD -> GENERATION", types.PoC,
			"epochIndex", event.EpochIndex,
			"eventSequence", event.EventSequence,
			"blockHeight", blockHeight,
			"generationStartHeight", event.GenerationStartHeight,
			"pocSeedBlockHash", event.PocSeedBlockHash[:16]+"...")
	}

	// GENERATION -> VALIDATION transition
	if event.ShouldTransitionToValidation(blockHeight, epochParams) {
		am.captureConfirmationValidationSnapshot(ctx, blockHeight, event.TriggerHeight)

		event.Phase = types.ConfirmationPoCPhase_CONFIRMATION_POC_VALIDATION
		updated = true
		transitionCount++
		transitions = append(transitions, "GENERATION->VALIDATION")

		am.LogInfo("Confirmation PoC: GENERATION -> VALIDATION", types.PoC,
			"epochIndex", event.EpochIndex,
			"eventSequence", event.EventSequence,
			"blockHeight", blockHeight,
			"validationStartHeight", event.GetValidationStart(epochParams))
	}

	// Retry a failed assessment during the event's retention period. Submission
	// handlers continue to enforce the original phase heights.
	clearance := event.GetValidationEnd(epochParams) + 1 + epochParams.SetNewValidatorsDelay
	if event.ShouldTransitionToCompleted(blockHeight, epochParams) {
		if err := am.updateConfirmationWeights(ctx, &event); err != nil {
			if blockHeight < clearance {
				return fmt.Errorf("confirmation %d evaluation pending: %w", event.TriggerHeight, err)
			}
			// All failed evaluations rolled back. Nobody received a penalty or
			// exemption, and no previously spent exemption can be restored.
			am.LogError("Voiding confirmation after its evaluation retries expired", types.PoC,
				"triggerHeight", event.TriggerHeight, "error", err)
			event.EvaluationVoided = true
			// A damaged allowance row must not occupy the global draw slot.
			// The terminal void is authoritative; any uncommitted pending
			// releases can be reconciled on the next use of those accounts.
			cleanupCtx, finishCleanup := sdkCtx.CacheContext()
			if err := am.keeper.SettleMaintenanceConfirmation(cleanupCtx, &event, nil, nil); err != nil {
				am.LogError("Deferring booking cleanup for voided confirmation", types.Maintenance,
					"triggerHeight", event.TriggerHeight, "error", err)
			} else {
				finishCleanup()
			}
		}
		event.Phase = types.ConfirmationPoCPhase_CONFIRMATION_POC_COMPLETED
		updated = true
		transitionCount++
		transitions = append(transitions, "VALIDATION->COMPLETED")
		if err := am.decideCurrentChallengeSegments(ctx, event.EpochIndex, event.GetExchangeEnd(epochParams)+1, event.TriggerHeight, true); err != nil {
			am.LogError("Confirmation PoC: Failed to decide challenge segments", types.PoC,
				"epochIndex", event.EpochIndex, "eventSequence", event.EventSequence, "error", err)
		}
		am.LogInfo("Confirmation PoC: VALIDATION -> COMPLETED", types.PoC,
			"epochIndex", event.EpochIndex, "eventSequence", event.EventSequence,
			"blockHeight", blockHeight, "validationEndHeight", event.GetValidationEnd(epochParams))
	}

	// Warn if multiple transitions occurred (catch-up scenario)
	if transitionCount > 1 {
		am.LogWarn("Confirmation PoC: Multiple phase transitions in single block (catch-up)", types.PoC,
			"epochIndex", event.EpochIndex,
			"eventSequence", event.EventSequence,
			"blockHeight", blockHeight,
			"transitionCount", transitionCount,
			"transitions", transitions)
	}

	if updated {
		if err := am.keeper.SetConfirmationPoCEvent(ctx, event); err != nil {
			return fmt.Errorf("failed to update confirmation PoC event: %w", err)
		}
	}
	if event.Phase == types.ConfirmationPoCPhase_CONFIRMATION_POC_COMPLETED && blockHeight >= clearance {
		if err := am.keeper.DeletePoCValidationSnapshot(ctx, event.TriggerHeight); err != nil {
			return fmt.Errorf("failed to clear confirmation validation snapshot: %w", err)
		}
		if err := am.keeper.ClearActiveConfirmationPoCEvent(ctx); err != nil {
			return fmt.Errorf("failed to clear active confirmation PoC event: %w", err)
		}
		am.LogInfo("Confirmation PoC: Cleared active event", types.PoC,
			"epochIndex", event.EpochIndex, "eventSequence", event.EventSequence, "blockHeight", blockHeight)
	} else if updated {
		if err := am.keeper.SetActiveConfirmationPoCEvent(ctx, event); err != nil {
			return fmt.Errorf("failed to update active confirmation PoC event: %w", err)
		}
	}
	commit()

	return nil
}

// updateConfirmationWeights calculates confirmation weights from PoC batches/validations
// and updates EpochGroupData.ValidationWeights with minimum values
func (am AppModule) updateConfirmationWeights(ctx context.Context, event *types.ConfirmationPoCEvent) error {
	am.LogInfo("updateConfirmationWeights: Updating confirmation weights", types.PoC,
		"epochIndex", event.EpochIndex,
		"eventSequence", event.EventSequence,
		"triggerHeight", event.TriggerHeight)

	// Keep ordinary assessment and maintenance accounting atomic. An error is
	// retryable without replaying sanctions from a partial attempt.
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	if event.GetRecipe().GetTracking() {
		if err := am.keeper.SettleMaintenanceConfirmation(cacheCtx, event, nil, nil); err != nil {
			return err
		}
		commit()
		return nil
	}
	epochGroupData, found, err := am.keeper.GetEpochGroupDataWithError(cacheCtx, event.EpochIndex, "")
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("epoch group data not found for epoch %d", event.EpochIndex)
	}

	if err := am.evaluateConfirmation(cacheCtx, event, &epochGroupData); err != nil {
		return err
	}
	commit()
	return nil
}

// evaluateConfirmation lowers each participant's ConfirmationWeight to
// min(current, preserved(event) + measured(event)) and records the event-local
// slashing ratio.
func (am AppModule) evaluateConfirmation(
	ctx context.Context,
	event *types.ConfirmationPoCEvent,
	epochGroupData *types.EpochGroupData,
) error {
	scales := epochGroupData.GetConfirmationWeightScales()
	if len(scales) == 0 {
		am.LogWarn("evaluateConfirmation: no confirmation weight scales, skipping event", types.PoC,
			"epochIndex", event.EpochIndex,
			"triggerHeight", event.TriggerHeight)
		return am.keeper.SettleMaintenanceConfirmation(ctx, event, nil, nil)
	}
	snapshot, found, err := am.keeper.GetPoCValidationSnapshot(ctx, event.TriggerHeight)
	if err != nil {
		return fmt.Errorf("evaluateConfirmation: failed to read validation snapshot: %w", err)
	}
	if !found {
		am.LogWarn("evaluateConfirmation: validation snapshot missing, skipping event", types.PoC,
			"epochIndex", event.EpochIndex,
			"triggerHeight", event.TriggerHeight)
		return am.keeper.SettleMaintenanceConfirmation(ctx, event, nil, nil)
	}
	presentScales := confirmationScalesInSnapshot(scales, snapshot.ModelVotingPowers)
	if len(presentScales) == 0 {
		am.LogWarn("evaluateConfirmation: validation snapshot has no confirmation models, skipping event", types.PoC,
			"epochIndex", event.EpochIndex,
			"triggerHeight", event.TriggerHeight)
		return am.keeper.SettleMaintenanceConfirmation(ctx, event, nil, nil)
	}

	skip, err := loadChallengeSkipTargets(am.keeper, ctx, event.EpochIndex)
	if err != nil {
		return fmt.Errorf("failed to load confirmation challenge exclusions: %w", err)
	}

	participants, found := am.keeper.GetActiveParticipants(ctx, event.EpochIndex)
	if !found {
		return fmt.Errorf("evaluateConfirmation: active participants not found for epoch %d", event.EpochIndex)
	}
	activeParticipants := participants.Participants

	params, err := am.keeper.GetParams(ctx)
	if err != nil {
		return err
	}
	confirmationParticipants, err := am.updateConfirmationWeightsV2(ctx, event, snapshot, params)
	if err != nil {
		return err
	}
	eligibleMeasurements := restrictToEpochModels(confirmationParticipants, activeParticipants)
	measured := weightByParticipant(eligibleMeasurements, presentScales)

	preservedSnapshot, snapshotFound, err := am.keeper.GetPreservedNodesSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("failed to read preserved confirmation snapshot: %w", err)
	}
	hasAssignments := snapshotFound && preservedSnapshot.EpisodeAnchorHeight == event.TriggerHeight
	totalExpected := weightByParticipant(activeParticipants, presentScales)
	var preserved map[string]int64
	expectedGeneration, measuredGeneration := totalExpected, measured
	if hasAssignments && len(preservedSnapshot.ModelPreservedNodes) > 0 {
		preserved, expectedGeneration = confirmationWeightsByAssignment(activeParticipants, &preservedSnapshot, presentScales)
		_, measuredGeneration = confirmationWeightsByAssignment(eligibleMeasurements, &preservedSnapshot, presentScales)
	}

	// Honor pre-trigger maintenance that covered this event, even if the
	// window completed before evaluation. A window on the evaluation block
	// alone, or one booked after the trigger became knowable, is not exempt.
	skipAddrs, err := am.keeper.MaintenanceAddressesForConfirmation(ctx, event)
	if err != nil {
		return fmt.Errorf("evaluateConfirmation: failed to read maintenance snapshot: %w", err)
	}
	excused := make(map[string]struct{})
	for _, vw := range epochGroupData.ValidationWeights {
		addr := vw.MemberAddress
		_, maintenance := skipAddrs[addr]
		_, challenge := skip[addr]
		// Use the same rounded weights as the assessment that maintenance skipped.
		if maintenance && !challenge && totalExpected[addr] > preserved[addr] {
			excused[addr] = struct{}{}
		}
	}
	for addr := range skip {
		skipAddrs[addr] = struct{}{}
	}

	updated, ratios := foldEventReadings(epochGroupData, measured, preserved, totalExpected, skipAddrs)
	if updated {
		am.LogInfo("evaluateConfirmation: confirmation weights lowered", types.PoC,
			"epochIndex", event.EpochIndex,
			"triggerHeight", event.TriggerHeight)
	}

	measuredPass := make(map[string]struct{})
	for _, vw := range epochGroupData.ValidationWeights {
		addr := vw.MemberAddress
		ratio, ok := ratios[addr]
		if !ok {
			continue
		}
		accAddr, err := sdk.AccAddressFromBech32(addr)
		if err != nil {
			return err
		}
		participant, err := am.keeper.Participants.Get(ctx, accAddr)
		if errors.Is(err, collections.ErrNotFound) {
			am.LogWarn("evaluateConfirmation: participant not found for slashing record", types.PoC,
				"address", addr)
			continue
		}
		if err != nil {
			return err
		}
		if participant.CurrentEpochStats == nil {
			participant.CurrentEpochStats = types.NewCurrentEpochStats()
		}
		participant.CurrentEpochStats.ConfirmationPoCRatio = ratio
		if err := am.keeper.SetParticipant(ctx, participant); err != nil {
			return fmt.Errorf("failed to record confirmation for %s: %w", addr, err)
		}
		if hasAssignments && event.Recipe != nil && qualifiesForMaintenanceRecovery(measuredGeneration[addr], expectedGeneration[addr], params.ConfirmationPocParams) {
			measuredPass[addr] = struct{}{}
		}
	}

	if updated {
		key := collections.Join(epochGroupData.EpochIndex, epochGroupData.ModelId)
		if err := am.keeper.EpochGroupDataMap.Set(ctx, key, *epochGroupData); err != nil {
			return err
		}
		am.LogInfo("evaluateConfirmation: saved updated EpochGroupData", types.PoC,
			"epochIndex", event.EpochIndex)
	}

	return am.keeper.SettleMaintenanceConfirmation(ctx, event, excused, measuredPass)
}

// Preserved nodes had no generation duty. Only measured weight counts toward
// the alpha threshold applied to the share actually assigned to generation.
func qualifiesForMaintenanceRecovery(measured, expected int64, params *types.ConfirmationPoCParams) bool {
	if measured <= 0 || expected <= 0 {
		return false
	}
	ratio := computeRatio(measured, expected)
	alpha := params.GetAlphaThreshold()
	if alpha == nil || alpha.ToDecimal().IsZero() {
		// With no penalty threshold configured, require the full normalized
		// measurement. The normal status fallback also passes empty readings.
		return ratio.ToDecimal().Equal(decimal.NewFromInt(1))
	}
	if alpha.ToDecimal().IsNegative() {
		return false
	}
	stats := types.CurrentEpochStats{ConfirmationPoCRatio: ratio}
	return calculations.ConfirmationPoCStatus(&stats, params) == calculations.Pass
}

// foldEventReadings applies this event's reading (preserved + measured) to every
// ValidationWeight via min-take and returns the per-participant slashing ratio.
// Participants in skipAddrs (e.g. active maintenance) are left untouched: no
// ConfirmationWeight change and no ratio entry.
// Pure: no keeper reads, no logging. Caller persists the result.
func foldEventReadings(
	epochGroupData *types.EpochGroupData,
	measured, preserved, totalExpected map[string]int64,
	skipAddrs map[string]struct{},
) (updated bool, ratios map[string]*types.Decimal) {
	ratios = make(map[string]*types.Decimal, len(epochGroupData.ValidationWeights))
	for i, vw := range epochGroupData.ValidationWeights {
		addr := vw.MemberAddress
		if _, skip := skipAddrs[addr]; skip {
			continue
		}
		reading := preserved[addr] + measured[addr]
		if totalExpected[addr] == 0 {
			continue
		}
		if reading < vw.ConfirmationWeight {
			epochGroupData.ValidationWeights[i].ConfirmationWeight = reading
			updated = true
		}

		ratios[addr] = computeRatio(reading, totalExpected[addr])
	}
	return updated, ratios
}

func computeRatio(reading, totalExpected int64) *types.Decimal {
	if totalExpected == 0 {
		return types.DecimalFromDecimal(decimal.NewFromInt(1))
	}
	ratio := decimal.NewFromInt(reading).Div(decimal.NewFromInt(totalExpected))
	return types.DecimalFromDecimal(decimal.Min(ratio.Div(pocDeviationCoeff), decimal.NewFromInt(1)))
}

// updateConfirmationWeightsV2 calculates confirmation weights using off-chain store commits
func (am AppModule) updateConfirmationWeightsV2(
	ctx context.Context,
	event *types.ConfirmationPoCEvent,
	snapshot types.PoCValidationSnapshot,
	params types.Params,
) ([]*types.ActiveParticipant, error) {
	// Get off-chain store commits using trigger_height as key
	storeCommits, err := am.keeper.GetAllPoCV2StoreCommitsForStage(ctx, event.TriggerHeight)
	if err != nil {
		return nil, fmt.Errorf("failed to get confirmation store commits: %w", err)
	}

	validationsV2, err := am.keeper.GetPoCValidationsV2ByStage(ctx, event.TriggerHeight)
	if err != nil {
		return nil, fmt.Errorf("failed to get confirmation validations: %w", err)
	}

	// Collect participants and seeds. This path has no allowlist check.
	// Distributions are loaded only for keys that have both, because a missing
	// participant or seed already produces no confirmation weight.
	participants := make(map[string]types.Participant)
	seeds := make(map[string]types.RandomSeed)
	admittedKeys := make([]types.PoCParticipantModelKey, 0, len(storeCommits))

	for _, key := range sortedStoreCommitKeys(storeCommits) {
		participantAddress := key.ParticipantAddress
		addr, err := sdk.AccAddressFromBech32(participantAddress)
		if err != nil {
			return nil, err
		}
		participant, err := am.keeper.Participants.Get(ctx, addr)
		if errors.Is(err, collections.ErrNotFound) {
			am.LogWarn("updateConfirmationWeightsV2: Participant not found", types.PoC,
				"address", participantAddress,
				"modelId", key.ModelID)
			continue
		}
		if err != nil {
			return nil, err
		}
		participants[participantAddress] = participant
		seed, err := am.keeper.RandomSeeds.Get(ctx, collections.Join(event.EpochIndex, addr))
		if errors.Is(err, collections.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		seeds[participantAddress] = seed
		admittedKeys = append(admittedKeys, key)
	}

	weightDistributions, err := am.distributionsForAdmittedKeys(ctx, event.TriggerHeight, admittedKeys)
	if err != nil {
		return nil, fmt.Errorf("failed to get confirmation weight distributions: %w", err)
	}

	guardianEnabled := am.keeper.GetGenesisGuardianEnabled(ctx)
	guardianAddrs := am.keeper.GetGenesisGuardianAddresses(ctx)
	guardianSet := make(map[string]bool, len(guardianAddrs))
	for _, addr := range guardianAddrs {
		accAddr, err := utils.OperatorAddressToAccAddress(addr)
		if err != nil {
			am.LogWarn("calculateConfirmationPoCWeight: Failed to convert guardian address", types.PoC,
				"operatorAddress", addr, "error", err)
			continue
		}
		guardianSet[accAddr] = true
	}

	guardianAccAddrs := make([]string, 0, len(guardianSet))
	for addr := range guardianSet {
		guardianAccAddrs = append(guardianAccAddrs, addr)
	}
	am.LogInfo("calculateConfirmationPoCWeight: Resolved guardian addresses", types.PoC,
		"guardianEnabled", guardianEnabled,
		"guardianAccAddrs", guardianAccAddrs)

	if params.PocParams == nil || params.EpochParams == nil {
		return nil, fmt.Errorf("missing confirmation measurement parameters")
	}

	var appHash string
	var validationSlots int
	timeNormalizationFactor := mathsdk.LegacyOneDec()

	if params.PocParams.ValidationSlots > 0 {
		appHash = snapshot.AppHash
		validationSlots = int(params.PocParams.ValidationSlots)
	}
	if params.PocParams.PocNormalizationEnabled {
		timeNormalizationFactor = CalculateTimeNormalizationFactor(
			snapshot.GenerationStartTimestamp,
			snapshot.ExchangeEndTimestamp,
			params.EpochParams.PocStageDuration,
			params.EpochParams.PocExchangeDuration,
		)
	}
	am.LogInfo("updateConfirmationWeightsV2: Using validation snapshot", types.PoC,
		"appHash", appHash,
		"validationSlots", validationSlots,
		"generationStartTimestamp", snapshot.GenerationStartTimestamp,
		"exchangeEndTimestamp", snapshot.ExchangeEndTimestamp,
		"timeNormalizationFactor", timeNormalizationFactor.String(),
		"pocNormalizationEnabled", params.PocParams.PocNormalizationEnabled,
	)

	// Load per-model voting powers from snapshot
	modelVotingPowers := make(map[string]map[string]int64)
	for _, mvw := range snapshot.ModelVotingPowers {
		modelVotingPowers[mvw.ModelId] = types.VotingPowerSliceToMap(mvw.VotingPowers)
	}
	totalNetworkWeight := snapshot.TotalNetworkWeight

	calculator := NewPoCWeightCalculator(
		modelVotingPowers,
		totalNetworkWeight,
		storeCommits,
		weightDistributions,
		validationsV2,
		params.PocParams,
		participants,
		seeds,
		event.TriggerHeight,
		am,
		timeNormalizationFactor,
		guardianEnabled,
		guardianSet,
		appHash,
		validationSlots,
	)

	// Calculate confirmation weights
	return calculator.Calculate(), nil
}

func confirmationScalesInSnapshot(
	scales []*types.ConfirmationWeightScale,
	modelVotingPowers []*types.ModelVotingPowers,
) []*types.ConfirmationWeightScale {
	present := make(map[string]bool, len(modelVotingPowers))
	for _, mvw := range modelVotingPowers {
		if mvw != nil {
			present[mvw.ModelId] = true
		}
	}
	filtered := make([]*types.ConfirmationWeightScale, 0, len(scales))
	for _, scale := range scales {
		if scale != nil && present[scale.ModelId] {
			filtered = append(filtered, scale)
		}
	}
	return filtered
}

func weightByParticipant(
	participants []*types.ActiveParticipant,
	scales []*types.ConfirmationWeightScale,
) map[string]int64 {
	weights := make(map[string]int64, len(participants))
	coefficients := types.ConfirmationWeightCoefficients(scales)
	for _, p := range participants {
		if p != nil {
			weights[p.Index] = types.ConfirmationWeightOfParticipantWithCoefficients(p, coefficients)
		}
	}
	return weights
}

// Split nodes before applying model coefficients. Subtracting rounded weights
// can turn a fraction from a preserved node into a unit of measured work.
func confirmationWeightsByAssignment(
	participants []*types.ActiveParticipant,
	preservedSnapshot *types.PreservedNodesSnapshot,
	scales []*types.ConfirmationWeightScale,
) (preserved, generation map[string]int64) {
	preserved = make(map[string]int64, len(participants))
	generation = make(map[string]int64, len(participants))
	nodesByModel := make(map[string]map[string]map[string]struct{})
	coefficients := types.ConfirmationWeightCoefficients(scales)
	for _, p := range participants {
		if p == nil {
			continue
		}
		preservedNodes := make(map[string][]*types.MLNodeInfo)
		generationNodes := make(map[string][]*types.MLNodeInfo)
		for i, nodeArray := range p.MlNodes {
			if nodeArray == nil {
				continue
			}
			if i >= len(p.Models) || p.Models[i] == "" {
				continue
			}
			modelId := p.Models[i]
			preservedNodeSet, ok := nodesByModel[modelId]
			if !ok {
				preservedNodeSet = keeper.PreservedNodeSetByModel(preservedSnapshot, modelId)
				nodesByModel[modelId] = preservedNodeSet
			}
			for _, mlNode := range nodeArray.MlNodes {
				if mlNode == nil {
					continue
				}
				if keeper.IsPreservedNode(preservedNodeSet, p.Index, mlNode.NodeId) {
					preservedNodes[modelId] = append(preservedNodes[modelId], mlNode)
				} else {
					generationNodes[modelId] = append(generationNodes[modelId], mlNode)
				}
			}
		}
		preserved[p.Index] = types.ConfirmationWeightOfModelNodesWithCoefficients(preservedNodes, coefficients)
		generation[p.Index] = types.ConfirmationWeightOfModelNodesWithCoefficients(generationNodes, coefficients)
	}
	return preserved, generation
}

func restrictToEpochModels(
	measured []*types.ActiveParticipant,
	epochParticipants []*types.ActiveParticipant,
) []*types.ActiveParticipant {
	epochModels := make(map[string]map[string]bool, len(epochParticipants))
	for _, p := range epochParticipants {
		if p == nil {
			continue
		}
		models := make(map[string]bool, len(p.Models))
		for _, modelID := range p.Models {
			if modelID != "" {
				models[modelID] = true
			}
		}
		epochModels[p.Index] = models
	}
	out := make([]*types.ActiveParticipant, 0, len(measured))
	for _, p := range measured {
		if p == nil {
			continue
		}
		allowed := epochModels[p.Index]
		filtered := &types.ActiveParticipant{Index: p.Index}
		for i, modelID := range p.Models {
			if !allowed[modelID] || i >= len(p.MlNodes) {
				continue
			}
			filtered.Models = append(filtered.Models, modelID)
			filtered.MlNodes = append(filtered.MlNodes, p.MlNodes[i])
		}
		out = append(out, filtered)
	}
	return out
}
