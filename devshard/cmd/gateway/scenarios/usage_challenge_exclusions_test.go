package scenarios

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"devshard"
	"devshard/cmd/gateway/chain"
	"devshard/host"
	"devshard/transport"
	"devshard/types"
)

type usageInterruptedExecution struct {
	host *host.Host
	job  *devshard.ExecuteRequest
}

type usageInterruptedStream struct {
	started chan usageInterruptedExecution
	end     chan struct{}
}

func (stream *usageInterruptedStream) interrupt(ctx context.Context, node *host.Host, job *devshard.ExecuteRequest) error {
	select {
	case stream.started <- usageInterruptedExecution{host: node, job: job}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-stream.end:
		return transport.ErrSSEStreamTruncated
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Test flow:
//  1. Deliver the receipt, hold the stream empty and, in two cases, start PoC generation.
//  2. Cut the stream, then let the host finish and publish its Finish through catch-up.
//  3. Assert the Finish is paid in every case and only the cut without PoC opens a dispute.
func TestUsageChallengeSkipsAStreamCutDuringPoC(t *testing.T) {
	t.Run("no phase change", func(t *testing.T) { checkUsageChallengeAfterStreamCut(t, usageStreamCut{}) })
	t.Run("epoch PoC generation", func(t *testing.T) {
		checkUsageChallengeAfterStreamCut(t, usageStreamCut{enterPoC: (*fakeChain).startPoC})
	})
	t.Run("confirmation PoC generation", func(t *testing.T) {
		checkUsageChallengeAfterStreamCut(t, usageStreamCut{enterPoC: func(c *fakeChain) { c.setConfirmationPoC(true) }})
	})
}

// Test flow:
//  1. Cut an empty stream outside PoC and let the host publish a Finish that declares zero output tokens.
//  2. Assert no dispute opens before the gateway has read the phase twice more.
//  3. Assert the dispute then opens only when the executor is not generating for an open PoC challenge.
func TestUsageChallengeChecksPoCBeforeDisputingAnEmptyZeroTokenFinish(t *testing.T) {
	t.Run("executor is free", func(t *testing.T) {
		checkUsageChallengeAfterStreamCut(t, usageStreamCut{noOutputTokens: true})
	})
	t.Run("executor answers a PoC challenge", func(t *testing.T) {
		checkUsageChallengeAfterStreamCut(t, usageStreamCut{noOutputTokens: true, challengeExecutor: true})
	})
}

type usageStreamCut struct {
	enterPoC          func(*fakeChain)
	noOutputTokens    bool
	challengeExecutor bool
}

func checkUsageChallengeAfterStreamCut(t *testing.T, cut usageStreamCut) {
	t.Helper()
	enterPoC := cut.enterPoC
	stream := &usageInterruptedStream{}
	spec := usageChallengeSpec(&usageScenario{interruptedStream: stream, noOutputTokens: cut.noOutputTokens})
	spec.environment["GATEWAY_ENGINE_MAX_ATTEMPTS_PER_REQUEST"] = "1"
	spec.environment["GATEWAY_ENGINE_MAX_STARTED_ATTEMPTS_PER_REQUEST"] = "1"
	spec.environment["GATEWAY_ENGINE_FIRST_TOKEN_FLOOR_MS"] = "30000"
	spec.environment["GATEWAY_ENGINE_HEDGE_FIRST_TOKEN_FLOOR_MS"] = "0"
	spec.steps = []harnessStep{
		expectThat{label: "pair a late Finish with an empty interrupted attempt", verify: func(h *gatewayHarness) error {
			stream.started = make(chan usageInterruptedExecution, 1)
			stream.end = make(chan struct{})
			endStream := sync.OnceFunc(func() { close(stream.end) })
			ctx, cancel := context.WithTimeout(h.t.Context(), time.Minute)
			defer cancel()
			defer endStream()
			escrowID := h.seededIDs[0]
			built, err := h.fleet.escrowFor(escrowID)
			if err != nil {
				return err
			}
			observer := h.currentGateway().Observer()
			if observer.Snapshot().PoCGenerating() {
				return fmt.Errorf("PoC was already generating before dispatch on %s", escrowID)
			}
			h.sendRequest(spec.model.id, 200, usageScenarioMaxTokens, false)
			var pending usageInterruptedExecution
			select {
			case pending = <-stream.started:
			case <-ctx.Done():
				return fmt.Errorf("request did not reach the host: %w", ctx.Err())
			}
			nonce := pending.job.InferenceID
			if err := built.session.DrainUnpinnedPending(ctx); err != nil {
				return err
			}
			started, live := built.machine.Inference(nonce)
			if !live || started.Status != types.StatusStarted || built.session.IsNonceFinished(nonce) {
				return fmt.Errorf("nonce %d before the interruption = %+v, want applied receipt without a Finish", nonce, started)
			}
			before := built.machine.ExportState().HostStats[started.ExecutorSlot]
			if cut.challengeExecutor {
				h.chain.challengeInPoC(built.machine.SlotAddress(started.ExecutorSlot))
			}
			if enterPoC != nil {
				seen := make(chan struct{}, 1)
				unsubscribe := observer.Subscribe(func(snapshot chain.PhaseSnapshot) {
					if snapshot.PoCGenerating() {
						select {
						case seen <- struct{}{}:
						default:
						}
					}
				})
				defer unsubscribe()
				enterPoC(h.chain)
				select {
				case <-seen:
				case <-ctx.Done():
					return fmt.Errorf("gateway did not observe PoC generation: %w", ctx.Err())
				}
			}
			if len(h.answeredStatuses()) != 0 {
				return fmt.Errorf("the request completed before the stream broke: %v", h.answeredStatuses())
			}
			endStream()
			synctest.Wait()
			if len(h.answeredStatuses()) != 1 || built.session.IsNonceFinished(nonce) {
				return fmt.Errorf("interrupted nonce %d has statuses %v or already has a Finish", nonce, h.answeredStatuses())
			}

			// The receipt survived the stream. Let the host now publish a signed Finish through catch-up.
			result, err := pending.host.RunExecution(ctx, pending.job)
			if err != nil {
				return err
			}
			if err := built.session.SyncHosts(ctx); err != nil {
				return err
			}
			if cut.noOutputTokens {
				if early, live := built.machine.Inference(nonce); !live || early.UsageChallenged {
					return fmt.Errorf("nonce %d = %+v before the PoC check, want a Finish without a dispute", nonce, early)
				}
				time.Sleep(3 * chain.DefaultObserverPollInterval)
				synctest.Wait()
				if err := built.session.SyncHosts(ctx); err != nil {
					return err
				}
			}
			record, live := built.machine.Inference(nonce)
			wantCost := min(started.ReservedCost, (result.InputTokens+result.OutputTokens)*h.chain.shape.params.TokenPrice)
			wantDispute := enterPoC == nil && !cut.challengeExecutor
			if !live || record.Status != types.StatusFinished || record.ActualCost != wantCost ||
				record.UsageChallenged != wantDispute || wantDispute &&
				record.UsageChallengeReason != types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM {
				return fmt.Errorf("after the late Finish, nonce %d = %+v, want Finished at %d with dispute = %t", nonce, record, wantCost, wantDispute)
			}
			after := built.machine.ExportState().HostStats[record.ExecutorSlot]
			if after.Cost != before.Cost+wantCost || after.Finished != before.Finished+1 {
				return fmt.Errorf("slot %d moved from %+v to %+v, want one Finish paid at %d", record.ExecutorSlot, before, after, wantCost)
			}
			diffs, err := built.store.GetDiffs(escrowID, nonce, built.session.Nonce())
			if err != nil {
				return err
			}
			finishes, disputes := 0, 0
			for _, diff := range diffs {
				for _, tx := range diff.Txs {
					if finish := tx.GetFinishInference(); finish != nil && finish.InferenceId == nonce && len(finish.ProposerSig) != 0 {
						finishes++
					}
					if open := tx.GetUsageChallenge(); open != nil && open.InferenceId == nonce {
						disputes++
					}
				}
			}
			if finishes != 1 || (wantDispute && disputes != 1) || (!wantDispute && disputes != 0) {
				return fmt.Errorf("nonce %d has %d signed Finishes and %d openings, want one Finish and dispute = %t", nonce, finishes, disputes, wantDispute)
			}
			return nil
		}},
	}
	runSteps(t, spec)
}
