package loadtest

import (
	"context"
	"errors"

	"devshard/testenv/gatewayphase"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// Each step uses the runner's detached cleanup on failure or cancellation.
// The host runtime stays alive: only ML inference is interrupted.
func pocWindowSteps(event plannedEvent, mocks mockControl) (eventStep, eventStep) {
	apply := func(ctx context.Context) error {
		anchor, err := mocks.ChainBlockHeight(ctx)
		if err != nil {
			return err
		}
		snapshot := &inferencetypes.PreservedNodesSnapshot{EpisodeAnchorHeight: anchor}
		for _, model := range event.pocModels {
			group := &inferencetypes.ModelPreservedNodes{ModelId: model}
			for _, participant := range event.pocPreserved {
				group.Participants = append(group.Participants, &inferencetypes.ParticipantPreservedNodes{
					ParticipantId: participant, NodeIds: []string{gatewayphase.ParticipantNodeID(participant)},
				})
			}
			snapshot.ModelPreservedNodes = append(snapshot.ModelPreservedNodes, group)
		}
		if err := mocks.ChainPreservedSnapshot(ctx, snapshot); err != nil {
			return err
		}

		for _, host := range event.pocHosts {
			if err := mocks.DAPIChallenge(ctx, host, true); err != nil {
				return err
			}
		}
		for _, node := range event.pocNodes {
			if err := mocks.MLFault(ctx, node, map[string]any{"abort_active": true}); err != nil {
				return err
			}
		}
		step := gatewayphase.StepJSON{EpisodeAnchorHeight: anchor, At: "0s", Phase: gatewayphase.PhasePoCGenerate,
			PreservedParticipants: event.pocPreserved, Models: event.pocModels}
		if event.Params["kind"] == "cpoc" {
			step.Phase = gatewayphase.PhaseInference
			step.ConfirmationPoCPhase = gatewayphase.ConfirmationPoCGeneration
		}
		return mocks.GatewayPhase(ctx, []gatewayphase.StepJSON{step})
	}
	revert := func(ctx context.Context) error {
		var errs []error
		phaseErr := mocks.GatewayPhase(ctx, nil)
		errs = append(errs, phaseErr)
		for _, host := range event.pocHosts {
			errs = append(errs, mocks.DAPIChallenge(ctx, host, false))
		}
		// Keep the snapshot if the phase could still be active after a failed reset.
		if phaseErr == nil {
			errs = append(errs, mocks.ChainPreservedSnapshot(ctx, nil))
		}
		return errors.Join(errs...)
	}
	return apply, revert
}
