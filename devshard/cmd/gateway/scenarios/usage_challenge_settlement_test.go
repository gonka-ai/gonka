package scenarios

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/escrow"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/state"
	"devshard/types"
)

// Test flow:
//  1. Open a dispute, park the busy escrow for settlement and restart the gateway.
//  2. Enable automatic settlement while every verifier stays silent, and assert it waits while its passes fail.
//  3. Pass the retry window and assert one settlement broadcast, one call per verifier in each pass and full payment for the Finish.
func TestAutomaticSettlementAfterRestartPaysOnceASilentGroupRunsOutOfRetries(t *testing.T) {
	// One pass at start, then one per tick until a minute has gone by since the first failure.
	const retryWindow, passes = 4 * escrow.TickInterval, 5
	usage := &usageScenario{}
	spec, fixture := admittedSilentUsageSettlement(usage, 1)
	withdraw := slices.IndexFunc(spec.steps, func(step harnessStep) bool {
		_, deactivates := step.(operatorDeactivates)
		return deactivates
	})
	require.NotEqual(t, -1, withdraw)
	spec.steps[withdraw] = expectThat{label: "park the busy escrow before restart", verify: func(h *gatewayHarness) error {
		gateway := h.currentGateway()
		id := h.seededIDs[0]
		_, release, held := gateway.Escrows().HoldForVote(id)
		require.True(h.t, held)
		defer release()
		_, err := gateway.Manager().Settle(h.t.Context(), id, false)
		require.ErrorIs(h.t, err, escrow.ErrDevshardBusy)
		row, found := seededRowOf(h)
		require.True(h.t, found && !row.Active && row.SettlementPending)
		return nil
	}}
	spec.steps = append(spec.steps,
		expectThat{label: "enable automatic settlement on the recovered gateway", verify: func(h *gatewayHarness) error {
			row, found := seededRowOf(h)
			require.True(h.t, found && !row.Active && row.SettlementPending)
			manager := h.currentGateway().Manager()
			manager.Stop()
			h.reconfigure(func(c *config.Config) { c.Rotation.SettlementEnabled = true })
			manager.Start(context.Background())
			return nil
		}},
		advance{by: retryWindow - time.Second},
		expectThat{label: "the escrow waits while its settlement passes still fail", verify: func(h *gatewayHarness) error {
			require.Zero(h.t, h.chain.broadcastCount(operationBroadcastSettle))
			require.Len(h.t, usage.trace()[fixture.checkStart:], (passes-1)*(spec.groupSize-1))
			return nil
		}},
		advance{by: 2 * time.Second},
		expectThat{label: "the last pass settled the escrow and paid the Finish", verify: func(h *gatewayHarness) error {
			require.Equal(h.t, 1, h.chain.broadcastCount(operationBroadcastSettle))
			_, registered := seededRowOf(h)
			require.False(h.t, registered)
			asked := map[string]int{}
			for _, call := range usage.trace()[fixture.checkStart:] {
				require.Positive(h.t, fixture.costs[call.inferenceID])
				asked[call.address]++
			}
			require.Len(h.t, asked, spec.groupSize-1)
			for address, calls := range asked {
				require.Equal(h.t, passes, calls, "calls to %s", address)
			}
			return fixture.checkPaid(h)
		}},
		escrowIdle("automatic settlement released the usage hold"),
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Force settlement of a disputed escrow and block its verifier RPC.
//  2. Assert another escrow still serves a request, and the escrow list and the schedule still answer.
//  3. Cancel the settlement and assert a retry on the same session settles the escrow.
func TestForceSettlementBlockedOnAVerifierHoldsOnlyItsOwnEscrow(t *testing.T) {
	const adminKey = "usage-scenario-admin"
	watch, timedOut, stopWatch := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-watch:
		case <-stopWatch:
			return
		}
		// A mutex blocked inside synctest cannot be timed out by its virtual clock.
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
			close(timedOut)
		case <-stopWatch:
		}
	}()
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	other := spec.model
	other.id += "-other"
	spec.otherModels = append(spec.otherModels, other)
	spec.seeded = append(spec.seeded, seededEscrow{amount: other.amount, role: "regular", model: other.id})
	spec.environment["DEVSHARD_ADMIN_API_KEY"] = adminKey
	var releaseClaim func()
	spec.steps = append(spec.steps,
		expectThat{label: "keep the open entry for the pre-settlement sweep", verify: func(h *gatewayHarness) error {
			nonce, _, _, err := usageRecord(h)
			if err != nil {
				return err
			}
			releaseClaim = h.currentGateway().Escrows().Schedule().Claim(h.seededIDs[0], nonce)
			h.t.Cleanup(releaseClaim)
			return nil
		}},
		advance{by: 12 * time.Minute},
		driveFloor{escrowID: seededID(0)}, // The claim also stops the poll from raising the floor.
		reconfigure{change: func(c *config.Config) { c.TimeoutSweep.BudgetPerTick = 8 }},
		expectThat{label: "only this escrow's sweep waits for the CPU RPC", verify: func(h *gatewayHarness) error {
			defer releaseClaim()
			gateway := h.currentGateway()
			mainID, otherID := h.seededIDs[0], h.seededIDs[1]
			nonce, rec, _, err := usageRecord(h)
			require.NoError(h.t, err)
			_, groupMark := state.UsageChallengeMarks(&rec, nil)
			schedule := gateway.Escrows().Schedule()
			require.GreaterOrEqual(h.t, schedule.FloorMs(mainID), groupMark)

			// Keep the drained session resident so the retry has to use the same finalizing lock.
			session, release, held := gateway.Escrows().HoldSettlement(mainID)
			require.True(h.t, held)
			defer release()
			entered := make(chan usageCheckCall, spec.groupSize)
			var block atomic.Bool
			block.Store(true)
			usage.mu.Lock()
			usage.beforeCheck = func(ctx context.Context, call usageCheckCall) error {
				if block.Load() {
					entered <- call
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}
			usage.mu.Unlock()
			ctx, cancel := context.WithTimeout(h.t.Context(), 20*time.Second)
			defer cancel()
			first := make(chan error, 1)
			close(watch)
			go func() {
				_, err := gateway.Settle(ctx, mainID, true)
				first <- err
			}()
			select {
			case call := <-entered:
				require.Equal(h.t, nonce, call.inferenceID)
			case err := <-first:
				h.t.Fatalf("settlement returned before the blocked CPU RPC: %v", err)
			case <-ctx.Done():
				h.t.Fatal("the CPU RPC did not enter the pre-settlement sweep")
			case <-timedOut:
				h.t.Fatal("the CPU RPC did not enter the pre-settlement sweep")
			}

			starts := h.fleet.inferencesStartedOn(otherID)
			statuses := len(h.answeredStatuses())
			answered := make(chan struct{})
			go func() {
				h.sendRequest(other.id, 200, 32, true)
				close(answered)
			}()
			listed := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				req := httptest.NewRequest(http.MethodGet, "/v1/admin/devshards", nil)
				req.Header.Set("Authorization", "Bearer "+adminKey)
				resp := httptest.NewRecorder()
				gateway.Handler().ServeHTTP(resp, req)
				listed <- resp
			}()
			floor := make(chan int64, 1)
			go func() { floor <- schedule.FloorMs(otherID) }()
			select {
			case <-answered:
			case <-timedOut:
				h.t.Fatal("the other escrow's request waited for the blocked CPU RPC")
			}
			gotStatuses := h.answeredStatuses()
			require.Len(h.t, gotStatuses, statuses+1)
			require.Equal(h.t, http.StatusOK, gotStatuses[statuses])
			require.Greater(h.t, h.fleet.inferencesStartedOn(otherID), starts)
			select {
			case response := <-listed:
				require.Equal(h.t, http.StatusOK, response.Code, response.Body.String())
				type listedEscrow struct {
					ID string `json:"id"`
				}
				var list struct {
					Devshards []listedEscrow `json:"devshards"`
				}
				require.NoError(h.t, json.Unmarshal(response.Body.Bytes(), &list))
				require.Contains(h.t, list.Devshards, listedEscrow{ID: mainID})
				require.Contains(h.t, list.Devshards, listedEscrow{ID: otherID})
			case <-timedOut:
				h.t.Fatal("listing escrows waited for the blocked CPU RPC")
			}
			select {
			case got := <-floor:
				require.Positive(h.t, got)
			case <-timedOut:
				h.t.Fatal("reading the timeout schedule waited for the blocked CPU RPC")
			}
			require.Empty(h.t, first, "first settlement finished while the RPC was blocked")

			block.Store(false)
			cancel()
			require.ErrorIs(h.t, <-first, context.Canceled)
			same, resident := gateway.Escrows().SettlementSession(mainID)
			require.True(h.t, resident)
			require.Same(h.t, session.UserSession(), same.UserSession())

			retry, stop := context.WithTimeout(h.t.Context(), 20*time.Second)
			defer stop()
			_, err = gateway.Settle(retry, mainID, true)
			require.NoError(h.t, err, "retrying on the same draining session")
			paid, found := h.chain.escrowRecord(parseEscrowID(mainID))
			require.True(h.t, found && paid.settled)
			return nil
		}},
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Sweep a disputed escrow through a temporary session and block all but one verifier RPC.
//  2. Close the dispute with an ML verdict, leaving the answered CPU vote pending.
//  3. Let the sweep end and assert the pending batch was recorded and applied by a host before the session closed.
func TestForceSettlementSweepRecordsMLHistoryBeforeItClosesTheSession(t *testing.T) {
	usage := &usageScenario{}
	spec, fixture := admittedSilentUsageSettlement(usage, 1)
	spec.steps = append(spec.steps, expectThat{label: "the temporary sweep session flushes its pending ML history before close", verify: func(h *gatewayHarness) error {
		id := h.seededIDs[0]
		built, err := h.fleet.escrowFor(id)
		require.NoError(h.t, err)
		var nonce uint64
		for nonce = range fixture.costs {
			break
		}
		rec, found := built.machine.Inference(nonce)
		require.True(h.t, found)
		require.NotEmpty(h.t, rec.UsageChallengeQueue)
		responder := rec.UsageChallengeQueue[0]
		slot := slices.IndexFunc(built.group, func(s types.SlotAssignment) bool {
			return s.ValidatorAddress == responder
		})
		require.NotEqual(h.t, -1, slot)

		entered := make(chan usageCheckCall, spec.groupSize)
		release := make(chan struct{})
		finishChecks := sync.OnceFunc(func() { close(release) })
		defer finishChecks()
		usage.answerChecks(usageCheckViolation, responder)
		usage.mu.Lock()
		usage.beforeCheck = func(ctx context.Context, call usageCheckCall) error {
			if call.address == responder {
				return nil
			}
			entered <- call
			<-ctx.Done()
			<-release
			return ctx.Err()
		}
		usage.mu.Unlock()
		ctx, cancel := context.WithTimeout(h.t.Context(), 20*time.Second)
		defer cancel()
		swept := make(chan error, 1)
		go func() {
			_, _, _, err := h.currentGateway().Escrows().SweepBeforeFinalize(ctx, id, 8)
			swept <- err
		}()
		select {
		case call := <-entered:
			require.Equal(h.t, nonce, call.inferenceID)
		case err := <-swept:
			h.t.Fatalf("the temporary sweep returned before an RPC blocked: %v", err)
		case <-ctx.Done():
			h.t.Fatal("the temporary sweep did not start a CPU RPC")
		}
		synctest.Wait()
		h.fleet.escrowsMu.Lock()
		session, machine, open := built.session, built.machine, built.open
		h.fleet.escrowsMu.Unlock()
		require.True(h.t, open)
		require.False(h.t, h.currentGateway().Escrows().HoldsSession(id))
		require.Empty(h.t, swept)

		var historyAppliedWhileOpen []bool
		session.SetDiffObserver(func(diff types.Diff) {
			for _, tx := range diff.Txs {
				if batch := tx.GetUsageChallengeVotes(); batch.GetClosedByMl() && batch.GetInferenceId() == nonce {
					h.fleet.escrowsMu.Lock()
					stillOpen := built.open && built.session == session
					h.fleet.escrowsMu.Unlock()
					historyAppliedWhileOpen = append(historyAppliedWhileOpen, stillOpen)
				}
			}
		})
		ml := &types.MsgValidation{
			InferenceId: nonce, ValidatorSlot: uint32(slot), Valid: true, EscrowId: id,
		}
		ml.ProposerSig = testutil.SignProposerTx(h.t, h.fleet.signers[responder], ml)
		built.hosts[slot].AddTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: ml}})
		response, err := built.clients[slot].Send(ctx, host.HostRequest{Nonce: session.Nonce()}, nil, nil)
		require.NoError(h.t, err)
		require.NoError(h.t, session.ProcessResponse(slot, response, nonce))
		require.NoError(h.t, session.SendPendingDiff(ctx))
		closed, found := machine.Inference(nonce)
		require.True(h.t, found)
		require.Equal(h.t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML, closed.UsageChallengeClosure)
		var pending *types.MsgUsageChallengeVotes
		for _, tx := range session.PendingTxs() {
			if batch := tx.GetUsageChallengeVotes(); batch.GetClosedByMl() && batch.GetInferenceId() == nonce {
				pending = batch
			}
		}
		require.Len(h.t, pending.GetVotes(), 1)
		require.EqualValues(h.t, slot, pending.GetVotes()[0].GetVoterSlot())
		mlNonce := session.Nonce()

		finishChecks()
		select {
		case err := <-swept:
			require.NoError(h.t, err)
		case <-ctx.Done():
			h.t.Fatal("the temporary sweep did not finish")
		}
		h.fleet.escrowsMu.Lock()
		open = built.open
		h.fleet.escrowsMu.Unlock()
		require.False(h.t, open)
		require.Equal(h.t, []bool{true}, historyAppliedWhileOpen)
		diffNonce := mlNonce + 1
		diffs, err := built.store.GetDiffs(id, diffNonce, diffNonce)
		require.NoError(h.t, err)
		require.Len(h.t, diffs, 1)
		require.True(h.t, slices.ContainsFunc(diffs[0].Txs, func(tx *types.DevshardTx) bool {
			return proto.Equal(pending, tx.GetUsageChallengeVotes())
		}), "the recorded history differs from the pending batch")
		require.True(h.t, slices.ContainsFunc(built.hosts, func(replica *host.Host) bool {
			_, rec, live := replica.SnapshotForTimeout(nonce)
			return live && rec.UsageChallengeClosure == types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML_HISTORY_RECORDED
		}), "no host applied the history diff")
		closed, found = machine.Inference(nonce)
		require.True(h.t, found)
		require.Equal(h.t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML_HISTORY_RECORDED, closed.UsageChallengeClosure)
		return nil
	}})
	runSteps(t, spec)
}
