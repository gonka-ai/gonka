package scenarios

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/signing"
	"devshard/storage"
	"devshard/types"
	"devshard/user"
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
		// The drain reads its clock some blocks behind the floor, so the floor rises twice past the deadline.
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

// Test flow:
//  1. Open a dispute and copy the escrow's diffs into a store that has no snapshot.
//  2. Recover a session from that store.
//  3. Assert the recovered dispute, nonce and state root equal the live ones.
func TestUsageChallengeJournalReplayHasTheLiveRoot(t *testing.T) {
	spec := usageChallengeSpec(&usageScenario{})
	spec.steps = append(spec.steps,
		expectThat{label: "recovery applies the disputed journal to the live state root", verify: func(h *gatewayHarness) error {
			id := h.seededIDs[0]
			inferenceID, live, machine, err := usageRecord(h)
			if err != nil {
				return err
			}
			built, err := h.fleet.escrowFor(id)
			if err != nil {
				return err
			}
			meta, err := built.store.GetSessionMeta(id)
			if err != nil {
				return err
			}
			journal := storage.NewMemory()
			if err := journal.CreateSession(storage.CreateSessionParams{
				EscrowID: id, Version: meta.Version, EpochID: meta.EpochID, CreatorAddr: meta.CreatorAddr,
				Config: meta.Config, Group: meta.Group, InitialBalance: meta.InitialBalance,
			}); err != nil {
				return err
			}
			var openings int
			if err := storage.ReadDiffPages(built.store, id, 1, meta.LatestNonce, func(page []types.DiffRecord) error {
				for _, diff := range page {
					for _, tx := range diff.Txs {
						if open := tx.GetUsageChallenge(); open != nil && open.InferenceId == inferenceID {
							openings++
						}
					}
				}
				return journal.AppendDiffBatch(h.t.Context(), id, page)
			}); err != nil {
				return err
			}
			if openings != 1 {
				return fmt.Errorf("persisted openings for inference %d = %d, want one", inferenceID, openings)
			}

			// A store containing only the diff journal forces recovery to apply the opening.
			session, recovered, err := user.RecoverSession(journal, h.fleet.creator, signing.NewSecp256k1Verifier(),
				id, meta.Version, built.group, built.clients)
			if err != nil {
				return err
			}
			defer session.Close()
			got, present := recovered.Inference(inferenceID)
			if !present || !got.UsageChallenged || got.UsageChallengeClosure != live.UsageChallengeClosure {
				return fmt.Errorf("recovered dispute %d = %+v, want the live open dispute", inferenceID, got)
			}
			if session.Nonce() != machine.LatestNonce() {
				return fmt.Errorf("recovered nonce = %d, live nonce = %d", session.Nonce(), machine.LatestNonce())
			}
			liveRoot, err := machine.ComputeStateRoot()
			if err != nil {
				return err
			}
			recoveredRoot, err := recovered.ComputeStateRoot()
			if err != nil {
				return err
			}
			if len(liveRoot) == 0 || !bytes.Equal(liveRoot, recoveredRoot) {
				return fmt.Errorf("recovered root = %x, live root = %x", recoveredRoot, liveRoot)
			}
			return nil
		}},
	)
	runSteps(t, spec)
}
