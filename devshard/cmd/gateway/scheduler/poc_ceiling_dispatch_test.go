package scheduler

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/affinity"
	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
)

// ceilingFleet is a scheduler over the real limiter, some of whose hosts are held at their PoC ceiling.
type ceilingFleet struct {
	scheduler *Scheduler
	limiter   *limits.ParticipantLimiter
	observer  *recordingObserver
	escrow    Escrow
}

func newCeilingFleet(t *testing.T, hosts, atCeiling, unthrottled []string) ceilingFleet {
	t.Helper()
	settings := config.Defaults()
	settings.Scheduler.MatchWaitMS = 0
	settings.Scheduler.Participants.Unthrottled = unthrottled
	clock, observer := newTestClock(), &recordingObserver{}

	limiter := limits.NewParticipantLimiter(limits.ParticipantConfigFromConfig(&settings), clock.Now)
	weights := make(map[string]float64, len(hosts))
	for _, host := range hosts {
		weights[host] = 1
	}
	limiter.ObserveWeights(map[string]map[string]float64{modelA: weights}, limits.PoCPhase{Source: limits.PoCCeilingPreserved})
	for _, host := range atCeiling {
		_, admission := limiter.Acquire(host, modelA, limits.TokenCost{Input: settings.Limits.FallbackMaxModelLen, Output: 1})
		require.Equal(t, limits.AdmissionOpen, admission)
	}

	escrow := Escrow{ID: escrowA, Model: modelA, Session: &scriptedSession{balance: 1 << 40, slots: hosts}, Hold: (&escrowHolds{}).source()}
	scheduler, err := NewScheduler(Deps{
		Escrows:  &fakeEscrows{byModel: map[string][]Escrow{modelA: {escrow}}},
		Capacity: &fakeWeights{byEscrow: map[string]float64{escrowA: 10}},
		Limiter:  limiter, Perf: &fakePerf{}, Snapshots: &fakeSnapshots{},
		Config: config.NewHolder(&settings), Observer: observer, Now: clock.Now,
		AffinityMaxBurns: func() int64 { return settings.Affinity.MaxBurns },
	})
	require.NoError(t, err)
	scheduler.newTimer = clock.newTimer
	t.Cleanup(scheduler.Stop)
	return ceilingFleet{scheduler: scheduler, limiter: limiter, observer: observer, escrow: escrow}
}

func ceilingProfile(target string) RequestProfile {
	return RequestProfile{RequestID: "request-1", Model: modelA, Target: target, Burns: &BurnTally{}, InputTokens: 1000, OutputTokens: 100}
}

// Test flow:
//  1. Build a 4-host fleet with the third host held at its PoC ceiling, once throttled and once unthrottled.
//  2. Pick for a request bound to that host.
//  3. Assert it lands on the first slot, burns nothing, and one `gate_blocked` exception is counted.
func TestATargetAtItsPoCCeilingLapsesBeforeANonceIsSpentOnIt(t *testing.T) {
	group := groupOf(4)
	cases := []struct {
		name        string
		unthrottled []string
	}{
		{name: "throttled target"},
		{name: "unthrottled target", unthrottled: []string{group[2]}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fleet := newCeilingFleet(t, group, []string{group[2]}, testCase.unthrottled)

			assignment, err := fleet.scheduler.Pick(t.Context(), ceilingProfile(group[2]))

			require.NoError(t, err)
			require.Equal(t, group[1], assignment.Host)
			require.Empty(t, fleet.observer.burns())
			_, exceptions := fleet.observer.affinity()
			require.Equal(t, []affinity.Exception{affinity.ExceptionGateBlocked}, exceptions)
		})
	}
}

// Test flow:
//  1. Build a 4-host fleet with every host held at its PoC ceiling, once all throttled and once with one unthrottled.
//  2. Pick for a request with no target.
//  3. Assert it is answered that the hosts are busy and nothing is burned.
func TestAFleetAtItsPoCCeilingIsBusyWithoutSpendingANonce(t *testing.T) {
	group := groupOf(4)
	cases := []struct {
		name        string
		unthrottled []string
	}{
		{name: "every host throttled"},
		{name: "one host unthrottled", unthrottled: []string{group[3]}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fleet := newCeilingFleet(t, group, group, testCase.unthrottled)

			_, err := fleet.scheduler.Pick(t.Context(), ceilingProfile(NoTarget))

			require.ErrorIs(t, err, ErrHostsBusy)
			require.Empty(t, fleet.observer.burns())
		})
	}
}

// Test flow:
//  1. Build an 8-host fleet with every host but the first held at its PoC ceiling.
//  2. Forecast the burns a request would cost on the escrow, then pick for it.
//  3. Assert the forecast and the drain both count 7 burns, because no forced send reaches a host at its ceiling.
func TestTheBurnForecastCountsEveryHostAtItsPoCCeilingAsABurn(t *testing.T) {
	group := groupOf(8)
	fleet := newCeilingFleet(t, group, everyHostBut(group, group[0]), nil)
	forceAfter := fleet.scheduler.maxConsecutiveBurns(modelA)
	require.Positive(t, forceAfter)

	forecast := fleet.scheduler.burnsToServe(fleet.escrow, fleet.scheduler.fleetGates(modelA, chain.PhaseSnapshot{}), newWaiter(ceilingProfile(NoTarget), fleet.scheduler.now()), 0, forceAfter)
	_, err := fleet.scheduler.Pick(t.Context(), ceilingProfile(NoTarget))

	require.NoError(t, err)
	require.Len(t, fleet.observer.burns(), 7)
	require.Equal(t, 7, forecast.burns)
}

// Test flow:
//  1. Build a 16-host harness over the real limiter with the sixth host held at its PoC ceiling, and a max of 2 consecutive burns already run.
//  2. Drain a waiter bound for that host.
//  3. Assert the target is dropped before a nonce is spent waiting for it, and one `gate_blocked` exception is counted.
func TestAForcedDrainDropsATargetHeldAtItsPoCCeiling(t *testing.T) {
	group := groupOf(affinityGroupSize)
	fleet := newCeilingFleet(t, group, []string{group[5]}, nil)
	test := newHarness(t, harnessConfig{slots: group, holdStart: true, maxConsecutiveBurns: 2})
	test.dispatcher.acquireSlot = fleet.scheduler.acquireSlot(fleet.escrow)
	test.dispatcher.predicates = func(snapshot chain.PhaseSnapshot) availability {
		return fleet.scheduler.escrowGates(fleet.escrow, fleet.scheduler.fleetGates(modelA, snapshot))
	}
	test.dispatcher.burnsInARow = 2
	queued := test.boundFor("request-1", group[5])
	queued.profile.InputTokens, queued.profile.OutputTokens = 1000, 100

	test.drainWaiters(queued)

	wantAssignment(t, awaitReply(t, queued), group[1], 1)
	require.Empty(t, test.observer.burns())
	_, exceptions := test.observer.affinity()
	require.Equal(t, []affinity.Exception{affinity.ExceptionGateBlocked}, exceptions)
}

// Test flow:
//  1. Build a 4-host harness over the real limiter with every host but the first loaded to just under its PoC ceiling, and a max of 1 consecutive burn.
//  2. Drain a large request, which no loaded host has room for, ahead of a small one, which they all do.
//  3. Assert the large one is served by the first host, and the small one by the next forced send, on a host that refused the large one.
func TestALargeRefusalAtThePoCCeilingLeavesTheHostOpenToASmallerRequest(t *testing.T) {
	group := groupOf(4)
	fleet := newCeilingFleet(t, group, nil, nil)
	for _, host := range group[1:] {
		_, admission := fleet.limiter.Acquire(host, modelA, limits.TokenCost{Input: config.Defaults().Limits.FallbackMaxModelLen - 500, Output: 1})
		require.Equal(t, limits.AdmissionOpen, admission)
	}
	test := newHarness(t, harnessConfig{slots: group, holdStart: true, maxConsecutiveBurns: 1})
	test.dispatcher.acquireSlot = fleet.scheduler.acquireSlot(fleet.escrow)
	test.dispatcher.predicates = func(snapshot chain.PhaseSnapshot) availability {
		return fleet.scheduler.escrowGates(fleet.escrow, fleet.scheduler.fleetGates(modelA, snapshot))
	}
	large := newWaiter(ceilingProfile(NoTarget), test.clock.Now())
	smallProfile := ceilingProfile(NoTarget)
	smallProfile.RequestID, smallProfile.InputTokens = "request-2", 10
	small := newWaiter(smallProfile, test.clock.Now())

	test.drainWaiters(large, small)

	wantAssignment(t, awaitReply(t, large), group[0], 4)
	wantAssignment(t, awaitReply(t, small), group[2], 6)
}

// Test flow:
//  1. Build a one-host fleet over the real limiter, read the host as open in a drain's frozen ladder, then load it either to its PoC ceiling or to just under it.
//  2. Ask the drain's admission for a request that passes the ceiling.
//  3. Assert the refusal is the ceiling both times, and the ladder holds the full host at its ceiling and the other one as a full window.
func TestARefusalAtThePoCCeilingIsHeldByTheRoomTheHostHasLeft(t *testing.T) {
	fullRequest := config.Defaults().Limits.FallbackMaxModelLen
	cases := []struct {
		name string
		load int64
		held blockReason
	}{
		{name: "no room left", load: fullRequest, held: blockPoCCeiling},
		{name: "room for a smaller request", load: fullRequest - 500, held: blockWindowFull},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fleet := newCeilingFleet(t, []string{hostA}, nil, nil)
			gates := freeze(fleet.scheduler.fleetGates(modelA, chain.PhaseSnapshot{}), 1)
			require.Equal(t, blockNone, gates.participantBlocked(hostA))
			_, admission := fleet.limiter.Acquire(hostA, modelA, limits.TokenCost{Input: testCase.load, Output: 1})
			require.Equal(t, limits.AdmissionOpen, admission)

			_, refused := admit(&gates, fleet.scheduler.acquireSlot(fleet.escrow))(hostA, limits.TokenCost{Input: 1000, Output: 100}, true)

			require.Equal(t, blockPoCCeiling, refused)
			require.Equal(t, testCase.held, gates.participantBlocked(hostA))
		})
	}
}

// Test flow:
//  1. Build a drain's frozen ladder that reads one host as open, over an admission that answers a cut-off.
//  2. Ask the drain's admission for a request.
//  3. Assert the refusal is the cut-off and the ladder holds the host as cut off: only a ceiling refusal is ever held as a full window instead.
func TestACutOffRefusalIsHeldAsACutOffAndNotAsAFullWindow(t *testing.T) {
	gates := freeze(availability{congested: func(string) blockReason { return blockNone }}, 1)
	cutOff := func(string, limits.TokenCost, bool) (func(), limits.Admission) { return nil, limits.AdmissionCutOff }

	_, refused := admit(&gates, cutOff)(hostA, limits.TokenCost{Input: 1000, Output: 100}, true)

	require.Equal(t, blockCutOff, refused)
	require.Equal(t, blockCutOff, gates.participantBlocked(hostA))
}
