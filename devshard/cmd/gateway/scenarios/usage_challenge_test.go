package scenarios

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"devshard"
	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/app"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/escrow"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/gatewayprotocol/streamevidence"
	"devshard/heightsync"
	"devshard/host"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

type usageCheckMode uint8

const (
	usageCheckSilent usageCheckMode = iota
	usageCheckViolation
	usageCheckWaitForSeal
	usageScenarioMaxTokens = 64
)

type usageScenario struct {
	sealDuringPoll         bool
	finishBeforeStreamEnds bool
	assignedValid          bool
	onStreamNonce          func(uint64)
	interruptedStream      *usageInterruptedStream
	noOutputTokens         bool
	mu                     sync.Mutex
	mode                   usageCheckMode
	responder              string
	calls                  []usageCheckCall
	streamNonce            uint64
	beforeCheck            func(context.Context, usageCheckCall) error
	replay                 *usageReplayRace
}

const (
	usageReplayMaxTokens = 65
	usageReplayTokens    = 7
)

type usageReplayAttempt struct {
	order int
	nonce uint64
	at    time.Time
}

type usageReplayRace struct {
	attempts                      atomic.Int32
	started                       chan usageReplayAttempt
	original, backup, replacement chan struct{}
	body, bodyHash, servedHash    []byte
}

func (r *usageReplayRace) awaitRelease(ctx context.Context, order int, nonce uint64) error {
	var release <-chan struct{}
	switch order {
	case 1:
		release = r.original
	case 2:
		release = r.backup
	case 3:
		release = r.replacement
	default:
		return nil
	}
	r.started <- usageReplayAttempt{order: order, nonce: nonce, at: time.Now()}
	select {
	case <-release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*usageReplayRace) write(stream io.Writer, order int) {
	if order == 1 {
		writeDisputedScenarioStream(stream, false)
		return
	}
	fmt.Fprint(stream, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
	fmt.Fprint(stream, "data: {\"choices\":[{\"delta\":{\"content\":\"stub\"},\"finish_reason\":\"stop\"}]}\n\n")
	fmt.Fprintf(stream, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\n", usageReplayTokens, usageReplayTokens+3)
	fmt.Fprint(stream, "data: [DONE]\n\n")
}

type usageCheckCall struct {
	inferenceID uint64
	address     string
	at          time.Time
}

func (u *usageScenario) beginCheck(call usageCheckCall) (usageCheckMode, func(context.Context, usageCheckCall) error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, call)
	if u.responder != "" && call.address != u.responder {
		return usageCheckSilent, u.beforeCheck
	}
	return u.mode, u.beforeCheck
}

func (u *usageScenario) trace() []usageCheckCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]usageCheckCall(nil), u.calls...)
}

func (u *usageScenario) answerChecks(mode usageCheckMode, responder string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.mode = mode
	u.responder = responder
}

func (u *usageScenario) recordStreamNonce(id uint64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.streamNonce = id
	if u.onStreamNonce != nil {
		u.onStreamNonce(id)
	}
}

func (u *usageScenario) streamedNonce() uint64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.streamNonce
}

type usageSessionStore struct {
	*storage.Memory
	closeSession func()
}

func (s *usageSessionStore) Close() error {
	if s.closeSession != nil {
		s.closeSession()
	}
	return s.Memory.Close()
}

type usageScenarioValidator struct{ valid bool }

func (usageScenarioValidator) Validate(context.Context, devshard.ValidateRequest) (*devshard.ValidateResult, error) {
	return nil, devshard.ErrValidationDeferred
}

func (v usageScenarioValidator) CheckUsageChallenge(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
	if v.valid {
		return devshard.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID}, nil
	}
	return devshard.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD,
	}, nil
}

func (c *fleetClient) VerifyUsageChallenge(ctx context.Context, id uint64, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	if c.gatewayExited() {
		return nil, errGatewayExited
	}
	u := c.fleet.usageChallenge
	if u == nil {
		return nil, errReasonNotModelled
	}
	call := usageCheckCall{inferenceID: id, address: c.address, at: time.Now()}
	mode, beforeCheck := u.beginCheck(call)
	if beforeCheck != nil {
		if err := beforeCheck(ctx, call); err != nil {
			return nil, err
		}
	}
	if mode == usageCheckSilent {
		return nil, context.DeadlineExceeded
	}
	c.escrow.diffs.record(diffs)
	vote, err := c.inner.Host.VerifyUsageChallenge(ctx, id, diffs, failures)
	if mode == usageCheckWaitForSeal && vote != nil && err == nil {
		_, rec, found := c.inner.Host.SnapshotForTimeout(id)
		if found && rec.UsageChallengeGroupAdmittedAtMs > 0 {
			<-ctx.Done()
		}
	}
	return vote, err
}

func writeDisputedScenarioStream(stream io.Writer, hang bool) {
	fmt.Fprint(stream, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
	if hang {
		fmt.Fprint(stream, "data: {\"choices\":[{\"delta\":{\"content\":\"other\"}}]}\n\n")
		return
	}
	fmt.Fprint(stream, "data: {\"choices\":[{\"delta\":{\"content\":\"other\"},\"finish_reason\":\"stop\"}]}\n\n")
	fmt.Fprint(stream, "data: [DONE]\n\n")
}

func usageChallengeSpec(usage *usageScenario) testSpec {
	spec := plannerSpec()
	spec.model.fullContextSlots = 1
	spec.armedFloor = true
	spec.usageChallenge = usage
	spec.environment = map[string]string{
		"DEVSHARD_POC_REQUEST_MODE": "off",
		settlementEnabledEnv:        "false",
	}
	spec.steps = []harnessStep{
		sendRequests{promptBytes: 200, maxTokens: usageScenarioMaxTokens, count: 1, sequential: true},
		advance{by: time.Minute},
		expectThat{label: "the mismatched stream opened a dispute on its signed Finish", verify: func(h *gatewayHarness) error {
			_, rec, _, err := usageRecord(h)
			if err != nil {
				return err
			}
			if rec.Status != types.StatusFinished || rec.UsageChallengeClosure != 0 || rec.ActualCost == 0 {
				return fmt.Errorf("disputed record = %+v, want an open disputed Finish with a positive cost", rec)
			}
			return nil
		}},
	}
	return spec
}

// Test flow:
//  1. Cache a replacement while the original Finish is outstanding.
//  2. Deliver the original Finish and verify replay still serves the replacement.
func TestUsageChallengeCacheReplaysTheReplacementWhileTheOriginalFinishIsLate(t *testing.T) {
	replay := &usageReplayRace{}
	var wire strings.Builder
	replay.write(&wire, 3)
	body, err := streamevidence.Payload(streamevidence.DataLines([]byte(wire.String())))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	replay.body, replay.bodyHash = body, sum[:]
	replay.servedHash, err = stub.HashServedView(body)
	if err != nil {
		t.Fatal(err)
	}
	spec := usageChallengeSpec(&usageScenario{replay: replay})
	spec.steps = []harnessStep{
		reconfigure{change: func(c *config.Config) {
			c.Engine.MaxAttemptsPerRequest = 2
			c.Engine.MaxStartedAttemptsPerRequest = 3
			c.Engine.ReceiptTimeoutMS = 5_000
			c.Engine.FirstTokenFloorMS = 7_000
			c.Engine.InterChunkStallMS = 10_000
			c.Engine.LoserGraceMS = 10_000
		}},
		expectThat{label: "cache the replacement, land the unreceipted original, and keep each charge and timing with its nonce", verify: func(h *gatewayHarness) error {
			ctx, cancel := context.WithTimeout(h.t.Context(), 2*time.Minute)
			defer cancel()
			id := h.seededIDs[0]
			gateway := h.currentGateway()
			replay.started = make(chan usageReplayAttempt, 3)
			replay.original, replay.backup, replay.replacement = make(chan struct{}), make(chan struct{}), make(chan struct{})
			releaseOriginal := sync.OnceFunc(func() { close(replay.original) })
			releaseBackup := sync.OnceFunc(func() { close(replay.backup) })
			releaseReplacement := sync.OnceFunc(func() { close(replay.replacement) })
			defer releaseOriginal()
			defer releaseBackup()
			defer releaseReplacement()
			send := func() *httptest.ResponseRecorder {
				body := strings.Replace(repeatedRequestBody, "\"max_tokens\":64", fmt.Sprintf("\"max_tokens\":%d", usageReplayMaxTokens), 1)
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/devshard/"+id+"/v1/chat/completions", strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				gateway.Handler().ServeHTTP(response, request)
				return response
			}
			timings := func() map[uint32]accounting.ResponseTiming {
				gateway.Journal().Flush()
				result := make(map[uint32]accounting.ResponseTiming)
				for _, row := range gateway.Nonces().Book().Query(accounting.QueryFilter{EscrowIDs: []string{id}}) {
					for _, slot := range row.Slots {
						result[slot.SlotID] = slot.ResponseTiming
					}
				}
				return result
			}
			initial := timings()
			responses := make(chan *httptest.ResponseRecorder, 1)
			h.requests.Go(func() { responses <- send() })
			var nonces [3]uint64
			var firstDispatch, replacementDispatch time.Time
			for index := range nonces {
				select {
				case attempt := <-replay.started:
					if attempt.order != index+1 || attempt.nonce == 0 || (index > 0 && attempt.nonce <= nonces[index-1]) {
						return fmt.Errorf("attempt %d reached transport as %+v after nonces %v", index+1, attempt, nonces)
					}
					nonces[index] = attempt.nonce
					if index == 0 {
						firstDispatch = attempt.at
					}
					if index == 2 {
						replacementDispatch = attempt.at
						if gap := replacementDispatch.Sub(firstDispatch); gap < 15*time.Second {
							return fmt.Errorf("replacement dispatched %s after the primary, before its write-off", gap)
						}
					}
				case <-ctx.Done():
					return fmt.Errorf("attempt %d was not admitted: %w", index+1, ctx.Err())
				}
			}
			advance{by: time.Second}.apply(h)
			wantResponseMS := uint64(time.Since(replacementDispatch).Milliseconds())
			releaseReplacement()
			var first *httptest.ResponseRecorder
			select {
			case first = <-responses:
			case <-ctx.Done():
				return errors.New("replacement did not answer the original request")
			}
			if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "stub") {
				return fmt.Errorf("replacement response = %d %q", first.Code, first.Body)
			}
			built, err := h.fleet.escrowFor(id)
			if err != nil {
				return err
			}
			checkCached := func(wantHits float64) error {
				balances := built.machine.SnapshotStateNoInferences().HostStats
				cached := send()
				if cached.Code != first.Code || cached.Body.String() != first.Body.String() {
					return fmt.Errorf("cached response = %d %q, want %d %q", cached.Code, cached.Body, first.Code, first.Body)
				}
				hits, err := cacheHits(h)
				if err != nil {
					return err
				}
				if hits != wantHits || replay.attempts.Load() != 3 {
					return fmt.Errorf("cache hits = %v, attempts = %d, want %v and 3", hits, replay.attempts.Load(), wantHits)
				}
				for slot, after := range built.machine.SnapshotStateNoInferences().HostStats {
					before := balances[slot]
					if before == nil || before.Assigned != after.Assigned || before.Cost != after.Cost {
						return fmt.Errorf("cached replay changed assigned work or cost on slot %d", slot)
					}
				}
				return nil
			}
			if built.session.IsNonceCanonicalFinished(nonces[0]) {
				return errors.New("the original Finish landed before the cached replay")
			}
			if err := checkCached(1); err != nil {
				return err
			}
			releaseOriginal()
			releaseBackup()
			synctest.Wait()
			if err := built.session.DrainUnpinnedPending(ctx); err != nil {
				return err
			}
			advance{by: 11 * time.Second}.apply(h)
			synctest.Wait()
			snapshot := built.machine.ExportState()
			for _, nonce := range nonces {
				record := snapshot.Inferences[nonce]
				if record == nil || record.Status != types.StatusFinished || record.ActualCost == 0 || record.UsageChallenged {
					return fmt.Errorf("nonce %d = %+v, want a paid Finished without a CPU opening", nonce, record)
				}
				if snapshot.HostStats[record.ExecutorSlot].Cost < record.ActualCost {
					return fmt.Errorf("nonce %d was not charged to its executor slot %d", nonce, record.ExecutorSlot)
				}
			}
			after := timings()
			winner, loser := snapshot.Inferences[nonces[2]].ExecutorSlot, snapshot.Inferences[nonces[0]].ExecutorSlot
			start, end := initial[winner], after[winner]
			if end.ResponseAttempts != start.ResponseAttempts+1 || end.ResponseOutputTokens != start.ResponseOutputTokens+usageReplayTokens ||
				end.ResponseMillisecondsTotal != start.ResponseMillisecondsTotal+wantResponseMS || initial[loser] != after[loser] {
				return fmt.Errorf("response timing before %v after %v, want one %d ms answer on replacement slot %d", initial, after, wantResponseMS, winner)
			}
			if err := checkCached(2); err != nil {
				return err
			}
			if got := timings(); !maps.Equal(got, after) {
				return fmt.Errorf("cached replay changed response timing from %v to %v", after, got)
			}
			var charge uint64
			for _, stats := range snapshot.HostStats {
				charge += stats.Cost
			}
			if _, err := gateway.Settle(ctx, id, true); err != nil {
				return err
			}
			paid, found := h.chain.escrowRecord(parseEscrowID(id))
			if !found || !paid.settled || paid.settledCosts != charge {
				return fmt.Errorf("signed settlement = %+v, want the Finished charges in total %d", paid, charge)
			}
			return nil
		}},
	}
	runSteps(t, spec)
}

func usageRecord(h *gatewayHarness) (uint64, types.InferenceRecord, *state.StateMachine, error) {
	machine, open := h.fleet.userMachine(h.seededIDs[0])
	if open {
		var disputed uint64
		var record *types.InferenceRecord
		for nonce, candidate := range machine.ExportState().Inferences {
			if !candidate.UsageChallenged {
				continue
			}
			if record != nil {
				return 0, types.InferenceRecord{}, nil, fmt.Errorf("multiple disputed inferences %d and %d", disputed, nonce)
			}
			disputed, record = nonce, candidate
		}
		if record != nil {
			if expected := h.fleet.usageChallenge.streamedNonce(); disputed != expected {
				return 0, types.InferenceRecord{}, nil, fmt.Errorf("disputed nonce = %d, want streamed nonce %d", disputed, expected)
			}
			return disputed, *record, machine, nil
		}
	}
	return 0, types.InferenceRecord{}, nil, errors.New("no live disputed inference on the seeded escrow")
}

func expectSilentUsageRounds(usage *usageScenario, first func() int) expectThat {
	return expectThat{label: "the group used three circles and the configured intervals", verify: func(h *gatewayHarness) error {
		_, record, machine, err := usageRecord(h)
		if err != nil {
			return err
		}
		group := machine.ExportState().Group
		addresses := make(map[string]bool)
		for _, slot := range group {
			addresses[slot.ValidatorAddress] = true
		}
		delete(addresses, group[record.ExecutorSlot].ValidatorAddress)
		trace := usage.trace()
		start := first()
		if start < 0 || start > len(trace) {
			return fmt.Errorf("group check trace = %+v, invalid start offset %d", trace, start)
		}
		calls := trace[start:]
		if len(calls) != 3*len(addresses) || record.UsageChallengeClosure != 0 {
			return fmt.Errorf("group check trace = %+v, closure = %v, want three groups with no signed answer", calls, record.UsageChallengeClosure)
		}
		for round := range 3 {
			group := calls[round*len(addresses) : (round+1)*len(addresses)]
			seen := make(map[string]bool)
			for _, call := range group {
				if !addresses[call.address] || seen[call.address] {
					return fmt.Errorf("round %d: unexpected verifier %s in %+v", round+1, call.address, group)
				}
				seen[call.address] = true
			}
			if round > 0 {
				delay := group[0].at.Sub(calls[(round-1)*len(addresses)].at)
				if want := time.Duration(round) * 15 * time.Second; delay != want {
					return fmt.Errorf("round %d: started after %s, want %s", round+1, delay, want)
				}
			}
		}
		return nil
	}}
}

// Test flow:
//  1. Withdraw an escrow during group polling.
//  2. Verify it stays busy through the last round.
func TestUsageChallengeKeepsTheWithdrawnEscrowBusyUntilTheLastCircle(t *testing.T) {
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	spec.steps = append(spec.steps,
		escrowHeld("CPU polling holds the seeded escrow"),
		operatorDeactivates{escrowID: seededID(0)},
		expectThat{label: "normal settlement is rejected while the withdrawn escrow still polls", verify: func(h *gatewayHarness) error {
			id := h.seededIDs[0]
			if _, err := h.currentGateway().Settle(h.t.Context(), id, false); !errors.Is(err, escrow.ErrDevshardBusy) {
				return fmt.Errorf("Settle(%s, false) = %w, want ErrDevshardBusy", id, err)
			}
			return nil
		}},
		advance{by: 12 * time.Minute},
		expectSilentUsageRounds(usage, func() int { return 3 * (spec.groupSize - 1) }),
		escrowIdle("the empty third circle releases the withdrawn escrow"),
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Advance the chain to the first urgent settlement block.
//  2. Check the challenge releases its hold.
func TestUsageChallengeHoldYieldsAtTheFirstUrgentSettlementBlock(t *testing.T) {
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	spec.epoch = lastEpochSpec().epoch
	spec.steps = append(spec.steps,
		escrowHeld("CPU polling holds the seeded escrow"),
		expectThat{label: "the first margin block forces a settlement that the previous block deferred", verify: func(h *gatewayHarness) error {
			ctx := h.t.Context()
			gateway := h.currentGateway()
			manager, observer := gateway.Manager(), gateway.Observer()
			manager.Stop()
			h.reconfigure(func(c *config.Config) {
				c.Rotation.SettlementEnabled = true
				c.TimeoutSweep.BudgetPerTick = 0
			})
			id := h.seededIDs[0]
			_, _, machine, err := usageRecord(h)
			if err != nil {
				return err
			}
			var charge uint64
			for _, stats := range machine.SnapshotStateNoInferences().HostStats {
				charge += stats.Cost
			}
			if _, err := manager.Settle(ctx, id, false); !errors.Is(err, escrow.ErrDevshardBusy) {
				return fmt.Errorf("parking busy escrow %s returned %w", id, err)
			}

			snapshot := observer.Snapshot()
			margin := snapshot.EpochSwitchBlockHeight - gateway.Config().Load().Rotation.SettleMarginBlocks
			for _, want := range []struct {
				height int64
				paid   bool
			}{{margin - 1, false}, {margin, true}} {
				h.chain.moveToHeight(want.height)
				observer.Stop()
				observer.Start(ctx)
				synctest.Wait()
				seen := observer.Snapshot()
				if seen.BlockHeight != want.height || seen.EpochSwitchBlockHeight != snapshot.EpochSwitchBlockHeight {
					return fmt.Errorf("observed height %d and switch %d, want %d and %d", seen.BlockHeight, seen.EpochSwitchBlockHeight, want.height, snapshot.EpochSwitchBlockHeight)
				}
				if !gateway.Escrows().IsBusy(id) {
					return fmt.Errorf("escrow %s lost its CPU hold before height %d was tested", id, want.height)
				}
				manager.Start(ctx)
				synctest.Wait()
				time.Sleep(escrow.TickInterval)
				synctest.Wait()
				manager.Stop()
				paid, found := h.chain.escrowRecord(parseEscrowID(id))
				if !found || paid.settled != want.paid || (want.paid && paid.settledCosts != charge) {
					return fmt.Errorf("height %d: settled %v, signed cost %d, want settled %v with cost %d if settled", want.height, paid.settled, paid.settledCosts, want.paid, charge)
				}
			}
			return nil
		}},
	)
	runStepsWith(t, spec, switchedToEpochEight)
}

// Test flow:
//  1. Restart with an open group dispute.
//  2. Check group retries begin again.
func TestUsageChallengeRestartsItsGroupCirclesFromTheOpenDispute(t *testing.T) {
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	var beforeRestart int
	spec.steps = append(spec.steps,
		advance{by: 12 * time.Minute},
		expectSilentUsageRounds(usage, func() int { return 3 * (spec.groupSize - 1) }),
		escrowIdle("the first process spent its three circles"),
		expectThat{label: "record the trace boundary before the restart", verify: func(*gatewayHarness) error {
			beforeRestart = len(usage.trace())
			return nil
		}},
		restartGateway{},
		advance{by: time.Minute},
		expectSilentUsageRounds(usage, func() int { return beforeRestart }),
		escrowIdle("the restarted process released its hold after three circles"),
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Restart while a verifier check is outstanding.
//  2. Verify cancellation and renewed polling of the open dispute.
func TestUsageChallengeRestartCancelsAnInFlightCheckAndStartsFromTheOpenDispute(t *testing.T) {
	for _, testCase := range []string{"assigned", "group", "retry"} {
		t.Run(testCase, func(t *testing.T) {
			usage := &usageScenario{}
			spec := usageChallengeSpec(usage)
			verifiers := spec.groupSize - 1
			assignedCalls := 3 * verifiers
			blockAt := map[string]int{"assigned": 1, "group": assignedCalls + 1, "retry": assignedCalls + verifiers + 1}[testCase]
			var calls atomic.Int64
			var entered, cancelled chan usageCheckCall
			var original usageCheckCall
			var beforeStop, beforeRestart, afterAssigned int
			var stopStarted time.Time
			spec.steps = append([]harnessStep{expectThat{label: "gate the selected CPU check at the transport", verify: func(*gatewayHarness) error {
				entered, cancelled = make(chan usageCheckCall, 1), make(chan usageCheckCall, 1)
				usage.mu.Lock()
				usage.beforeCheck = func(ctx context.Context, call usageCheckCall) error {
					if calls.Add(1) != int64(blockAt) {
						return nil
					}
					entered <- call
					<-ctx.Done()
					cancelled <- call
					return ctx.Err()
				}
				usage.mu.Unlock()
				return nil
			}}}, spec.steps...)
			spec.steps = append(spec.steps,
				expectThat{label: "the selected RPC has entered and still owns its hold", verify: func(h *gatewayHarness) error {
					select {
					case original = <-entered:
					case <-time.After(time.Duration(spec.groupSize) * 3 * time.Minute):
						return fmt.Errorf("%s CPU check did not reach the gate", testCase)
					}
					synctest.Wait()
					id, record, machine, err := usageRecord(h)
					if err != nil {
						return err
					}
					if original.inferenceID != id || record.UsageChallengeClosure != 0 ||
						!h.currentGateway().Escrows().IsBusy(h.seededIDs[0]) || len(cancelled) != 0 {
						return fmt.Errorf("%s poll is not active on open dispute %d", testCase, id)
					}
					_, groupMark := state.UsageChallengeMarks(&record, nil)
					floor, err := machine.TimeoutFloorMs()
					if err != nil {
						return err
					}
					if (floor >= groupMark) != (testCase != "assigned") {
						return fmt.Errorf("%s poll at floor %d, group mark %d", testCase, floor, groupMark)
					}
					beforeStop = len(usage.trace())
					stopStarted = time.Now()
					return nil
				}},
				restartGateway{whileDown: expectThat{label: "shutdown cancelled the RPC without scheduling a successor", verify: func(*gatewayHarness) error {
					if elapsed := time.Since(stopStarted); elapsed >= app.ShutdownGracePeriod {
						return fmt.Errorf("shutdown used %s with an active CPU check, want cancellation before the %s grace expired", elapsed, app.ShutdownGracePeriod)
					}
					select {
					case call := <-cancelled:
						if call != original {
							return fmt.Errorf("cancelled RPC %+v, want %+v", call, original)
						}
					default:
						return errors.New("shutdown left the selected CPU RPC running")
					}
					beforeRestart = len(usage.trace())
					if beforeRestart != beforeStop {
						return fmt.Errorf("shutdown started %d more checks after the gated call", beforeRestart-beforeStop)
					}
					return nil
				}}},
				advance{by: 12 * time.Minute},
				expectThat{label: "the restarted process resumes the same dispute from its signed prefix", verify: func(h *gatewayHarness) error {
					id, record, _, err := usageRecord(h)
					if err != nil {
						return err
					}
					trace := usage.trace()[beforeRestart:]
					wantCalls := 3 * verifiers
					afterAssigned = beforeRestart
					if testCase == "assigned" {
						wantCalls += assignedCalls
						afterAssigned += assignedCalls
					}
					if id != original.inferenceID || len(trace) != wantCalls || record.UsageChallengeClosure != 0 {
						return fmt.Errorf("recovered dispute %d, closure %v, %d calls, want open dispute %d and %d calls", id, record.UsageChallengeClosure, len(trace), original.inferenceID, wantCalls)
					}
					if testCase == "assigned" && trace[0].address != original.address {
						return fmt.Errorf("recovered assigned verifier %s, want %s", trace[0].address, original.address)
					}
					for _, call := range trace {
						if call.inferenceID != id {
							return fmt.Errorf("recovered request checked %d, want %d", call.inferenceID, id)
						}
					}
					return nil
				}},
				expectSilentUsageRounds(usage, func() int { return afterAssigned }),
				escrowIdle("the restarted process releases its CPU hold"),
			)
			runSteps(t, spec)
		})
	}
}

// Test flow:
//  1. Lower the active nonce cap during polling.
//  2. Verify the challenge releases its hold.
func TestUsageChallengeReleasesItsHoldAtANewActiveNonceCap(t *testing.T) {
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	var id uint64
	var calls int
	spec.steps = append(spec.steps,
		escrowHeld("the CPU poll is waiting for its next verifier"),
		expectThat{label: "lower the cap while the group is waiting for its floor", verify: func(h *gatewayHarness) error {
			nonce, rec, sm, err := usageRecord(h)
			if err != nil {
				return err
			}
			_, groupAt := state.UsageChallengeMarks(&rec, nil)
			floor, err := sm.TimeoutFloorMs()
			if err != nil {
				return err
			}
			if floor >= groupAt {
				return fmt.Errorf("group is already eligible at floor %d, mark %d", floor, groupAt)
			}
			id, calls = nonce, len(usage.trace())
			h.currentGateway().Escrows().ShareChainMaxNonce(sm.LatestNonce() + types.FinalizeNonceReserve(spec.groupSize))
			return nil
		}},
		escrowIdle("the exhausted nonce budget ends the waiting job"),
		expectThat{label: "the canceled job neither polled nor changed the signed outcome", verify: func(h *gatewayHarness) error {
			if _, _, _, err := usageRecord(h); err != nil {
				return err
			}
			if got := len(usage.trace()); got != calls {
				return fmt.Errorf("check count changed from %d to %d on cap cancellation", calls, got)
			}
			h.currentGateway().Journal().Flush()
			for _, line := range h.logged.All()[h.logStart:] {
				if line.Msg == "usage challenge poll" && logcapture.Field(line, logkey.Escrow) == h.seededIDs[0] &&
					logcapture.Field(line, logkey.Nonce) == id && logcapture.Field(line, logkey.Outcome) == "nonce_cap_reached" {
					return nil
				}
			}
			return fmt.Errorf("no nonce_cap_reached event for dispute %d", id)
		}},
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Force settlement with a limited sweep budget.
//  2. Check only due usage work can run.
func TestForceSettlementSweepsOnlyReadyUsageWorkWhenBudgetAllows(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		openGroup   bool
		budget      int64
		wantCalls   int
		wantRefund  bool
		underQuorum bool
	}{
		{name: "before group admission", budget: 8, wantCalls: 1},
		{name: "group admitted", openGroup: true, budget: 8, wantCalls: 3, wantRefund: true},
		{name: "one signed answer", openGroup: true, budget: 8, wantCalls: 3, underQuorum: true},
		{name: "zero sweep budget", openGroup: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			usage := &usageScenario{}
			spec := usageChallengeSpec(usage)
			if testCase.openGroup {
				spec.steps = append(spec.steps,
					advance{by: 12 * time.Minute},
					expectSilentUsageRounds(usage, func() int { return 3 * (spec.groupSize - 1) }),
				)
			}
			var totalCost, disputeCost, inferenceID uint64
			var callsBeforeRestart int
			var responder string
			spec.steps = append(spec.steps,
				expectThat{label: "capture the carried floor and the cost before settlement", verify: func(h *gatewayHarness) error {
					nonce, rec, sm, err := usageRecord(h)
					if err != nil {
						return err
					}
					floor, err := sm.TimeoutFloorMs()
					if err != nil {
						return err
					}
					_, groupAt := state.UsageChallengeMarks(&rec, nil)
					if (floor >= groupAt) != testCase.openGroup {
						return fmt.Errorf("floor %d, group mark %d: group ready = %v, want %v", floor, groupAt, floor >= groupAt, testCase.openGroup)
					}
					disputeCost = rec.ActualCost
					inferenceID = nonce
					if testCase.underQuorum {
						responder = rec.UsageChallengeQueue[0]
					}
					for _, stats := range sm.SnapshotStateNoInferences().HostStats {
						totalCost += stats.Cost
					}
					return nil
				}},
				operatorDeactivates{escrowID: seededID(0)},
				restartGateway{whileDown: expectThat{label: "remember the check count after orderly shutdown", verify: func(*gatewayHarness) error {
					callsBeforeRestart = len(usage.trace())
					return nil
				}}},
				reconfigure{change: func(c *config.Config) { c.TimeoutSweep.BudgetPerTick = testCase.budget }},
				expectThat{label: "a withdrawn escrow has no background checks", verify: func(h *gatewayHarness) error {
					if h.currentGateway().Escrows().HoldsSession(h.seededIDs[0]) || len(usage.trace()) != callsBeforeRestart {
						return fmt.Errorf("withdrawn escrow still held or polled before the sweep")
					}
					usage.answerChecks(usageCheckViolation, responder)
					return nil
				}},
				expectThat{label: "force settles after one sweep of the eligible step", verify: func(h *gatewayHarness) error {
					id := h.seededIDs[0]
					if _, err := h.currentGateway().Settle(h.t.Context(), id, true); err != nil {
						return err
					}
					record, _ := h.chain.escrowRecord(parseEscrowID(id))
					wantCost := totalCost
					if testCase.wantRefund {
						wantCost -= disputeCost
					}
					if !record.settled || record.settledCosts != wantCost {
						return fmt.Errorf("settled = %v, signed cost = %d, want true and %d", record.settled, record.settledCosts, wantCost)
					}
					if got := len(usage.trace()) - callsBeforeRestart; got != testCase.wantCalls {
						return fmt.Errorf("sweep sent %d verifier calls, want %d", got, testCase.wantCalls)
					}
					if testCase.underQuorum {
						built, err := h.fleet.escrowFor(id)
						if err != nil {
							return err
						}
						diffs, err := built.store.GetDiffs(id, inferenceID, built.machine.LatestNonce())
						if err != nil {
							return err
						}
						for _, diff := range diffs {
							for _, tx := range diff.Txs {
								if batch := tx.GetUsageChallengeVotes(); batch != nil && batch.InferenceId == inferenceID && len(batch.Votes) == 1 {
									return nil
								}
							}
						}
						return fmt.Errorf("sweep settled nonce %d without recording its signed under-quorum batch", inferenceID)
					}
					return nil
				}},
				escrowIdle("settlement left no usage hold"),
			)
			runSteps(t, spec)
		})
	}
}

type silentUsageSettlement struct {
	costs      map[uint64]uint64
	totalCost  uint64
	nonce      uint64
	checkStart int
}

func admittedSilentUsageSettlement(usage *usageScenario, disputes int) (testSpec, *silentUsageSettlement) {
	spec := usageChallengeSpec(usage)
	if disputes > 1 {
		streams := make(map[uint64]struct{})
		usage.onStreamNonce = func(nonce uint64) { streams[nonce] = struct{}{} }
		spec.steps[0] = sendRequests{promptBytes: 200, maxTokens: usageScenarioMaxTokens, count: disputes, sequential: true}
		spec.steps[len(spec.steps)-1] = expectThat{label: "every mismatched stream opened its own paid dispute", verify: func(h *gatewayHarness) error {
			machine, open := h.fleet.userMachine(h.seededIDs[0])
			if !open {
				return errors.New("no live session on the seeded escrow")
			}
			usage.mu.Lock()
			expected := maps.Clone(streams)
			usage.mu.Unlock()
			if len(expected) != disputes {
				return fmt.Errorf("streamed nonces = %v, want %d distinct streams", expected, disputes)
			}
			for nonce := range expected {
				record, live := machine.Inference(nonce)
				if !live || !record.UsageChallenged || record.Status != types.StatusFinished || record.UsageChallengeClosure != 0 || record.ActualCost == 0 {
					return fmt.Errorf("stream %d = %+v, want an open disputed Finish with a positive cost", nonce, record)
				}
			}
			return nil
		}}
	}
	fixture := &silentUsageSettlement{costs: make(map[uint64]uint64)}
	spec.steps = append(spec.steps,
		advance{by: 12 * time.Minute},
		expectThat{label: "capture the signed open disputes after group admission", verify: func(h *gatewayHarness) error {
			sm, open := h.fleet.userMachine(h.seededIDs[0])
			if !open {
				return errors.New("no live session on the seeded escrow")
			}
			floor, err := sm.TimeoutFloorMs()
			if err != nil {
				return err
			}
			snapshot := sm.ExportState()
			for id, rec := range snapshot.Inferences {
				if !rec.UsageChallenged {
					continue
				}
				_, groupMark := state.UsageChallengeMarks(rec, nil)
				if rec.Status != types.StatusFinished || rec.UsageChallengeClosure != 0 || rec.ActualCost == 0 || floor < groupMark {
					return fmt.Errorf("inference %d at floor %d = %+v, want an admitted open dispute with a charge", id, floor, rec)
				}
				fixture.costs[id] = rec.ActualCost
			}
			if len(fixture.costs) != disputes {
				return fmt.Errorf("found %d open usage disputes, want %d", len(fixture.costs), disputes)
			}
			for _, stats := range snapshot.HostStats {
				fixture.totalCost += stats.Cost
			}
			return nil
		}},
		operatorDeactivates{escrowID: seededID(0)},
		restartGateway{whileDown: expectThat{label: "remember the verifier trace after retirement", verify: func(*gatewayHarness) error {
			fixture.checkStart = len(usage.trace())
			return nil
		}}},
		reconfigure{change: func(c *config.Config) { c.TimeoutSweep.BudgetPerTick = 8 }},
		expectThat{label: "the withdrawn escrow waits for the settlement sweep", verify: func(h *gatewayHarness) error {
			if h.currentGateway().Escrows().HoldsSession(h.seededIDs[0]) || len(usage.trace()) != fixture.checkStart {
				return errors.New("the withdrawn escrow opened a background session or sent verifier calls before settlement")
			}
			built, err := h.fleet.escrowFor(h.seededIDs[0])
			if err != nil {
				return err
			}
			meta, err := built.store.GetSessionMeta(h.seededIDs[0])
			if err != nil {
				return err
			}
			fixture.nonce = meta.LatestNonce
			return nil
		}},
	)
	return spec, fixture
}

func (s *silentUsageSettlement) checkPaid(h *gatewayHarness) error {
	id := h.seededIDs[0]
	paid, found := h.chain.escrowRecord(parseEscrowID(id))
	if !found || !paid.settled || paid.settledCosts != s.totalCost {
		return fmt.Errorf("escrow %s settled = %v, paid %d, want the signed cost %d", id, paid.settled, paid.settledCosts, s.totalCost)
	}
	built, err := h.fleet.escrowFor(id)
	if err != nil {
		return err
	}
	diffs, err := built.store.GetDiffs(id, s.nonce+1, built.machine.LatestNonce())
	if err != nil {
		return err
	}
	for _, diff := range diffs {
		for _, tx := range diff.Txs {
			if tx.GetUsageChallengeVotes() != nil {
				return fmt.Errorf("diff %d recorded a batch despite no signed answers", diff.Nonce)
			}
		}
	}
	records := built.machine.ExportAllInferenceRecords()
	for nonce, cost := range s.costs {
		if rec, found := records[nonce]; !found || rec.Status != types.StatusFinished || rec.ActualCost != cost {
			return fmt.Errorf("settled inference %d = %+v, present = %v, want Finished at %d", nonce, rec, found, cost)
		}
	}
	return nil
}

// Test flow:
//  1. Open a usage dispute, admit the group and withdraw the escrow.
//  2. Restart and force settlement while every verifier stays silent.
//  3. Assert one group round, no signed batch or remaining hold, and full payment for the Finish.
func TestForceSettlementPaysTheFullChargeAfterOneSilentGroupRound(t *testing.T) {
	usage := &usageScenario{}
	spec, fixture := admittedSilentUsageSettlement(usage, 1)
	spec.steps = append(spec.steps,
		expectThat{label: "force runs one admitted group round with no signed replies", verify: func(h *gatewayHarness) error {
			id := h.seededIDs[0]
			if _, err := h.currentGateway().Settle(h.t.Context(), id, true); err != nil {
				return err
			}
			calls := usage.trace()[fixture.checkStart:]
			seen := make(map[string]bool)
			for _, call := range calls {
				if fixture.costs[call.inferenceID] == 0 || seen[call.address] {
					return fmt.Errorf("unexpected or repeated verifier call %+v in the settlement sweep", call)
				}
				seen[call.address] = true
			}
			if want := spec.groupSize - 1; len(calls) != want {
				return fmt.Errorf("settlement sweep made %d verifier calls, want %d in one round", len(calls), want)
			}
			return fixture.checkPaid(h)
		}},
		escrowIdle("the silent settlement retains no CPU hold"),
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Withdraw an escrow with two admitted usage disputes and restart the gateway.
//  2. Force settlement through the admin endpoint and let every verifier wait for its RPC deadline.
//  3. Assert the five-minute deadline expires during the second round, before finalize or settlement.
//  4. Repeat the request with promptly failing verifier calls and assert full payment for both Finishes.
func TestManualForceStopsAnExpiredUsageSweepBeforeFinalizeAndCanRetry(t *testing.T) {
	const manualDeadline = 5 * time.Minute
	const adminKey = "usage-scenario-admin"
	var delayReplies atomic.Bool
	usage := &usageScenario{beforeCheck: func(ctx context.Context, _ usageCheckCall) error {
		if delayReplies.Load() {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}}
	spec, fixture := admittedSilentUsageSettlement(usage, 2)
	spec.environment["DEVSHARD_ADMIN_API_KEY"] = adminKey
	force := func(h *gatewayHarness) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/admin/devshards/"+h.seededIDs[0]+"/settle?force=true", nil)
		request.Header.Set("Authorization", "Bearer "+adminKey)
		response := httptest.NewRecorder()
		h.currentGateway().Handler().ServeHTTP(response, request)
		return response
	}
	spec.steps = append(spec.steps,
		expectThat{label: "the manual deadline interrupts the second ready poll before finalize", verify: func(h *gatewayHarness) error {
			delayReplies.Store(true)
			logStart := len(h.logged.All())
			start := time.Now()
			response := force(h)
			body := response.Body.String()
			if response.Code < 400 || !strings.Contains(body, "sweeping execution timeouts") ||
				!strings.Contains(body, context.DeadlineExceeded.Error()) {
				return fmt.Errorf("force returned HTTP %d: %s, want a deadline error", response.Code, response.Body)
			}
			if elapsed := time.Since(start); elapsed != manualDeadline {
				return fmt.Errorf("force returned after %s, want the shared deadline of %s", elapsed, manualDeadline)
			}
			id := h.seededIDs[0]
			paid, found := h.chain.escrowRecord(parseEscrowID(id))
			sm, built := h.fleet.userMachine(id)
			if !found || paid.settled || !built || sm.Phase() != types.PhaseActive || sm.LatestNonce() != fixture.nonce {
				return fmt.Errorf("escrow %s settled or changed its signed prefix after the expired sweep", id)
			}
			for _, line := range h.logged.All()[logStart:] {
				if line.Msg == "finalize started" && logcapture.Field(line, logkey.Escrow) == id {
					return fmt.Errorf("expired sweep entered Finalize for escrow %s", id)
				}
			}
			calls := usage.trace()[fixture.checkStart:]
			callsPerRound := spec.groupSize - 1
			if len(calls) != 2*callsPerRound {
				return fmt.Errorf("expired sweep made %d verifier calls, want two groups of %d", len(calls), callsPerRound)
			}
			first, second := calls[0], calls[callsPerRound]
			if first.inferenceID == second.inferenceID || second.at.Sub(first.at) != 3*time.Minute {
				return fmt.Errorf("second group began at %+v after %+v, want a different dispute after one RPC window", second, first)
			}
			return nil
		}},
		expectThat{label: "retrying the same manual request settles both full charges", verify: func(h *gatewayHarness) error {
			delayReplies.Store(false)
			response := force(h)
			if response.Code != http.StatusOK {
				return fmt.Errorf("force retry returned HTTP %d: %s", response.Code, response.Body)
			}
			return fixture.checkPaid(h)
		}},
		escrowIdle("the retried settlement retains no CPU hold"),
	)
	runSteps(t, spec)
}

type usageTimeoutQueueBlocker struct {
	user.TimeoutVerifier
	entered chan struct{}
	release chan struct{}
}

func (b usageTimeoutQueueBlocker) VerifyTimeout(ctx context.Context, _ uint64, _ types.TimeoutReason, _ *host.InferencePayload, _ []types.Diff, _ host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	close(b.entered)
	select {
	case <-b.release:
		return false, nil, 0, nil, "", nil
	case <-ctx.Done():
		return false, nil, 0, nil, "", ctx.Err()
	}
}

// Test flow:
//  1. Open a dispute and fill one verifier's single verifier slot with a timeout vote.
//  2. Free the slot ten seconds into the first group round and let that verifier wait out its RPC deadline.
//  3. Assert the second round starts one drive interval after the long round ends, and the third round ends the poll.
func TestUsageChallengeRetriesAnOverlongGroupRoundAfterTheDriveInterval(t *testing.T) {
	previous := user.MaxConcurrentVerifierRPCs
	user.MaxConcurrentVerifierRPCs = 1
	t.Cleanup(func() { user.MaxConcurrentVerifierRPCs = previous })

	const (
		queueDelay = 10 * time.Second
		rpcWindow  = 3 * time.Minute
	)
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	var delayedAddress string
	var voteDone chan struct{}
	spec.steps = append(spec.steps,
		advance{by: 45 * time.Second},
		expectThat{label: "occupy a verifier slot with a timeout vote before group admission", verify: func(h *gatewayHarness) error {
			id, rec, sm, err := usageRecord(h)
			if err != nil {
				return err
			}
			trace := usage.trace()
			if len(trace) != 3 || len(rec.UsageChallengeQueue) < 2 || trace[0].address != rec.UsageChallengeQueue[0] || trace[2].address != trace[0].address {
				return fmt.Errorf("assigned check trace = %+v, want the first verifier to have exhausted its three attempts", trace)
			}
			delayedAddress = trace[0].address
			_, groupMark := state.UsageChallengeMarks(&rec, nil)
			built, err := h.fleet.escrowFor(h.seededIDs[0])
			if err != nil {
				return err
			}
			slot := -1
			for index, member := range built.group {
				if member.ValidatorAddress == delayedAddress {
					slot = index
					break
				}
			}
			if slot == -1 {
				return fmt.Errorf("verifier %s is absent from the escrow group", delayedAddress)
			}
			voteDone = make(chan struct{})
			blocker := usageTimeoutQueueBlocker{entered: make(chan struct{}), release: make(chan struct{})}
			ctx, cancel := context.WithTimeout(h.t.Context(), time.Duration(len(rec.UsageChallengeQueue)+1)*rpcWindow)
			go func() {
				defer close(voteDone)
				defer cancel()
				_, _, _, _ = built.session.CollectTimeoutVotes(ctx, id, types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
					nil, map[int]user.TimeoutVerifier{slot: blocker}, nil)
			}()
			synctest.Wait()
			select {
			case <-blocker.entered:
			default:
				cancel()
				<-voteDone
				return errors.New("competing timeout vote did not enter the verifier transport")
			}

			var releasing, delayed atomic.Bool
			usage.mu.Lock()
			usage.beforeCheck = func(ctx context.Context, call usageCheckCall) error {
				floor, err := sm.TimeoutFloorMs()
				if err != nil {
					return err
				}
				if floor < groupMark {
					return nil
				}
				if call.address == delayedAddress {
					if delayed.CompareAndSwap(false, true) {
						<-ctx.Done()
						return ctx.Err()
					}
				} else if releasing.CompareAndSwap(false, true) {
					time.Sleep(queueDelay)
					close(blocker.release)
				}
				return nil
			}
			usage.mu.Unlock()
			return nil
		}},
		advance{by: time.Duration(spec.groupSize)*rpcWindow + queueDelay + time.Minute},
		expectThat{label: "the long group round retries one drive interval after the last RPC", verify: func(*gatewayHarness) error {
			<-voteDone
			callsPerRound := spec.groupSize - 1
			trace := usage.trace()
			if len(trace) != 6*callsPerRound {
				return fmt.Errorf("verifier trace = %+v, want three attempts per assignee and three group rounds of %d calls", trace, callsPerRound)
			}
			group := trace[3*callsPerRound:]
			first, waited := group[0], group[callsPerRound-1]
			if waited.address != delayedAddress || waited.at.Sub(first.at) != queueDelay {
				return fmt.Errorf("first group round = %+v, want verifier %s to wait %s for the verifier slot", group[:callsPerRound], delayedAddress, queueDelay)
			}
			second, third := group[callsPerRound].at, group[2*callsPerRound].at
			if afterReturn := second.Sub(waited.at.Add(rpcWindow)); afterReturn != heightsync.DefaultBlockTime {
				return fmt.Errorf("round two started %s after the first round ended, want drive interval %s", afterReturn, heightsync.DefaultBlockTime)
			}
			if afterStart := third.Sub(second); afterStart != 30*time.Second {
				return fmt.Errorf("round three started %s after round two, want 30s", afterStart)
			}
			return nil
		}},
		escrowIdle("the third group round ends the poll"),
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Take a hold for another vote while CPU polling already holds the escrow, then withdraw it.
//  2. Let the silent CPU poll end and assert that the other hold still keeps the escrow busy.
//  3. Release the other hold and assert that the withdrawn session closes.
func TestUsageChallengeReleasesOnlyItsOwnHold(t *testing.T) {
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	var releaseVote func()
	var inferenceID uint64
	spec.steps = append(spec.steps,
		escrowHeld("CPU polling holds the seeded escrow before the independent vote"),
		expectThat{label: "a different vote takes its own hold", verify: func(h *gatewayHarness) error {
			id, _, _, err := usageRecord(h)
			if err != nil {
				return err
			}
			inferenceID = id
			_, release, held := h.currentGateway().Escrows().HoldForVote(h.seededIDs[0])
			if !held {
				return errors.New("the independent vote could not hold the escrow")
			}
			releaseVote = release
			return nil
		}},
		operatorDeactivates{escrowID: seededID(0)},
		advance{by: 12 * time.Minute},
		expectThat{label: "CPU polling ended but the other vote still holds the withdrawn escrow", verify: func(h *gatewayHarness) error {
			id := h.seededIDs[0]
			h.currentGateway().Journal().Flush()
			for _, line := range h.logged.All()[h.logStart:] {
				if line.Msg == "usage challenge poll" && logcapture.Field(line, logkey.Escrow) == id &&
					logcapture.Field(line, logkey.Nonce) == inferenceID &&
					logcapture.Field(line, logkey.Action) == string(user.UsageChallengeFinished) &&
					logcapture.Field(line, logkey.Outcome) == "no_signed_votes" {
					escrows := h.currentGateway().Escrows()
					if !escrows.IsBusy(id) || !escrows.HoldsSession(id) {
						return fmt.Errorf("the withdrawn escrow %s lost the independent vote's hold", id)
					}
					releaseVote()
					return nil
				}
			}
			return fmt.Errorf("no terminal empty poll for inference %d", inferenceID)
		}},
		escrowIdle("releasing the independent vote leaves no CPU hold"),
		expectThat{label: "the session closes after the last hold is released", verify: func(h *gatewayHarness) error {
			if h.currentGateway().Escrows().HoldsSession(h.seededIDs[0]) {
				return errors.New("the withdrawn escrow still holds its session")
			}
			return nil
		}},
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Deliver a batch as the inference seals.
//  2. Check settlement preserves the original charge.
func TestUsageChallengeBatchArrivingAtTheSealDoesNotChangeTheCharge(t *testing.T) {
	usage := &usageScenario{mode: usageCheckWaitForSeal, sealDuringPoll: true}
	spec := usageChallengeSpec(usage)
	var id, cost uint64
	spec.steps = append(spec.steps,
		expectThat{label: "the assigned violation admitted the group while the record was live", verify: func(h *gatewayHarness) error {
			nonce, rec, _, err := usageRecord(h)
			if err != nil {
				return err
			}
			if rec.UsageChallengeGroupAdmittedAtMs == 0 || len(usage.trace()) < 2 {
				return fmt.Errorf("group has not started: %+v with check trace %+v", rec, usage.trace())
			}
			id, cost = nonce, rec.ActualCost
			return nil
		}},
		escrowHeld("the group is waiting for its replies"),
		advance{by: 80 * time.Second},
		sendRequests{promptBytes: 200, maxTokens: usageScenarioMaxTokens * 2, count: 1},
		advance{by: 30 * time.Second},
		sendRequests{promptBytes: 200, maxTokens: usageScenarioMaxTokens * 2, count: 3, sequential: true},
		advance{by: 10 * time.Second},
		expectThat{label: "a late batch could not alter the sealed Finished record", verify: func(h *gatewayHarness) error {
			machine, _ := h.fleet.userMachine(h.seededIDs[0])
			rec, sealed := machine.LookupSealedInference(id)
			if !sealed || rec.Status != types.StatusFinished || rec.ActualCost != cost {
				return fmt.Errorf("sealed record = %+v, present = %v, want Finished at %d", rec, sealed, cost)
			}
			return nil
		}},
		advance{by: time.Minute},
		escrowIdle("seal ended the poll and released its hold"),
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Drive a finished stream into the backstop.
//  2. Verify the attempt can open a dispute.
func TestUsageChallengeOpensWhenAFinishedStreamHitsTheBackstop(t *testing.T) {
	usage := &usageScenario{finishBeforeStreamEnds: true}
	spec := usageChallengeSpec(usage)
	spec.environment["GATEWAY_ENGINE_MAX_ATTEMPTS_PER_REQUEST"] = "1"
	spec.environment["GATEWAY_ENGINE_INTER_CHUNK_STALL_MS"] = "1800000"
	spec.environment["GATEWAY_ENGINE_LOSER_GRACE_MS"] = "1800000"
	var id uint64
	spec.steps = []harnessStep{
		sendRequests{promptBytes: 200, maxTokens: usageScenarioMaxTokens, count: 1},
		advance{by: time.Minute},
		expectThat{label: "the host has finished and the gateway applies it while its stream is still open", verify: func(h *gatewayHarness) error {
			escrowID := h.seededIDs[0]
			session, ok := h.currentGateway().Escrows().SettlementSession(escrowID)
			if !ok {
				return fmt.Errorf("escrow %s has no serving session", escrowID)
			}
			if err := session.UserSession().SyncHosts(h.t.Context()); err != nil {
				return err
			}
			id = usage.streamedNonce()
			rec, live := session.Inference(id)
			if id == 0 || !live || rec.Status != types.StatusFinished || rec.ActualCost == 0 || len(h.answeredStatuses()) != 0 {
				return fmt.Errorf("finished nonce = %d, answered requests = %v, want a signed Finish and an open stream", id, h.answeredStatuses())
			}
			return nil
		}},
		advance{by: 18 * time.Minute},
		expectThat{label: "the stream still has no dispute before the twenty-minute backstop", verify: func(h *gatewayHarness) error {
			sm, _ := h.fleet.userMachine(h.seededIDs[0])
			rec, live := sm.Inference(id)
			if !live || rec.Status != types.StatusFinished || rec.UsageChallenged || len(h.answeredStatuses()) != 0 {
				return fmt.Errorf("nonce %d before the backstop = %+v, answered requests = %v", id, rec, h.answeredStatuses())
			}
			return nil
		}},
		advance{by: 2 * time.Minute},
		expectThat{label: "the backstop opens a dispute before the inference is sealed", verify: func(h *gatewayHarness) error {
			nonce, rec, _, err := usageRecord(h)
			if err != nil {
				return err
			}
			if nonce != id || rec.Status != types.StatusFinished ||
				rec.UsageChallengeReason != types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND {
				return fmt.Errorf("nonce %d after the backstop = %+v, want nonce %d with an open stream_unbound dispute", nonce, rec, id)
			}
			h.currentGateway().Journal().Flush()
			for _, line := range h.logged.All()[h.logStart:] {
				if line.Msg == "attempt finished" && logcapture.Field(line, logkey.Escrow) == h.seededIDs[0] &&
					logcapture.Field(line, logkey.Nonce) == id && logcapture.Field(line, logkey.Terminal) == engine.TerminalHardTimeout.String() {
					return nil
				}
			}
			return fmt.Errorf("no hard timeout recorded for nonce %d", id)
		}},
	}
	runSteps(t, spec)
}
