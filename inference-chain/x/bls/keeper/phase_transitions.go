package keeper

import (
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	blst "github.com/supranational/blst/bindings/go"

	"github.com/productscience/inference/x/bls/types"
)

// dkgQuorumSlots returns the stored governance slot-quorum function.
// An unset fraction is an error. The v0.2.17 upgrade writes 1/2 unless its info overrides it.
func (k Keeper) dkgQuorumSlots(ctx sdk.Context) (func(uint64) (uint64, error), error) {
	params, err := k.GetParams(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get DKG quorum params: %w", err)
	}
	if _, err := params.DKGQuorumSlots(0); err != nil {
		return nil, fmt.Errorf("dkg quorum params are not set: %w", err)
	}
	return params.DKGQuorumSlots, nil
}

// ProcessDKGPhaseTransitions checks the currently active DKG epoch and transitions it to the next phase if deadline has passed
func (k Keeper) ProcessDKGPhaseTransitions(ctx sdk.Context) error {
	// Get the currently active epoch ID
	activeEpochID, found := k.GetActiveEpochID(ctx)
	if !found || activeEpochID == 0 {
		// No active DKG - this is normal
		return nil
	}

	// Process phase transition for the active epoch
	return k.ProcessDKGPhaseTransitionForEpoch(ctx, activeEpochID)
}

// ProcessDKGPhaseTransitionForEpoch checks a specific epoch's DKG and transitions it if needed
func (k Keeper) ProcessDKGPhaseTransitionForEpoch(ctx sdk.Context, epochID uint64) error {
	// Phase and deadlines live in the base record; rehydrate sub-keys only on a transition block.
	base, err := k.GetEpochBLSDataBase(ctx, epochID)
	if err != nil {
		return fmt.Errorf("failed to get EpochBLSData for epoch %d: %w", epochID, err)
	}
	if !phaseDeadlineReached(&base, ctx.BlockHeight()) {
		return nil
	}

	epochBLSData, err := k.GetEpochBLSData(ctx, epochID)
	if err != nil {
		return fmt.Errorf("failed to get EpochBLSData for epoch %d: %w", epochID, err)
	}

	// Skip completed or failed DKGs
	if epochBLSData.DkgPhase == types.DKGPhase_DKG_PHASE_COMPLETED ||
		epochBLSData.DkgPhase == types.DKGPhase_DKG_PHASE_SIGNED ||
		epochBLSData.DkgPhase == types.DKGPhase_DKG_PHASE_FAILED {
		return nil
	}

	currentBlockHeight := ctx.BlockHeight()

	switch epochBLSData.DkgPhase {
	case types.DKGPhase_DKG_PHASE_DEALING:
		if currentBlockHeight >= epochBLSData.DealingPhaseDeadlineBlock {
			if err := k.TransitionToVerifyingPhase(ctx, &epochBLSData); err != nil {
				return fmt.Errorf("failed to transition DKG to verifying phase for epoch %d: %w", epochID, err)
			}
		}
	case types.DKGPhase_DKG_PHASE_VERIFYING:
		if currentBlockHeight >= epochBLSData.VerifyingPhaseDeadlineBlock {
			if err := k.transitionFromVerifyingToDisputing(ctx, &epochBLSData); err != nil {
				return fmt.Errorf("failed to progress DKG from verifying phase for epoch %d: %w", epochID, err)
			}
		}
	case types.DKGPhase_DKG_PHASE_DISPUTING:
		if currentBlockHeight >= epochBLSData.DisputingPhaseDeadlineBlock {
			if err := k.finalizeDisputingPhase(ctx, &epochBLSData); err != nil {
				return fmt.Errorf("failed to progress DKG from disputing phase for epoch %d: %w", epochID, err)
			}
		}
	}

	return nil
}

// phaseDeadlineReached reports whether the epoch is in an active DKG phase whose deadline has passed.
func phaseDeadlineReached(d *types.EpochBLSData, height int64) bool {
	switch d.DkgPhase {
	case types.DKGPhase_DKG_PHASE_DEALING:
		return height >= d.DealingPhaseDeadlineBlock
	case types.DKGPhase_DKG_PHASE_VERIFYING:
		return height >= d.VerifyingPhaseDeadlineBlock
	case types.DKGPhase_DKG_PHASE_DISPUTING:
		return height >= d.DisputingPhaseDeadlineBlock
	}
	return false
}

// TransitionToVerifyingPhase transitions a DKG from DEALING phase to either VERIFYING or FAILED based on participation
func (k Keeper) TransitionToVerifyingPhase(ctx sdk.Context, epochBLSData *types.EpochBLSData) error {
	if epochBLSData.DkgPhase != types.DKGPhase_DKG_PHASE_DEALING {
		return fmt.Errorf("DKG for epoch %d is not in DEALING phase, current phase: %s", epochBLSData.EpochId, epochBLSData.DkgPhase.String())
	}

	quorumSlots, err := k.dkgQuorumSlots(ctx)
	if err != nil {
		return err
	}

	// Calculate total slots covered by participants who submitted dealer parts
	slotsWithDealerParts := k.CalculateSlotsWithDealerParts(epochBLSData)
	requiredSlots, err := quorumSlots(uint64(epochBLSData.ITotalSlots))
	if err != nil {
		return err
	}

	k.Logger().Info("Checking DKG participation",
		"epochId", epochBLSData.EpochId,
		"slotsWithDealerParts", slotsWithDealerParts,
		"totalSlots", epochBLSData.ITotalSlots,
		"requiredSlots", requiredSlots)

	// Check if we have sufficient participation for the governance slot quorum.
	if uint64(slotsWithDealerParts) >= requiredSlots {
		// Sufficient participation - transition to VERIFYING
		params, err := k.GetParams(ctx)
		if err != nil {
			return fmt.Errorf("failed to get params: %w", err)
		}
		currentBlockHeight := ctx.BlockHeight()

		epochBLSData.DkgPhase = types.DKGPhase_DKG_PHASE_VERIFYING
		epochBLSData.VerifyingPhaseDeadlineBlock = currentBlockHeight + params.VerificationPhaseDurationBlocks

		// Only base fields are changing; sub-keys are already persisted.
		if err := k.SetEpochBLSDataBaseOnly(ctx, *epochBLSData); err != nil {
			return fmt.Errorf("failed to set EpochBLSData for epoch %d: %w", epochBLSData.EpochId, err)
		}
		if err := k.DeleteDealerPartAttemptsForEpoch(ctx, epochBLSData.EpochId); err != nil {
			return fmt.Errorf("failed to clear dealer attempts for epoch %d: %w", epochBLSData.EpochId, err)
		}

		// Emit event for verifying phase started
		if err := ctx.EventManager().EmitTypedEvent(&types.EventVerifyingPhaseStarted{
			EpochId:                     epochBLSData.EpochId,
			VerifyingPhaseDeadlineBlock: uint64(epochBLSData.VerifyingPhaseDeadlineBlock),
			EpochData:                   *epochBLSData,
		}); err != nil {
			return fmt.Errorf("failed to emit EventVerifyingPhaseStarted for epoch %d: %w", epochBLSData.EpochId, err)
		}

		k.Logger().Info("DKG transitioned to VERIFYING phase",
			"epochId", epochBLSData.EpochId,
			"verifyingDeadline", epochBLSData.VerifyingPhaseDeadlineBlock)

	} else {
		// Insufficient participation - mark as FAILED
		failureReason := fmt.Sprintf("Insufficient participation in dealing phase: %d slots with dealer parts out of %d total slots (required: >=%d)",
			slotsWithDealerParts, epochBLSData.ITotalSlots, requiredSlots)

		if err := k.DeleteDealerPartAttemptsForEpoch(ctx, epochBLSData.EpochId); err != nil {
			return fmt.Errorf("failed to clear dealer attempts for epoch %d: %w", epochBLSData.EpochId, err)
		}
		return k.MarkDKGAsFailed(ctx, epochBLSData, failureReason)
	}

	return nil
}

// CalculateSlotsWithDealerParts calculates the total number of slots covered by participants who submitted dealer parts
func (k Keeper) CalculateSlotsWithDealerParts(epochBLSData *types.EpochBLSData) uint32 {
	var totalSlots uint32 = 0

	// Create a map to track which participant indices have submitted dealer parts
	hasSubmittedDealerPart := make(map[int]bool)
	for i, dealerPart := range epochBLSData.DealerParts {
		if dealerPart != nil && dealerPart.DealerAddress != "" {
			hasSubmittedDealerPart[i] = true
		}
	}

	// Sum up slots for participants who submitted dealer parts
	for i, participant := range epochBLSData.Participants {
		if hasSubmittedDealerPart[i] {
			// Calculate number of slots for this participant
			participantSlots := participant.SlotEndIndex - participant.SlotStartIndex + 1
			totalSlots += participantSlots
		}
	}

	return totalSlots
}

func (k Keeper) transitionFromVerifyingToDisputing(ctx sdk.Context, epochBLSData *types.EpochBLSData) error {
	// This runs at the end of the deadline block or later. Every later block
	// is past the deadline, so no verification vector is accepted for this
	// epoch again, whatever the outcome below, and the attempt counters are no
	// longer needed.
	if err := k.DeleteVerificationAttemptsForEpoch(ctx, epochBLSData.EpochId); err != nil {
		return fmt.Errorf("failed to clear verification attempts for epoch %d: %w", epochBLSData.EpochId, err)
	}

	quorumSlots, err := k.dkgQuorumSlots(ctx)
	if err != nil {
		return err
	}

	// Calculate total slots covered by participants who submitted verification vectors
	slotsWithVerification := k.CalculateSlotsWithVerificationVectors(epochBLSData)
	requiredSlots, err := quorumSlots(uint64(epochBLSData.ITotalSlots))
	if err != nil {
		return err
	}

	k.Logger().Info("Checking DKG verification participation",
		"epochId", epochBLSData.EpochId,
		"slotsWithVerification", slotsWithVerification,
		"totalSlots", epochBLSData.ITotalSlots,
		"requiredSlots", requiredSlots)

	// Check if verification participation meets the governance slot quorum.
	if uint64(slotsWithVerification) < requiredSlots {
		failureReason := fmt.Sprintf("Insufficient participation in verification phase: %d slots with verification vectors out of %d total slots (required: >=%d)",
			slotsWithVerification, epochBLSData.ITotalSlots, requiredSlots)
		return k.MarkDKGAsFailed(ctx, epochBLSData, failureReason)
	}

	candidateValidDealers, err := k.determineValidDealersWithConsensus(epochBLSData, nil, quorumSlots)
	if err != nil {
		k.Logger().Error("DKG failed", "epochId", epochBLSData.EpochId, "error", err)
		return k.MarkDKGAsFailed(ctx, epochBLSData, fmt.Sprintf("failed to determine candidate valid dealers: %v", err))
	}

	// Snapshot candidate dealers from raw verification votes before complaint adjudication
	candidateDealerSlots := sumDealerSlots(epochBLSData.Participants, candidateValidDealers)

	k.Logger().Info("Checking candidate valid dealers slots",
		"epochId", epochBLSData.EpochId,
		"candidateDealerSlots", candidateDealerSlots,
		"totalSlots", epochBLSData.ITotalSlots,
		"requiredSlots", requiredSlots)

	if uint64(candidateDealerSlots) < requiredSlots {
		k.Logger().Info("Candidate dealers below quorum before complaint adjudication; continuing to DISPUTING",
			"epochId", epochBLSData.EpochId,
			"candidateDealerSlots", candidateDealerSlots,
			"totalSlots", epochBLSData.ITotalSlots)
	}

	params, err := k.GetParams(ctx)
	if err != nil {
		return fmt.Errorf("failed to get params: %w", err)
	}
	currentBlockHeight := ctx.BlockHeight()

	epochBLSData.CandidateValidDealers = candidateValidDealers

	epochBLSData.DkgPhase = types.DKGPhase_DKG_PHASE_DISPUTING
	epochBLSData.DisputingPhaseDeadlineBlock = currentBlockHeight + params.DisputePhaseDurationBlocks

	// Persist only base fields. Dealer parts, verifier submissions, and
	// complaints are already stored under sub-keys and remain untouched
	if err := k.SetEpochBLSDataBaseOnly(ctx, *epochBLSData); err != nil {
		return fmt.Errorf("failed to set EpochBLSData for epoch %d: %w", epochBLSData.EpochId, err)
	}

	if err := ctx.EventManager().EmitTypedEvent(&types.EventDisputePhaseStarted{
		EpochId:                     epochBLSData.EpochId,
		DisputingPhaseDeadlineBlock: uint64(epochBLSData.DisputingPhaseDeadlineBlock),
		EpochData:                   *epochBLSData,
	}); err != nil {
		return fmt.Errorf("failed to emit EventDisputePhaseStarted for epoch %d: %w", epochBLSData.EpochId, err)
	}

	k.Logger().Info("DKG transitioned to DISPUTING phase",
		"epochId", epochBLSData.EpochId,
		"candidateValidDealers", countTrueBooleans(candidateValidDealers),
		"disputingDeadline", epochBLSData.DisputingPhaseDeadlineBlock)

	return nil
}

// CompleteDKG finalizes DKG from DISPUTING->COMPLETED/FAILED.
func (k Keeper) CompleteDKG(ctx sdk.Context, epochBLSData *types.EpochBLSData) error {
	if epochBLSData.DkgPhase != types.DKGPhase_DKG_PHASE_DISPUTING {
		return fmt.Errorf("DKG for epoch %d is not in DISPUTING phase (current phase: %s)", epochBLSData.EpochId, epochBLSData.DkgPhase.String())
	}
	return k.finalizeDisputingPhase(ctx, epochBLSData)
}

func (k Keeper) finalizeDisputingPhase(ctx sdk.Context, epochBLSData *types.EpochBLSData) error {
	quorumSlots, err := k.dkgQuorumSlots(ctx)
	if err != nil {
		return err
	}

	dealerFaults, falseComplainersByDealer, err := k.adjudicateDealerComplaints(epochBLSData)
	if err != nil {
		return k.MarkDKGAsFailed(ctx, epochBLSData, fmt.Sprintf("failed to apply complaint outcomes: %v", err))
	}

	candidateValidDealers, err := k.determineValidDealersWithConsensus(epochBLSData, falseComplainersByDealer, quorumSlots)
	if err != nil {
		return k.MarkDKGAsFailed(ctx, epochBLSData, fmt.Sprintf("failed to determine final candidate dealers: %v", err))
	}
	epochBLSData.CandidateValidDealers = candidateValidDealers

	finalValidDealers := make([]bool, len(candidateValidDealers))
	copy(finalValidDealers, candidateValidDealers)
	complainerFaults := flattenFalseComplainers(falseComplainersByDealer)
	applyComplaintFaultMaps(finalValidDealers, dealerFaults, complainerFaults)

	finalDealerSlots := sumDealerSlots(epochBLSData.Participants, finalValidDealers)
	requiredSlots, err := quorumSlots(uint64(epochBLSData.ITotalSlots))
	if err != nil {
		return err
	}

	k.Logger().Info("Checking final valid dealers slots",
		"epochId", epochBLSData.EpochId,
		"dealerFaultCount", len(dealerFaults),
		"falseComplainerCount", len(complainerFaults),
		"finalDealerSlots", finalDealerSlots,
		"totalSlots", epochBLSData.ITotalSlots,
		"requiredSlots", requiredSlots)

	if uint64(finalDealerSlots) < requiredSlots {
		failureReason := fmt.Sprintf("Insufficient final valid dealer slots: %d slots out of %d total slots (required: >=%d)",
			finalDealerSlots, epochBLSData.ITotalSlots, requiredSlots)
		return k.MarkDKGAsFailed(ctx, epochBLSData, failureReason)
	}

	groupPublicKey, err := k.ComputeGroupPublicKey(epochBLSData, finalValidDealers)
	if err != nil {
		return k.MarkDKGAsFailed(ctx, epochBLSData, fmt.Sprintf("failed to compute group public key: %v", err))
	}

	epochBLSData.GroupPublicKey = groupPublicKey
	epochBLSData.DkgPhase = types.DKGPhase_DKG_PHASE_COMPLETED
	epochBLSData.ValidDealers = finalValidDealers

	slotPublicKeys, err := k.PrecomputeSlotPublicKeysBlst(epochBLSData)
	if err != nil {
		return k.MarkDKGAsFailed(ctx, epochBLSData, fmt.Sprintf("failed to precompute slot public keys: %v", err))
	}
	epochBLSData.SlotPublicKeys = slotPublicKeys

	if err := k.SetEpochBLSDataBaseOnly(ctx, *epochBLSData); err != nil {
		return fmt.Errorf("failed to set EpochBLSData for epoch %d: %w", epochBLSData.EpochId, err)
	}

	k.ClearActiveEpochID(ctx)

	if err := ctx.EventManager().EmitTypedEvent(&types.EventGroupPublicKeyGenerated{
		EpochId:        epochBLSData.EpochId,
		GroupPublicKey: groupPublicKey,
		ITotalSlots:    epochBLSData.ITotalSlots,
		TSlotsDegree:   epochBLSData.TSlotsDegree,
		EpochData:      *epochBLSData,
		ChainId:        ctx.ChainID(),
	}); err != nil {
		return fmt.Errorf("failed to emit EventGroupPublicKeyGenerated for epoch %d: %w", epochBLSData.EpochId, err)
	}

	k.Logger().Info("DKG completed successfully",
		"epochId", epochBLSData.EpochId,
		"validDealersCount", countTrueBooleans(finalValidDealers),
		"groupPublicKeySize", len(groupPublicKey))

	return nil
}

func (k Keeper) MarkDKGAsFailed(ctx sdk.Context, epochBLSData *types.EpochBLSData, failureReason string) error {
	epochBLSData.DkgPhase = types.DKGPhase_DKG_PHASE_FAILED

	if err := k.SetEpochBLSDataBaseOnly(ctx, *epochBLSData); err != nil {
		return fmt.Errorf("failed to set EpochBLSData for epoch %d: %w", epochBLSData.EpochId, err)
	}

	k.ClearActiveEpochID(ctx)

	if err := ctx.EventManager().EmitTypedEvent(&types.EventDKGFailed{
		EpochId:   epochBLSData.EpochId,
		Reason:    failureReason,
		EpochData: *epochBLSData,
	}); err != nil {
		return fmt.Errorf("failed to emit EventDKGFailed for epoch %d: %w", epochBLSData.EpochId, err)
	}

	k.Logger().Info("DKG marked as FAILED",
		"epochId", epochBLSData.EpochId,
		"reason", failureReason)

	return nil
}

// CalculateSlotsWithVerificationVectors calculates the total number of slots covered by participants who submitted verification vectors
func (k Keeper) CalculateSlotsWithVerificationVectors(epochBLSData *types.EpochBLSData) uint32 {
	var totalSlots uint32 = 0

	// Sum up slots for participants who submitted verification vectors
	for i, participant := range epochBLSData.Participants {
		// Check if this participant submitted a verification vector
		if i < len(epochBLSData.VerificationSubmissions) &&
			epochBLSData.VerificationSubmissions[i] != nil &&
			len(epochBLSData.VerificationSubmissions[i].DealerValidity) > 0 {
			// Calculate number of slots for this participant
			participantSlots := participant.SlotEndIndex - participant.SlotStartIndex + 1
			totalSlots += participantSlots
		}
	}

	return totalSlots
}

// DetermineValidDealersWithConsensus determines which dealers are valid under weighted slot quorum
func (k Keeper) DetermineValidDealersWithConsensus(ctx sdk.Context, epochBLSData *types.EpochBLSData) ([]bool, error) {
	quorumSlots, err := k.dkgQuorumSlots(ctx)
	if err != nil {
		return nil, err
	}
	return k.determineValidDealersWithConsensus(epochBLSData, nil, quorumSlots)
}

// determineValidDealersWithConsensus determines valid dealers with optional per-dealer verifier exclusions.
func (k Keeper) determineValidDealersWithConsensus(epochBLSData *types.EpochBLSData, excludedVerifiersByDealer map[int]map[int]struct{}, quorumSlots func(totalSlots uint64) (uint64, error)) ([]bool, error) {
	if quorumSlots == nil {
		return nil, fmt.Errorf("dkg quorum params are not set")
	}
	participantCount := len(epochBLSData.Participants)
	if participantCount == 0 {
		return nil, fmt.Errorf("no participants found for epoch %d", epochBLSData.EpochId)
	}

	validDealers := make([]bool, participantCount)
	totalSlots := uint64(epochBLSData.ITotalSlots)

	for dealerIndex := 0; dealerIndex < participantCount; dealerIndex++ {
		excludedVerifiers := map[int]struct{}(nil)
		if excludedVerifiersByDealer != nil {
			excludedVerifiers = excludedVerifiersByDealer[dealerIndex]
		}

		effectiveTotalSlots := totalSlots
		if len(excludedVerifiers) > 0 {
			var excludedSlots uint64
			for verifierIndex := range excludedVerifiers {
				if verifierIndex < 0 || verifierIndex >= participantCount {
					continue
				}
				participant := epochBLSData.Participants[verifierIndex]
				if participant.SlotEndIndex < participant.SlotStartIndex {
					return nil, fmt.Errorf("invalid slot range for participant %d in epoch %d", verifierIndex, epochBLSData.EpochId)
				}
				excludedSlots += uint64(participant.SlotEndIndex-participant.SlotStartIndex) + 1
			}
			if excludedSlots >= effectiveTotalSlots {
				effectiveTotalSlots = 0
			} else {
				effectiveTotalSlots -= excludedSlots
			}
		}
		requiredDealerSlots, err := quorumSlots(effectiveTotalSlots)
		if err != nil {
			return nil, err
		}

		dealerParticipant := epochBLSData.Participants[dealerIndex]
		if dealerParticipant.SlotEndIndex < dealerParticipant.SlotStartIndex {
			return nil, fmt.Errorf("invalid slot range for dealer %d in epoch %d", dealerIndex, epochBLSData.EpochId)
		}
		dealerOwnSlots := uint64(dealerParticipant.SlotEndIndex-dealerParticipant.SlotStartIndex) + 1

		var validVotingSlots uint64
		// Implicitly, the dealer considers its own parts valid
		validVotingSlots = dealerOwnSlots

		for verifierIndex, verification := range epochBLSData.VerificationSubmissions {
			if verification == nil || len(verification.DealerValidity) == 0 {
				continue
			}
			if verifierIndex >= participantCount {
				continue
			}
			if excludedVerifiers != nil {
				if _, excluded := excludedVerifiers[verifierIndex]; excluded {
					continue
				}
			}
			if verifierIndex == dealerIndex {
				continue
			}
			if dealerIndex >= len(verification.DealerValidity) || !verification.DealerValidity[dealerIndex] {
				continue
			}

			participant := epochBLSData.Participants[verifierIndex]
			if participant.SlotEndIndex < participant.SlotStartIndex {
				return nil, fmt.Errorf("invalid slot range for participant %d in epoch %d", verifierIndex, epochBLSData.EpochId)
			}
			verifierSlots := uint64(participant.SlotEndIndex-participant.SlotStartIndex) + 1
			validVotingSlots += verifierSlots
		}

		dealerIsValid := effectiveTotalSlots > 0 && validVotingSlots >= requiredDealerSlots
		dealerSubmittedParts := dealerIndex < len(epochBLSData.DealerParts) &&
			epochBLSData.DealerParts[dealerIndex] != nil &&
			epochBLSData.DealerParts[dealerIndex].DealerAddress != "" &&
			len(epochBLSData.DealerParts[dealerIndex].Commitments) > 0

		validDealers[dealerIndex] = dealerIsValid && dealerSubmittedParts
	}

	return validDealers, nil
}

func sumDealerSlots(participants []types.BLSParticipantInfo, validDealers []bool) uint32 {
	var totalSlots uint32
	for i, participant := range participants {
		if i < len(validDealers) && validDealers[i] {
			totalSlots += participant.SlotEndIndex - participant.SlotStartIndex + 1
		}
	}
	return totalSlots
}

func countTrueBooleans(values []bool) int {
	count := 0
	for _, v := range values {
		if v {
			count++
		}
	}
	return count
}

// ComputeGroupPublicKey aggregates the C_k0 commitments from valid dealers to form the group public key
func (k Keeper) ComputeGroupPublicKey(epochBLSData *types.EpochBLSData, validDealers []bool) ([]byte, error) {
	// Count valid dealers
	validDealerCount := 0
	for _, isValid := range validDealers {
		if isValid {
			validDealerCount++
		}
	}

	if validDealerCount == 0 {
		return nil, fmt.Errorf("no valid dealers found for epoch %d", epochBLSData.EpochId)
	}

	k.Logger().Info("Starting group public key computation",
		"epochId", epochBLSData.EpochId,
		"validDealersCount", validDealerCount)

	// Collect C_k0 commitments from valid dealers
	commitmentsToAggregate := make([][]byte, 0, validDealerCount)
	for dealerIndex, dealerIsValid := range validDealers {
		if !dealerIsValid {
			continue
		}

		if dealerIndex >= len(epochBLSData.DealerParts) {
			k.Logger().Warn("Invalid dealer index", "dealerIndex", dealerIndex, "totalDealers", len(epochBLSData.DealerParts))
			continue
		}

		dealerPart := epochBLSData.DealerParts[dealerIndex]
		if dealerPart == nil || len(dealerPart.Commitments) == 0 {
			k.Logger().Warn("No commitments found for dealer", "dealerIndex", dealerIndex)
			continue
		}

		commitmentsToAggregate = append(commitmentsToAggregate, dealerPart.Commitments[0])
	}

	if len(commitmentsToAggregate) == 0 {
		return nil, fmt.Errorf("no dealer commitments available to compute group public key for epoch %d", epochBLSData.EpochId)
	}

	// Use helper function to aggregate commitments
	groupPublicKeyBytes, err := k.aggregateG2PointsBlst(commitmentsToAggregate)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate commitments: %w", err)
	}
	groupPublicKey := new(blst.P2Affine).Uncompress(groupPublicKeyBytes)
	if groupPublicKey == nil || !groupPublicKey.KeyValidate() {
		return nil, fmt.Errorf("aggregated group public key is invalid or identity")
	}

	k.Logger().Info("Completed group public key computation",
		"epochId", epochBLSData.EpochId,
		"validDealersCount", validDealerCount,
		"groupPublicKeySize", len(groupPublicKeyBytes))

	return groupPublicKeyBytes, nil
}
