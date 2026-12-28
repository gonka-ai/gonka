package inference

import (
	"context"
	"fmt"
	"maps"

	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"

	"github.com/productscience/inference/x/inference/epochgroup"
	"github.com/productscience/inference/x/inference/types"
)

// applyPreviousConfirmedWeightCap computes each participant's CapWeight: the
// trust weight used for governance voting, BLS threshold signing and cPoC
// validation voting power. CapWeight is capped at the confirmed (cPoC-adjusted,
// coefficient-weighted) effective weight the participant held in the previous
// (current effective) epoch. Participants that were absent last epoch get
// CapWeight = 0, so a newly-appeared or returning participant must prove their
// compute for a full epoch before it counts toward consensus.
//
// Weight itself is left untouched: it remains the real weight used for rewards
// and cPoC confirmation. CapWeight defaults to Weight and is lowered by P_N.
//
// The cap value matches the settlement/reward "effective weight"
// (see keeper.calculateBitcoinRewards): weight * confirmed / rawConfirmationTotal,
// where confirmed and rawConfirmationTotal are aggregated from the per-model
// subgroups using the confirmation weight scale coefficients. This guarantees the
// cap uses the exact same coefficient-aware confirmed weight as rewards do.
//
// It runs at end-of-PoC-validation, after the universal 30% power cap and before
// per-model voting powers are computed, so the capped CapWeight flows to the
// staking/governance validator set (addEpochMembers -> SetComputeValidators), BLS
// slot assignment (InitiateBLSKeyGeneration) and cPoC validation voting power
// (computeAndSetVotingPowers).
func (am AppModule) applyPreviousConfirmedWeightCap(
	ctx context.Context,
	activeParticipants []*types.ActiveParticipant,
	previous *previousConfirmedWeights,
) []*types.ActiveParticipant {
	// Default CapWeight to the real weight for everyone. Consumers read CapWeight,
	// so it must be populated even on the skip/bootstrap paths below.
	for _, p := range activeParticipants {
		if p != nil {
			p.CapWeight = p.Weight
		}
	}

	if previous == nil {
		// No previous epoch (genesis bootstrap): leave CapWeight == Weight,
		// otherwise the entire initial validator set would be zeroed.
		am.LogInfo("Previous-epoch weight cap skipped: no effective epoch yet", types.PoC)
		return activeParticipants
	}
	prevEpochIndex := previous.epochIndex
	capByAddress := previous.weights

	newParticipantsZeroed := 0
	existingParticipantsClamped := 0
	for _, p := range activeParticipants {
		if p == nil {
			continue
		}
		capValue, existed := capByAddress[p.Index]
		if !existed {
			// New (or returning after absence) participant: no confirmed weight
			// from the previous epoch, so they hold zero consensus weight until
			// they prove compute for a full epoch.
			if p.CapWeight != 0 {
				am.LogInfo("Previous-epoch weight cap: zeroing new participant", types.PoC,
					"participant", p.Index,
					"weight", p.Weight)
				p.CapWeight = 0
				newParticipantsZeroed++
			}
			continue
		}
		if p.CapWeight > capValue {
			am.LogInfo("Previous-epoch weight cap: clamping participant to previous confirmed weight", types.PoC,
				"participant", p.Index,
				"weight", p.Weight,
				"previousConfirmedWeight", capValue)
			p.CapWeight = capValue
			existingParticipantsClamped++
		}
	}

	am.LogInfo("Previous-epoch confirmed weight cap applied", types.PoC,
		"previousEpochIndex", prevEpochIndex,
		"participantCount", len(activeParticipants),
		"newParticipantsZeroed", newParticipantsZeroed,
		"existingParticipantsClamped", existingParticipantsClamped)

	return activeParticipants
}

// applyTrustPowerCapping applies the universal concentration policy to the final
// trust vector. The earlier epoch power cap operates on real Weight, but lowering
// participants independently to their previous confirmed weights can concentrate
// the resulting CapWeight distribution again.
//
// Temporary participants keep the shared power-capping implementation isolated
// from real Weight. Only the capped values are copied back into CapWeight.
func (am AppModule) applyTrustPowerCapping(
	ctx context.Context,
	activeParticipants []*types.ActiveParticipant,
) {
	trustParticipants := make([]*types.ActiveParticipant, 0, len(activeParticipants))
	for _, participant := range activeParticipants {
		if participant == nil {
			continue
		}
		trustParticipants = append(trustParticipants, &types.ActiveParticipant{
			Index:  participant.Index,
			Weight: participant.CapWeight,
		})
	}

	result := ApplyPowerCapping(ctx, am.keeper, trustParticipants)
	cappedByAddress := make(map[string]int64, len(result.CappedParticipants))
	for _, participant := range result.CappedParticipants {
		if participant != nil {
			cappedByAddress[participant.Index] = participant.Weight
		}
	}
	for _, participant := range activeParticipants {
		if participant == nil {
			continue
		}
		participant.CapWeight = cappedByAddress[participant.Index]
	}

	if result.WasCapped {
		am.LogInfo("Universal power capping applied to trust weights", types.PoC,
			"cappedTotalPower", result.TotalPower,
			"participantCount", len(trustParticipants))
	}
}

// resolveTrustWeights returns the per-participant weight to use for consensus-
// facing operations (BLS threshold signing and cPoC validation voting power).
//
// When capApplied is true, CapWeight is used even if every value is zero. That
// distinguishes a post-upgrade epoch whose caps were computed and legitimately
// equal zero from a pre-upgrade epoch whose CapWeight field was never populated.
// If capApplied is false, a positive CapWeight still selects the cap path so
// partially-populated test fixtures keep working; otherwise it falls back to Weight.
func resolveTrustWeights(participants []*types.ActiveParticipant, capApplied bool) map[string]int64 {
	useCap := capApplied
	if !useCap {
		for _, p := range participants {
			if p != nil && p.CapWeight > 0 {
				useCap = true
				break
			}
		}
	}
	weights := make(map[string]int64, len(participants))
	for _, p := range participants {
		if p == nil {
			continue
		}
		if useCap {
			weights[p.Index] = p.CapWeight
		} else {
			weights[p.Index] = p.Weight
		}
	}
	return weights
}

// capComputeResultsToPreviousConfirmedWeight lowers each validator's governance
// power to the participant's CapWeight (their previous-epoch confirmed weight
// cap). Zero-power entries are retained here so guardian enhancement can raise a
// zero-cap guardian. Callers remove entries that remain non-positive afterward.
//
// Governance validator updates happen a couple of blocks after epoch formation,
// so this reads the persisted CapWeight from the epoch's stored
// ActiveParticipants rather than recomputing. The x/group member weights remain
// the real weight (so rewards, pricing and weighted selection are unaffected);
// only the CometBFT/governance power derived here is capped.
//
// For epochs formed before CapWeight existed (all CapWeight == 0), it returns the
// results unchanged so the upgrade transition does not zero the validator set.
func (am AppModule) capComputeResultsToPreviousConfirmedWeight(
	ctx context.Context,
	epochGroup *epochgroup.EpochGroup,
	results []stakingkeeper.ComputeResult,
) []stakingkeeper.ComputeResult {
	if epochGroup == nil || epochGroup.GroupData == nil {
		return results
	}
	epochIndex := epochGroup.GroupData.EpochIndex
	aps, found := am.keeper.GetActiveParticipants(ctx, epochIndex)
	if !found {
		return results
	}

	capByAccount := make(map[string]int64, len(aps.Participants))
	anyCapSet := false
	duplicateAccounts := 0
	invalidActive := 0
	for _, p := range aps.Participants {
		if p == nil {
			continue
		}
		// Key both sides by decoded account identity. A retained uppercase
		// Index matches the re-encoded validator operator.
		addr, err := sdk.AccAddressFromBech32(p.Index)
		if err != nil {
			invalidActive++
			continue
		}
		canonical := addr.String()
		if prev, exists := capByAccount[canonical]; exists {
			duplicateAccounts++
			if p.CapWeight < prev {
				capByAccount[canonical] = p.CapWeight
			}
			continue
		}
		capByAccount[canonical] = p.CapWeight
		if p.CapWeight > 0 {
			anyCapSet = true
		}
	}
	if duplicateAccounts > 0 || invalidActive > 0 {
		am.LogError("Previous-epoch weight cap: non-canonical active participant identities", types.EpochGroup,
			"epochIndex", epochIndex,
			"duplicateAccounts", duplicateAccounts,
			"invalidAddresses", invalidActive)
	}
	if !aps.CapWeightApplied && !anyCapSet {
		// Epoch predates CapWeight (e.g. formed before the upgrade); do not cap.
		return results
	}

	capped := make([]stakingkeeper.ComputeResult, 0, len(results))
	clamped := 0
	inconsistent := 0
	for _, r := range results {
		valAddr, err := sdk.ValAddressFromBech32(r.OperatorAddress)
		if err != nil {
			if aps.CapWeightApplied {
				r.Power = 0
				inconsistent++
			}
			capped = append(capped, r)
			continue
		}
		accAddr := sdk.AccAddress(valAddr).String()
		capValue, ok := capByAccount[accAddr]
		if !ok {
			if aps.CapWeightApplied {
				// Post-upgrade state with no active-participant cap is inconsistent.
				r.Power = 0
				inconsistent++
			}
			capped = append(capped, r)
			continue
		}
		if r.Power > capValue {
			r.Power = capValue
			clamped++
		}
		capped = append(capped, r)
	}

	am.LogInfo("Previous-epoch weight cap applied to governance validators", types.EpochGroup,
		"epochIndex", epochIndex,
		"validatorsIn", len(results),
		"validatorsOut", len(capped),
		"clamped", clamped,
		"inconsistent", inconsistent)

	return capped
}

// buildPreviousConfirmedWeightCaps returns per-address confirmed effective
// weights for the previous epoch. Addresses present in the returned map were
// validators in the previous epoch; addresses absent from the map are treated
// as new participants by the caller.
func (am AppModule) buildPreviousConfirmedWeightCaps(
	ctx context.Context,
	prevEpochIndex uint64,
	prevRoot *types.EpochGroupData,
	livePrevMembers map[string]bool,
	preCollateral map[string]int64,
) (map[string]int64, map[string]int64) {
	caps := make(map[string]int64, len(prevRoot.ValidationWeights))
	var groupCapBase map[string]int64
	if preCollateral != nil {
		groupCapBase = make(map[string]int64, len(prevRoot.ValidationWeights))
	}
	scales := prevRoot.ConfirmationWeightScales
	nodesByAddress := am.keeper.AggregateMLNodesFromModelSubgroups(ctx, prevEpochIndex, prevRoot.ValidationWeights)

	for _, vw := range prevRoot.ValidationWeights {
		if vw == nil || !livePrevMembers[vw.MemberAddress] {
			continue
		}
		weight := max(vw.Weight, 0)
		baseWeight := max(preCollateral[vw.MemberAddress], 0)
		capValue := weight
		baseValue := baseWeight
		if len(scales) > 0 {
			rawConfirmationWeight := types.ConfirmationWeightOfModelNodes(
				nodesByAddress[vw.MemberAddress],
				scales,
			)
			capValue = types.EffectiveConfirmedWeight(
				weight,
				vw.ConfirmationWeight,
				rawConfirmationWeight,
			)
			baseValue = types.EffectiveConfirmedWeight(
				baseWeight,
				vw.ConfirmationWeight,
				rawConfirmationWeight,
			)
		}
		caps[vw.MemberAddress] = capValue
		if groupCapBase != nil {
			groupCapBase[vw.MemberAddress] = baseValue
		}
	}
	return caps, groupCapBase
}

func recordPreCollateralWeights(participants []*types.ActiveParticipant, beforeCollateral map[string]int64) {
	for _, p := range participants {
		if p != nil {
			p.PreCollateralWeight = beforeCollateral[p.Index]
		}
	}
}

func (am AppModule) previousPreCollateralWeights(ctx context.Context, prevEpochIndex uint64) (map[string]int64, error) {
	participants, found, err := am.keeper.GetActiveParticipantsWithError(ctx, prevEpochIndex)
	if err != nil {
		return nil, fmt.Errorf("load previous active participants for epoch %d: %w", prevEpochIndex, err)
	}
	if !found || !participants.PreCollateralWeightRecorded {
		return nil, nil
	}
	weights := make(map[string]int64, len(participants.Participants))
	for _, p := range participants.Participants {
		if p != nil {
			weights[p.Index] = p.PreCollateralWeight
		}
	}
	return weights, nil
}

type previousConfirmedWeights struct {
	epochIndex   uint64
	weights      map[string]int64
	totalWeight  int64
	groupCapBase *groupCapBaseWeights
}

type groupCapBaseWeights struct {
	weights     map[string]int64
	totalWeight int64
}

func newGroupCapBaseWeights(weights map[string]int64) (*groupCapBaseWeights, error) {
	if weights == nil {
		return nil, nil
	}
	total, ok := sumInt64Safe(weights)
	if !ok {
		return nil, fmt.Errorf("group cap base weight sum overflows int64")
	}
	return &groupCapBaseWeights{weights: weights, totalWeight: total}, nil
}

func (previous *previousConfirmedWeights) groupCapBaseTotal() int64 {
	if previous.groupCapBase == nil {
		return previous.totalWeight
	}
	return previous.groupCapBase.totalWeight
}

func zeroFailedMissRateWeights(previous *previousConfirmedWeights, failed map[string]struct{}) *previousConfirmedWeights {
	if previous == nil || len(failed) == 0 {
		return previous
	}

	weights := maps.Clone(previous.weights)
	totalWeight := previous.totalWeight
	for address := range failed {
		if weight, found := weights[address]; found {
			weights[address] = 0
			totalWeight -= weight
		}
	}
	var groupCapBase *groupCapBaseWeights
	if previous.groupCapBase != nil {
		groupCapBase = &groupCapBaseWeights{
			weights:     maps.Clone(previous.groupCapBase.weights),
			totalWeight: previous.groupCapBase.totalWeight,
		}
		for address := range failed {
			if weight, found := groupCapBase.weights[address]; found {
				groupCapBase.weights[address] = 0
				groupCapBase.totalWeight -= weight
			}
		}
	}
	return &previousConfirmedWeights{
		epochIndex:   previous.epochIndex,
		weights:      weights,
		totalWeight:  totalWeight,
		groupCapBase: groupCapBase,
	}
}

func (am AppModule) getPreviousConfirmedWeights(ctx context.Context) (*previousConfirmedWeights, error) {
	prevEpochIndex, found := am.keeper.GetEffectiveEpochIndex(ctx)
	if !found {
		return nil, nil
	}

	prevRoot, livePrevMembers, err := am.keeper.GetRootGroupDataWithLiveMembers(ctx)
	if err != nil {
		return nil, fmt.Errorf("load live previous-epoch members for confirmed weights: %w", err)
	}
	if prevRoot.EpochIndex != prevEpochIndex {
		return nil, fmt.Errorf(
			"previous-confirmed-weight epoch mismatch: effective=%d group=%d",
			prevEpochIndex,
			prevRoot.EpochIndex,
		)
	}

	preCollateral, err := am.previousPreCollateralWeights(ctx, prevEpochIndex)
	if err != nil {
		return nil, err
	}
	weights, groupCapBaseByMember := am.buildPreviousConfirmedWeightCaps(
		ctx,
		prevEpochIndex,
		&prevRoot,
		livePrevMembers,
		preCollateral,
	)
	totalWeight, ok := sumInt64Safe(weights)
	if !ok {
		return nil, fmt.Errorf("previous confirmed weight sum overflows int64")
	}
	groupCapBase, err := newGroupCapBaseWeights(groupCapBaseByMember)
	if err != nil {
		return nil, err
	}
	return &previousConfirmedWeights{
		epochIndex:   prevEpochIndex,
		weights:      weights,
		totalWeight:  totalWeight,
		groupCapBase: groupCapBase,
	}, nil
}
