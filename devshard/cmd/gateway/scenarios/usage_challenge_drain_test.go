package scenarios

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/types"
)

// Test flow:
//  1. Stall every executor after its receipt and take the timeout voters offline.
//  2. Pass the execution deadline, settle the escrow and assert the Started inferences are charged their reserved cost.
//  3. Assert none of them has a Finish, a dispute or a reported opening.
func TestUsageChallengeLeavesADrainWithoutAFinishAlone(t *testing.T) {
	spec := usageChallengeSpec(&usageScenario{})
	started := make(map[uint64]uint64)
	spec.steps = []harnessStep{
		changeParticipants{change: func(behaviour *participantBehaviour) {
			behaviour.stall = true
			behaviour.votesOffline = true
		}},
		sendRequests{promptBytes: 200, maxTokens: usageScenarioMaxTokens, count: 1, sequential: true},
		expectThat{label: "the stalled attempts have receipts and remain Started", verify: func(h *gatewayHarness) error {
			id := h.seededIDs[0]
			built, err := h.fleet.escrowFor(id)
			if err != nil {
				return err
			}
			if built.session == nil {
				return fmt.Errorf("escrow %s has no serving session for the stalled request", id)
			}
			if err := built.session.SendPendingDiff(h.t.Context()); err != nil {
				return err
			}
			for nonce, rec := range built.machine.ExportState().Inferences {
				if rec.MaxTokens == usageScenarioMaxTokens && rec.Status == types.StatusStarted {
					started[nonce] = rec.ReservedCost
				}
			}
			if len(started) == 0 {
				return errors.New("no receipted execution remained Started")
			}
			return nil
		}},
		advance{by: executionTimeoutSeconds*time.Second + time.Minute},
		driveFloor{escrowID: seededID(0)},
		advance{by: time.Minute},
		driveFloor{escrowID: seededID(0)},
		operatorDeactivates{escrowID: seededID(0)},
		expectThat{label: "the withdrawn escrow pays the drain without opening a dispute", verify: func(h *gatewayHarness) error {
			ctx := h.t.Context()
			id := h.seededIDs[0]
			gateway := h.currentGateway()
			if _, routable := gateway.Escrows().Routable(id); routable {
				return fmt.Errorf("escrow %s is routable after withdrawal", id)
			}
			if _, err := gateway.Settle(ctx, id, true); err != nil {
				return err
			}
			built, err := h.fleet.escrowFor(id)
			if err != nil {
				return err
			}
			if built.machine.Phase() != types.PhaseSettlement {
				return fmt.Errorf("escrow phase = %v, want Settlement", built.machine.Phase())
			}
			for nonce, reserved := range started {
				rec, sealed := built.machine.LookupSealedInference(nonce)
				if !sealed || rec.Status != types.StatusFinished || rec.ActualCost != reserved {
					return fmt.Errorf("drained inference %d = %+v, sealed = %v, want Finished at reserved cost %d", nonce, rec, sealed, reserved)
				}
			}
			diffs, err := built.store.GetDiffs(id, 1, built.machine.LatestNonce())
			if err != nil {
				return err
			}
			for _, diff := range diffs {
				for _, tx := range diff.Txs {
					if finish := tx.GetFinishInference(); finish != nil {
						if _, drained := started[finish.InferenceId]; drained {
							return fmt.Errorf("drained inference %d applied a Finish at nonce %d", finish.InferenceId, diff.Nonce)
						}
					}
					if open := tx.GetUsageChallenge(); open != nil {
						if _, drained := started[open.InferenceId]; drained {
							return fmt.Errorf("drained inference %d opened a dispute at nonce %d", open.InferenceId, diff.Nonce)
						}
					}
				}
			}
			gateway.Journal().Flush()
			for _, event := range h.logged.All()[h.logStart:] {
				if event.Msg != "usage challenge opening" || logcapture.Field(event, logkey.Escrow) != id {
					continue
				}
				if nonce, ok := logcapture.Field(event, logkey.Nonce).(uint64); ok {
					if _, drained := started[nonce]; drained {
						return fmt.Errorf("drained inference %d reported a dispute opening: %v", nonce, event.Fields)
					}
				}
			}
			return nil
		}},
	}
	runSteps(t, spec)
}
