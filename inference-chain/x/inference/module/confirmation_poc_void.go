package inference

import (
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/types"
)

// Reasons to void a confirmation PoC event. See proposals/random-poc/README.md, "Void events".
const (
	confirmationNotVoid              = ""
	confirmationVoidNoAcceptedWeight = "no_accepted_weight"
	confirmationVoidNoPassingMember  = "no_passing_member"
)

const (
	confirmationVoidedEventType       = "confirmation_poc_voided"
	confirmationVoidedReasonAttribute = "reason"
)

// confirmationVoidReason returns why the event must not be applied to the live epoch group, or confirmationNotVoid when it counts.
// Members in skipAddrs (in maintenance or under a PoC challenge) are left out, because the event does not judge them.
// The others are judged by their measured nodes only: preserved nodes pass even when the event fails for everyone.
func (am AppModule) confirmationVoidReason(
	ctx context.Context,
	measured, preserved, totalExpected map[string]int64,
	skipAddrs map[string]struct{},
) (string, error) {
	params, err := am.keeper.GetParams(ctx)
	if err != nil {
		return confirmationNotVoid, fmt.Errorf("get params: %w", err)
	}
	rootGroup, liveMembers, err := am.keeper.GetRootGroupDataWithLiveMembers(ctx)
	if err != nil {
		return confirmationNotVoid, fmt.Errorf("get live epoch group members: %w", err)
	}

	hasWeightToMeasure, hasAcceptedWeight, hasPassingMember := false, false, false
	for _, member := range rootGroup.ValidationWeights {
		if member == nil || !liveMembers[member.MemberAddress] {
			continue
		}
		address := member.MemberAddress
		if _, isSkipped := skipAddrs[address]; isSkipped {
			continue
		}
		weightToMeasure := totalExpected[address] - preserved[address]
		if weightToMeasure <= 0 {
			continue
		}
		hasWeightToMeasure = true
		if measured[address] > 0 {
			hasAcceptedWeight = true
		}
		stats := &types.CurrentEpochStats{ConfirmationPoCRatio: computeRatio(measured[address], weightToMeasure)}
		if calculations.ConfirmationPoCStatus(stats, params.ConfirmationPocParams) != calculations.Fail {
			hasPassingMember = true
		}
	}

	switch {
	case hasWeightToMeasure && !hasAcceptedWeight:
		return confirmationVoidNoAcceptedWeight, nil
	case hasWeightToMeasure && !hasPassingMember:
		return confirmationVoidNoPassingMember, nil
	default:
		return confirmationNotVoid, nil
	}
}

func (am AppModule) reportVoidConfirmation(ctx context.Context, event *types.ConfirmationPoCEvent, reason string) {
	am.LogError("evaluateConfirmation: event is void, members and confirmation weights stay unchanged", types.PoC,
		"epochIndex", event.EpochIndex,
		"eventSequence", event.EventSequence,
		"triggerHeight", event.TriggerHeight,
		"reason", reason)
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent(
		confirmationVoidedEventType,
		sdk.NewAttribute("epoch", fmt.Sprintf("%d", event.EpochIndex)),
		sdk.NewAttribute("event_sequence", fmt.Sprintf("%d", event.EventSequence)),
		sdk.NewAttribute("trigger_height", fmt.Sprintf("%d", event.TriggerHeight)),
		sdk.NewAttribute(confirmationVoidedReasonAttribute, reason),
	))
}
