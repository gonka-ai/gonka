package escrow

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/store"
	"devshard/cmd/gateway/timeouts"
	"devshard/gatewayprotocol/settlement"
	"devshard/signing"
	"devshard/types"
)

type recordingSweeper struct {
	mu      sync.Mutex
	calls   int
	grace   time.Duration
	budget  int
	blockOn chan struct{}

	settleLog    *callLog
	settleEscrow string
	settleBudget int
	settleSwept  [3]int
	settleErr    error
	onSettle     func()
}

func (s *recordingSweeper) SweepBeforeFinalize(_ context.Context, escrowID string, budget int) (int, int, int, error) {
	if s.settleLog != nil {
		s.settleLog.record("SweepBeforeFinalize")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleEscrow, s.settleBudget = escrowID, budget
	if s.onSettle != nil {
		s.onSettle()
	}
	return s.settleSwept[0], s.settleSwept[1], s.settleSwept[2], s.settleErr
}

func (s *recordingSweeper) settleSweptWith() (string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settleEscrow, s.settleBudget
}

func (s *recordingSweeper) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// schedulingSweeper is a sweeper whose votes the schedule posts, so a tick must not select them.
type schedulingSweeper struct {
	recordingSweeper
}

func (s *schedulingSweeper) SchedulesTimeouts() bool { return true }

// flushSweeper posts the settle-time sweep through Flush. Applied votes return
// Done, failed votes return Retry, and a cancelled run ends the flush context.
type flushSweeper struct {
	schedule  *timeouts.Schedule
	settleLog *callLog
	settleErr error
}

func newFlushSweeper(t *testing.T, applied, failed int, onRun func()) *flushSweeper {
	t.Helper()
	sweeper := &flushSweeper{schedule: timeouts.New(timeouts.Config{Limit: func() int { return 8 }})}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sweeper.schedule.Stop(ctx)
	})
	sweeper.schedule.Open("2", timeouts.Lane{})
	sweeper.schedule.FloorMoved("2", 1)
	var nonce uint64
	add := func(run func(context.Context) timeouts.Result) {
		nonce++
		sweeper.schedule.Claim("2", nonce)
		require.True(t, sweeper.schedule.Register(timeouts.Action{
			EscrowID: "2",
			Nonce:    nonce,
			Kind:     types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
			MarkMs:   1,
			Run:      run,
		}))
	}
	for range applied {
		add(func(context.Context) timeouts.Result {
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		})
	}
	for range failed {
		add(func(context.Context) timeouts.Result {
			return timeouts.Result{Outcome: timeouts.Retry, RetryAt: time.Now().Add(time.Hour)}
		})
	}
	if onRun != nil {
		add(func(context.Context) timeouts.Result {
			onRun()
			return timeouts.Result{Outcome: timeouts.Done}
		})
	}
	return sweeper
}

func (s *flushSweeper) SchedulesTimeouts() bool { return true }

func (s *flushSweeper) SweepBeforeFinalize(ctx context.Context, escrowID string, budget int) (int, int, int, error) {
	if s.settleLog != nil {
		s.settleLog.record("SweepBeforeFinalize")
	}
	if s.settleErr != nil {
		return 0, 0, 0, s.settleErr
	}
	due, applied, failed := s.schedule.Flush(ctx, escrowID, budget)
	return due, applied, failed, ctx.Err()
}

func settlingFromFlush(t *testing.T, sweeper *flushSweeper, budget int64) (*Manager, *callLog, store.DevshardRecord) {
	t.Helper()
	cfg := config.Defaults()
	cfg.TimeoutSweep.BudgetPerTick = budget
	testStore := newFakeStore()
	record := store.DevshardRecord{EscrowID: "2", PrivateKeyEnv: "MODEL_A_KEY", Model: "model-a", Active: true}
	testStore.devshards[record.EscrowID] = record
	log := &callLog{}
	sweeper.settleLog = log
	settlementSource := &fakeSettlementSource{calls: log, buildInput: settlement.Message{EscrowID: 2}}
	txClient := &fakeTxClient{
		settleEscrowFn: func(ctx context.Context, signer *signing.Secp256k1Signer, input settlement.Message) (chain.SettleEscrowResult, error) {
			return chain.SettleEscrowResult{EscrowID: input.EscrowID}, nil
		},
	}
	deps := testManagerDeps(t, testStore, txClient, &fakeSnapshotSource{}, &cfg)
	deps.Settlement = settlementSource
	deps.Timeouts = sweeper
	return mustManager(t, deps), log, record
}

func managerWithSweeper(t *testing.T, sweeper TimeoutSweeper, cfg *config.Config) *Manager {
	t.Helper()
	deps := testManagerDeps(t, newFakeStore(), &fakeTxClient{}, &fakeSnapshotSource{}, cfg)
	deps.Timeouts = sweeper
	return mustManager(t, deps)
}

// Test flow:
//  1. Configure a budget of 3 and a grace of 90 seconds, and build a manager with a `recordingSweeper`.
//  2. Call sweepTimeouts and wait for off-tick work.
//  3. Assert the tick selected no sweep: the grace stays readable and is not applied.
func TestSweepPassesTheConfiguredBudgetAndGrace(t *testing.T) {
	cfg := config.Defaults()
	cfg.TimeoutSweep.BudgetPerTick = 3
	cfg.TimeoutSweep.GraceSeconds = 90
	sweeper := &recordingSweeper{}
	manager := managerWithSweeper(t, sweeper, &cfg)

	manager.sweepTimeouts(context.Background())
	manager.offTickWork.Wait()

	require.Equal(t, int64(90), manager.config.Load().TimeoutSweep.GraceSeconds)
	require.Zero(t, sweeper.callCount())
}

// Test flow:
//  1. Configure a budget and a sweeper that posts through the schedule.
//  2. Call sweepTimeouts and wait for off-tick work.
//  3. Assert the tick selected no timeout sweep.
func TestATickDoesNotSelectTimeoutsTheSchedulePosts(t *testing.T) {
	cfg := config.Defaults()
	cfg.TimeoutSweep.BudgetPerTick = 3
	sweeper := &schedulingSweeper{}
	manager := managerWithSweeper(t, sweeper, &cfg)

	manager.sweepTimeouts(context.Background())
	manager.offTickWork.Wait()

	require.Zero(t, sweeper.callCount())
}

// Test flow:
//  1. Configure a budget of 0 and build a manager with a `recordingSweeper`.
//  2. Call sweepTimeouts and wait for the sweep work to finish.
//  3. Assert the sweeper was never called.
func TestSweepIsOffWithoutABudget(t *testing.T) {
	cfg := config.Defaults()
	cfg.TimeoutSweep.BudgetPerTick = 0
	sweeper := &recordingSweeper{}
	manager := managerWithSweeper(t, sweeper, &cfg)

	manager.sweepTimeouts(context.Background())
	manager.offTickWork.Wait()

	require.Zero(t, sweeper.callCount())
}

// Test flow:
//  1. Build a manager with a budget and a `recordingSweeper`.
//  2. Call sweepTimeouts twice.
//  3. Assert neither call selected a sweep.
func TestASecondTickDoesNotStartASecondSweep(t *testing.T) {
	cfg := config.Defaults()
	cfg.TimeoutSweep.BudgetPerTick = 2
	sweeper := &recordingSweeper{}
	manager := managerWithSweeper(t, sweeper, &cfg)

	manager.sweepTimeouts(context.Background())
	manager.sweepTimeouts(context.Background())
	manager.offTickWork.Wait()

	require.Zero(t, sweeper.callCount())
}

// Test flow:
//  1. Build a manager with a budget and call sweepTimeouts.
//  2. Call Stop and assert it returns without waiting on a sweep.
func TestStopWaitsForASweepInFlight(t *testing.T) {
	cfg := config.Defaults()
	cfg.TimeoutSweep.BudgetPerTick = 2
	manager := managerWithSweeper(t, &recordingSweeper{}, &cfg)
	manager.sweepTimeouts(context.Background())

	stopped := make(chan struct{})
	go func() {
		manager.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop waited on a sweep the tick no longer starts")
	}
}

func settlingManager(t *testing.T, sweeper *recordingSweeper, budget int64) (*Manager, *fakeSettlementSource, *callLog, store.DevshardRecord) {
	t.Helper()
	cfg := config.Defaults()
	cfg.TimeoutSweep.BudgetPerTick = budget
	testStore := newFakeStore()
	record := store.DevshardRecord{EscrowID: "2", PrivateKeyEnv: "MODEL_A_KEY", Model: "model-a", Active: true}
	testStore.devshards[record.EscrowID] = record
	log := &callLog{}
	sweeper.settleLog = log
	settlementSource := &fakeSettlementSource{calls: log, buildInput: settlement.Message{EscrowID: 2}}
	txClient := &fakeTxClient{
		settleEscrowFn: func(ctx context.Context, signer *signing.Secp256k1Signer, input settlement.Message) (chain.SettleEscrowResult, error) {
			return chain.SettleEscrowResult{EscrowID: input.EscrowID}, nil
		},
	}
	deps := testManagerDeps(t, testStore, txClient, &fakeSnapshotSource{}, &cfg)
	deps.Settlement = settlementSource
	deps.Timeouts = sweeper
	return mustManager(t, deps), settlementSource, log, record
}

// Test flow:
//  1. Configure a sweep budget of 3 and a sweeper that applies one vote on the escrow being settled.
//  2. Settle the escrow without force.
//  3. Assert the settle succeeded, swept escrow 2 with the configured budget, and swept before it finalized.
func TestSettleVotesDueTimeoutsBeforeFinalizing(t *testing.T) {
	sweeper := &recordingSweeper{settleSwept: [3]int{1, 1, 0}}
	manager, _, log, record := settlingManager(t, sweeper, 3)

	_, err := manager.settle(context.Background(), record, false)

	require.NoError(t, err)
	escrowID, budget := sweeper.settleSweptWith()
	require.Equal(t, "2", escrowID)
	require.Equal(t, 3, budget)
	calls := log.snapshot()
	require.Less(t, slices.Index(calls, "SweepBeforeFinalize"), slices.Index(calls, "Finalize"))
	require.NotEqual(t, -1, slices.Index(calls, "SweepBeforeFinalize"))
}

// Test flow:
//  1. Table-driven: with a sweep budget of 3, a settle-time sweep that found the whole budget due with every vote applied, with one vote failed, with every vote failed, one that found less than the budget, and one that found less with a vote failed.
//  2. Settle the escrow without force on one manager and with force on another.
//  3. Assert the unforced settle defers as busy without finalizing while a full budget was due and a vote landed or while any vote failed, and the forced one always finalizes.
func TestAnUnforcedSettleWaitsWhileTheSweepSpentItsWholeBudget(t *testing.T) {
	testCases := []struct {
		name       string
		swept      [3]int
		wantDefers bool
	}{
		{name: "full budget applied", swept: [3]int{3, 3, 0}, wantDefers: true},
		{name: "full budget with a failed vote", swept: [3]int{3, 2, 1}, wantDefers: true},
		{name: "full budget all failed", swept: [3]int{3, 0, 3}, wantDefers: true},
		{name: "less than the budget due", swept: [3]int{2, 2, 0}, wantDefers: false},
		{name: "less than the budget with a failed vote", swept: [3]int{2, 1, 1}, wantDefers: true},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			unforced, unforcedLog, unforcedRecord := settlingFromFlush(t, newFlushSweeper(t, testCase.swept[1], testCase.swept[2], nil), 3)
			forced, forcedLog, forcedRecord := settlingFromFlush(t, newFlushSweeper(t, testCase.swept[1], testCase.swept[2], nil), 3)

			_, unforcedErr := unforced.settle(context.Background(), unforcedRecord, false)
			_, forcedErr := forced.settle(context.Background(), forcedRecord, true)

			if testCase.wantDefers {
				require.ErrorIs(t, unforcedErr, ErrDevshardBusy)
				require.NotContains(t, unforcedLog.snapshot(), "Finalize")
			} else {
				require.NoError(t, unforcedErr)
				require.Contains(t, unforcedLog.snapshot(), "Finalize")
			}
			require.NoError(t, forcedErr)
			require.Contains(t, forcedLog.snapshot(), "Finalize")
		})
	}
}

// Test flow:
//  1. Configure a sweep budget of 3, a settle-time sweep whose only due vote fails every time, and a clock the test moves.
//  2. Settle the escrow without force once a tick for three ticks, all within failedSweepRetryWindow of the first failure; assert each defers as busy without finalizing.
//  3. Move the clock to the end of that window and settle again; assert it finalizes and settles.
func TestAnUnforcedSettleRetriesAFailedVoteForABoundedTime(t *testing.T) {
	manager, log, record := settlingFromFlush(t, newFlushSweeper(t, 0, 1, nil), 3)
	firstFailure := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	clock := &testClock{now: firstFailure}
	manager.now = clock.read

	for range 3 {
		_, err := manager.settle(context.Background(), record, false)
		require.ErrorIs(t, err, ErrDevshardBusy)
		clock.now = clock.now.Add(TickInterval)
	}
	require.NotContains(t, log.snapshot(), "Finalize")
	clock.now = firstFailure.Add(failedSweepRetryWindow)
	_, err := manager.settle(context.Background(), record, false)

	require.NoError(t, err)
	require.Contains(t, log.snapshot(), "Finalize")
}

// Test flow:
//  1. Configure a sweep budget of 3 and a settle-time sweep that finds one vote due and is cancelled before it lands one, as shutdown does.
//  2. Settle the escrow with force on that context.
//  3. Assert the settle returns the context's error and never finalizes.
func TestASettleWhoseSweepWasCancelledDoesNotFinalize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager, log, record := settlingFromFlush(t, newFlushSweeper(t, 0, 0, cancel), 3)

	_, err := manager.settle(ctx, record, true)

	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, log.snapshot(), "Finalize")
}

// Test flow:
//  1. Configure a sweeper whose settle-time sweep fails to open the escrow's session.
//  2. Settle the escrow with force.
//  3. Assert the settle fails with the sweep's error and never finalizes.
func TestASettleWhoseSweepFailsDoesNotFinalize(t *testing.T) {
	openFailure := errors.New("session unavailable")
	sweeper := newFlushSweeper(t, 0, 0, nil)
	sweeper.settleErr = openFailure
	manager, log, record := settlingFromFlush(t, sweeper, 3)

	_, err := manager.settle(context.Background(), record, true)

	require.ErrorIs(t, err, openFailure)
	require.NotContains(t, log.snapshot(), "Finalize")
}

// Test flow:
//  1. Configure a sweep budget of 0, which turns the sweep off.
//  2. Settle the escrow without force.
//  3. Assert the settle succeeded without a settle-time sweep.
func TestSettleSkipsTheSweepWithoutABudget(t *testing.T) {
	sweeper := &recordingSweeper{settleSwept: [3]int{1, 1, 0}}
	manager, _, log, record := settlingManager(t, sweeper, 0)

	_, err := manager.settle(context.Background(), record, false)

	require.NoError(t, err)
	require.NotContains(t, log.snapshot(), "SweepBeforeFinalize")
}
