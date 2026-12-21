package scenarios

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"

	"devshard/state"
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

// Test flow:
//  1. Vary the assigned verifier's replies across retries.
//  2. Verify the attempt count and closing outcome.
func TestUsageChallengeAssignedVerifierRetriesAndCloses(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		down    time.Duration
		latency time.Duration
		err     error
		offsets []time.Duration
		advance bool
	}{
		{name: "restart for 5s", down: 5 * time.Second, err: transport.ErrPeerNotReady, offsets: []time.Duration{0, 15 * time.Second}},
		{name: "restart for 30s", down: 30 * time.Second, err: transport.ErrPeerNotReady, offsets: []time.Duration{0, 15 * time.Second, 45 * time.Second}},
		{name: "RPC unavailable", down: 5 * time.Second, latency: 2 * time.Second, err: connect.NewError(connect.CodeUnavailable, errors.New("connection lost during RPC")), offsets: []time.Duration{0, 15 * time.Second}},
		{name: "unimplemented", err: connect.NewError(connect.CodeUnimplemented, errors.New("RPC unimplemented")), offsets: []time.Duration{0, 0}, advance: true},
		{name: "invalid argument", err: connect.NewError(connect.CodeInvalidArgument, errors.New("RPC rejected the request")), offsets: []time.Duration{0, 0}, advance: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			usage := &usageScenario{mode: usageCheckViolation, assignedValid: true}
			entered := sync.OnceValue(func() chan struct{} { return make(chan struct{}) })
			signal := sync.OnceFunc(func() { close(entered()) })
			usage.beforeCheck = func(_ context.Context, call usageCheckCall) error {
				signal()
				first := usage.trace()[0]
				if call.address != first.address || (!testCase.advance && call.at.Sub(first.at) >= testCase.down) {
					return nil
				}
				time.Sleep(testCase.latency)
				return testCase.err
			}
			spec := usageChallengeSpec(usage)
			spec.steps = append(spec.steps[:1:1], expectThat{label: "a signed assigned answer closes the dispute in its window", verify: func(h *gatewayHarness) error {
				window, cancel := context.WithTimeout(h.t.Context(), state.UsageChallengeWindow)
				defer cancel()
				select {
				case <-entered():
				case <-window.Done():
					return errors.New("the first assigned verifier was never called")
				}
				lastOffset := testCase.offsets[len(testCase.offsets)-1]
				time.Sleep(lastOffset + 5*time.Second)
				synctest.Wait()
				id, rec, sm, err := usageRecord(h)
				if err != nil {
					return err
				}
				trace := usage.trace()
				if len(trace) != len(testCase.offsets) {
					return fmt.Errorf("verifier trace = %+v, want %d assigned calls", trace, len(testCase.offsets))
				}
				for i, call := range trace {
					verifier := rec.UsageChallengeQueue[0]
					if i > 0 && testCase.advance {
						verifier = rec.UsageChallengeQueue[1]
					}
					if elapsed := call.at.Sub(trace[0].at); elapsed != testCase.offsets[i] || call.address != verifier {
						return fmt.Errorf("assigned call %d to %s at +%s, want %s at +%s", i+1, call.address, elapsed, verifier, testCase.offsets[i])
					}
				}
				if rec.UsageChallengeClosure != types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU || rec.UsageChallengeGroupAdmittedAtMs != 0 {
					return fmt.Errorf("dispute closure = %v, group admission = %d, want assigned CPU closure", rec.UsageChallengeClosure, rec.UsageChallengeGroupAdmittedAtMs)
				}
				built, err := h.fleet.escrowFor(h.seededIDs[0])
				if err != nil {
					return err
				}
				diffs, err := built.store.GetDiffs(h.seededIDs[0], id+1, sm.LatestNonce())
				if err != nil {
					return err
				}
				for _, diff := range diffs {
					for _, tx := range diff.Txs {
						if msg := tx.GetUsageChallengeVote(); msg.GetInferenceId() == id {
							address, err := sm.VerifyUsageChallengeVote(id, msg.GetVote())
							if err != nil {
								return err
							}
							if want := trace[len(trace)-1].address; address != want {
								return fmt.Errorf("applied vote signer = %s, want %s", address, want)
							}
							return nil
						}
					}
				}
				return errors.New("the assigned verifier has no signed vote in the applied diffs")
			}})
			runSteps(t, spec)
		})
	}
}

// Test flow:
//  1. Keep the assigned verifiers silent.
//  2. Check each assigned window and the subsequent group rounds.
func TestUsageChallengeSilentAssignedVerifiersKeepTheirWindowsAndGroupRounds(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		failure error
	}{
		{name: "no answer"},
		{name: "unresolved address", failure: user.ErrHostUnresolved},
	} {
		t.Run(testCase.name, func(t *testing.T) { runSilentAssignedVerifiers(t, testCase.failure) })
	}
}

func runSilentAssignedVerifiers(t *testing.T, failure error) {
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	var harness *gatewayHarness
	var mu sync.Mutex
	firstFloor := make(map[string]int64)
	usage.beforeCheck = func(_ context.Context, call usageCheckCall) error {
		mu.Lock()
		defer mu.Unlock()
		if _, seen := firstFloor[call.address]; seen {
			return failure
		}
		_, _, sm, err := usageRecord(harness)
		if err != nil {
			return err
		}
		floor, err := sm.TimeoutFloorMs()
		if err != nil {
			return err
		}
		firstFloor[call.address] = floor
		return failure
	}
	spec.steps = append([]harnessStep{expectThat{label: "observe the applied floor at each verifier's first call", verify: func(h *gatewayHarness) error {
		harness = h
		return nil
	}}}, spec.steps...)
	assignedCalls := 3 * (spec.groupSize - 1)
	spec.steps = append(spec.steps,
		advance{by: 12 * time.Minute},
		expectThat{label: "each assignee has a fresh three attempts at the unchanged marks", verify: func(h *gatewayHarness) error {
			_, rec, _, err := usageRecord(h)
			if err != nil {
				return err
			}
			trace := usage.trace()
			if len(trace) < assignedCalls || 3*len(rec.UsageChallengeQueue) != assignedCalls {
				return fmt.Errorf("verifier trace = %+v, want %d assigned calls before the group", trace, assignedCalls)
			}
			marks, _ := state.UsageChallengeMarks(&rec, nil)
			mu.Lock()
			defer mu.Unlock()
			for i, address := range rec.UsageChallengeQueue {
				floor, mark := firstFloor[address], marks[address]
				if floor < mark || floor >= mark+state.UsageChallengeWindow.Milliseconds() {
					return fmt.Errorf("first call to assigned verifier %s at floor %d, want its window at mark %d", address, floor, mark)
				}
				calls := trace[i*3 : (i+1)*3]
				for n, want := range []time.Duration{0, 15 * time.Second, 45 * time.Second} {
					if elapsed := calls[n].at.Sub(calls[0].at); calls[n].address != address || elapsed != want {
						return fmt.Errorf("assigned call %d to %s at +%s, want %s at +%s", n+1, calls[n].address, elapsed, address, want)
					}
				}
			}
			return nil
		}},
		expectSilentUsageRounds(usage, func() int { return assignedCalls }),
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Place the retry time outside the assigned window.
//  2. Verify the schedule advances without another assigned call.
func TestUsageChallengeAssignedVerifierDoesNotScheduleOutsideItsWindow(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		short   bool
		elapsed bool
	}{
		{name: "short window", short: true},
		{name: "elapsed window", elapsed: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			usage := &usageScenario{}
			if testCase.elapsed {
				usage.beforeCheck = func(ctx context.Context, _ usageCheckCall) error {
					<-ctx.Done()
					return ctx.Err()
				}
			}
			spec := usageChallengeSpec(usage)
			var release func()
			spec.steps = append([]harnessStep{expectThat{label: "hold the schedule before the dispute opens", verify: func(h *gatewayHarness) error {
				id := h.seededIDs[0]
				schedule := h.currentGateway().Escrows().Schedule()
				usage.onStreamNonce = func(nonce uint64) { release = schedule.Claim(id, nonce) }
				return nil
			}}}, spec.steps...)
			spec.steps = append(spec.steps, expectThat{label: "the assigned window leaves no eligible retry", verify: func(h *gatewayHarness) error {
				id, rec, _, err := usageRecord(h)
				if err != nil {
					return err
				}
				if release == nil || len(usage.trace()) != 0 {
					return errors.New("the schedule did not park the first assigned check")
				}
				escrowID := h.seededIDs[0]
				built, err := h.fleet.escrowFor(escrowID)
				if err != nil {
					return err
				}
				if testCase.short {
					end := time.UnixMilli(rec.UsageChallengeOpenedAtMs).Add(state.UsageChallengeWindow)
					time.Sleep(time.Until(end.Add(-12 * time.Second)))
				}
				built.stopCadence()
				if err := built.session.DriveTimeoutFloor(h.t.Context()); err != nil {
					return err
				}
				step, stop := built.session.UsageChallengePollStep(id)
				remaining := time.Duration(step.EndMs-step.FloorMs) * time.Millisecond
				if stop.Outcome != user.UsageChallengePollReady || step.Address != rec.UsageChallengeQueue[0] || remaining <= 0 || (remaining < 15*time.Second) != testCase.short {
					return fmt.Errorf("first verifier = %s (%s), remaining window %s, short window: %t", step.Address, stop.Detail, remaining, testCase.short)
				}
				release()
				synctest.Wait()
				if testCase.elapsed {
					time.Sleep(remaining)
					synctest.Wait()
				}
				schedule := h.currentGateway().Escrows().Schedule()
				if due, _, _ := schedule.Flush(h.t.Context(), escrowID, 1); due != 0 {
					return fmt.Errorf("an assigned retry is eligible before the next floor mark (ran %d)", due)
				}
				if trace := usage.trace(); len(trace) != 1 || trace[0].address != step.Address {
					return fmt.Errorf("assigned check trace = %+v, want a single call before the next floor mark", trace)
				}
				return nil
			}})
			runSteps(t, spec)
		})
	}
}
