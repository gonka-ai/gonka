package client

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"common/nodemanager/gen"
	"common/runtimeconfig/client/testserver"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeClock drives supervisor timers deterministically in tests.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	nextID uint64
	timers []*fakeTimer
}

type fakeTimer struct {
	id       uint64
	duration time.Duration
	deadline time.Time
	ch       chan time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	t := &fakeTimer{
		id:       c.nextID,
		duration: d,
		deadline: c.now.Add(d),
		ch:       make(chan time.Time, 1),
	}
	c.timers = append(c.timers, t)
	return t.ch
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var pending []*fakeTimer
	for _, t := range c.timers {
		if !t.deadline.After(c.now) {
			select {
			case t.ch <- c.now:
			default:
			}
		} else {
			pending = append(pending, t)
		}
	}
	c.timers = pending
	c.mu.Unlock()
}

// waitTimerArmed blocks until a timer of duration d is scheduled after afterID.
// Matching on duration and id ignores other clocks users (the chain refresh
// timer) and a timer that was already pending before this step. Advance drops
// a tick that has not been armed yet, and real-time sleeps do not move this clock.
func (c *fakeClock) waitTimerArmed(t *testing.T, d time.Duration, afterID uint64) uint64 {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if id, ok := c.timerArmedAfter(d, afterID); ok {
			return id
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timeout waiting for a %s timer armed after id %d", d, afterID)
	return 0
}

func (c *fakeClock) timerArmedAfter(d time.Duration, afterID uint64) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found uint64
	ok := false
	for _, timer := range c.timers {
		if timer.duration == d && timer.id > afterID && timer.deadline.Equal(c.now.Add(d)) {
			if !ok || timer.id < found {
				found = timer.id
				ok = true
			}
		}
	}
	return found, ok
}

// nextTimerAfter reports the soonest timer armed after afterID.
func (c *fakeClock) nextTimerAfter(afterID uint64) (id uint64, d time.Duration, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var best *fakeTimer
	for _, timer := range c.timers {
		if timer.id <= afterID {
			continue
		}
		if best == nil || timer.deadline.Before(best.deadline) || (timer.deadline.Equal(best.deadline) && timer.id < best.id) {
			cp := *timer
			best = &cp
		}
	}
	if best == nil {
		return 0, 0, false
	}
	d = best.deadline.Sub(c.now)
	if d < 0 {
		d = 0
	}
	return best.id, d, true
}

// advanceNextTimer waits until a timer is armed after afterID and fires it.
func (c *fakeClock) advanceNextTimer(t *testing.T, afterID uint64) uint64 {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		id, d, ok := c.nextTimerAfter(afterID)
		if ok {
			c.Advance(d)
			return id
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timeout waiting for a timer armed after id %d", afterID)
	return 0
}

// waitNextTimer waits until a timer is armed after afterID and leaves it pending.
func (c *fakeClock) waitNextTimer(t *testing.T, afterID uint64) uint64 {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		id, _, ok := c.nextTimerAfter(afterID)
		if ok {
			return id
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timeout waiting for a timer armed after id %d", afterID)
	return 0
}

// stepClockUntilSource advances one armed interval at a time until the
// supervisor reports want. Advance fires only timers that already exist, so a
// single jump of GRPCStale can run the stale check before a queued poll error
// is counted and then drop the rescheduled tick. Waiting for the next arm
// leaves the supervisor a gap in which that error is recorded.
func stepClockUntilSource(t *testing.T, clock *fakeClock, p AdaptiveProvider, interval time.Duration, want string) {
	t.Helper()
	var armed uint64
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p.ActiveSource() == want {
			return
		}
		id, ok := clock.timerArmedAfter(interval, armed)
		if !ok {
			time.Sleep(time.Millisecond)
			continue
		}
		armed = id
		clock.Advance(interval)
	}
	t.Fatalf("timeout waiting for active source %q (got %q)", want, p.ActiveSource())
}

// scriptNMClient returns scripted errors or configs per call index.
type scriptNMClient struct {
	gen.NodeManagerClient
	mu       sync.Mutex
	handlers []func() (*gen.GetRuntimeConfigResponse, error)
	calls    atomic.Int32
}

func (c *scriptNMClient) GetRuntimeConfig(ctx context.Context, in *gen.GetRuntimeConfigRequest, opts ...grpc.CallOption) (*gen.GetRuntimeConfigResponse, error) {
	c.mu.Lock()
	idx := int(c.calls.Add(1) - 1)
	var fn func() (*gen.GetRuntimeConfigResponse, error)
	if idx < len(c.handlers) {
		fn = c.handlers[idx]
	} else if len(c.handlers) > 0 {
		fn = c.handlers[len(c.handlers)-1]
	} else {
		fn = func() (*gen.GetRuntimeConfigResponse, error) {
			return nil, status.Error(codes.Unavailable, "no handler")
		}
	}
	c.mu.Unlock()
	return fn()
}

func adaptiveTestConfig(t *testing.T, clock *fakeClock, client gen.NodeManagerClient, fetcher *fakeFetcher) AdaptiveConfig {
	t.Helper()
	floor := time.Duration(0)
	return AdaptiveConfig{
		GRPC: Config{
			Client:              client,
			ServerMaxWait:       10 * time.Millisecond,
			ClientDeadlineSlack: 10 * time.Millisecond,
			ErrorBackoffMin:     5 * time.Millisecond,
			ErrorBackoffMax:     15 * time.Millisecond,
			UnchangedRetryFloor: &floor,
			Clock:               clock,
		},
		Chain: ChainConfig{
			Fetcher:         fetcher,
			RefreshInterval: 20 * time.Millisecond,
			InitialTimeout:  50 * time.Millisecond,
			Clock:           clock,
		},
		GRPCStale:          80 * time.Millisecond,
		GRPCReprobe:        30 * time.Millisecond,
		FailbackProbes:     2,
		ProbeTimeout:       50 * time.Millisecond,
		StaleCheckInterval: 10 * time.Millisecond,
		Log:                slog.Default(),
		Clock:              clock,
	}
}

func cleanupAdaptive(t *testing.T, cancel context.CancelFunc, p AdaptiveProvider) {
	t.Helper()
	t.Cleanup(func() {
		cancel()
		done := make(chan struct{})
		go func() {
			p.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Log("adaptive provider shutdown timed out")
		}
		waitForRunnersExit()
	})
}

func waitActiveSource(t *testing.T, p AdaptiveProvider, want string, max time.Duration) {
	t.Helper()
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		if p.ActiveSource() == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for active source %q (got %q)", want, p.ActiveSource())
}

func TestAdaptive_BootUnimplemented_StartsChain(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	client := &scriptNMClient{
		handlers: []func() (*gen.GetRuntimeConfigResponse, error){
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unimplemented, "not implemented")
			},
		},
	}
	fetcher := &fakeFetcher{
		responses: []fakeFetchResponse{
			{snap: Snapshot{ParamsBlockHeight: 100, CurrentEpochID: 3, LogprobsMode: "raw"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	p, err := NewAdaptive(ctx, adaptiveTestConfig(t, clock, client, fetcher))
	require.NoError(t, err)
	cleanupAdaptive(t, cancel, p)

	waitActiveSource(t, p, SourceActiveChain, 2*time.Second)
	// startChain flips the active source before its initial fetch applies, so
	// wait for the snapshot instead of reading it right after the switch.
	snap := waitChainHeight(t, p, 100)
	assert.Equal(t, int64(100), snap.ParamsBlockHeight)
}

func TestAdaptive_FailbackAfterDapiUpgrade(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	okResp := func() (*gen.GetRuntimeConfigResponse, error) {
		return &gen.GetRuntimeConfigResponse{
			Config: TestRuntimeConfigProto(50, 2, "raw"),
		}, nil
	}
	client := &scriptNMClient{
		handlers: []func() (*gen.GetRuntimeConfigResponse, error){
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unimplemented, "not implemented")
			},
			okResp, okResp,
		},
	}
	fetcher := &fakeFetcher{
		responses: []fakeFetchResponse{
			{snap: Snapshot{ParamsBlockHeight: 10, CurrentEpochID: 1, LogprobsMode: "raw"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cfg := adaptiveTestConfig(t, clock, client, fetcher)
	// Chain refresh must not share the supervisor clock. Its 20ms timer is
	// always due on a 30ms reprobe advance, and Advance before the next
	// reprobe timer is armed drops that tick. Real sleeps do not move this clock.
	cfg.Chain.Clock = realClock{}
	p, err := NewAdaptive(ctx, cfg)
	require.NoError(t, err)
	cleanupAdaptive(t, cancel, p)

	waitActiveSource(t, p, SourceActiveChain, 2*time.Second)
	waitCalls(t, client, 1) // boot probe

	var armed uint64
	armed = clock.waitTimerArmed(t, cfg.GRPCReprobe, armed)
	clock.Advance(cfg.GRPCReprobe)
	waitCalls(t, client, 2) // first healthy probe; streak is not enough yet

	armed = clock.waitTimerArmed(t, cfg.GRPCReprobe, armed)
	clock.Advance(cfg.GRPCReprobe)
	waitCalls(t, client, 3)

	waitActiveSource(t, p, SourceActiveGRPC, 3*time.Second)
	waitForHeight(t, p, 50)
}

func TestAdaptive_FailoverOnGRPCStale(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	client := &scriptNMClient{
		handlers: []func() (*gen.GetRuntimeConfigResponse, error){
			// Boot probe: RPC works (does not apply).
			func() (*gen.GetRuntimeConfigResponse, error) {
				return &gen.GetRuntimeConfigResponse{Unchanged: true}, nil
			},
			// First long-poll apply.
			func() (*gen.GetRuntimeConfigResponse, error) {
				return &gen.GetRuntimeConfigResponse{
					Config: TestRuntimeConfigProto(20, 1, "raw"),
				}, nil
			},
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unavailable, "dapi down")
			},
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unavailable, "dapi down")
			},
		},
	}
	fetcher := &fakeFetcher{
		responses: []fakeFetchResponse{
			{snap: Snapshot{ParamsBlockHeight: 200, CurrentEpochID: 9, LogprobsMode: "raw"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cfg := adaptiveTestConfig(t, clock, client, fetcher)
	p, err := NewAdaptive(ctx, cfg)
	require.NoError(t, err)
	cleanupAdaptive(t, cancel, p)

	waitForHeight(t, p, 20)
	waitActiveSource(t, p, SourceActiveGRPC, time.Second)

	stepClockUntilSource(t, clock, p, cfg.StaleCheckInterval, SourceActiveChain)
	snap := waitChainHeight(t, p, 200)
	assert.Equal(t, uint64(9), snap.CurrentEpochID)
}

func TestAdaptive_UnimplementedMidRun_SwitchesChain(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	client := &scriptNMClient{
		handlers: []func() (*gen.GetRuntimeConfigResponse, error){
			func() (*gen.GetRuntimeConfigResponse, error) {
				return &gen.GetRuntimeConfigResponse{
					Config: TestRuntimeConfigProto(5, 1, "raw"),
				}, nil
			},
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unimplemented, "gone")
			},
		},
	}
	fetcher := &fakeFetcher{
		responses: []fakeFetchResponse{
			{snap: Snapshot{ParamsBlockHeight: 99, CurrentEpochID: 4, LogprobsMode: "raw"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	p, err := NewAdaptive(ctx, adaptiveTestConfig(t, clock, client, fetcher))
	require.NoError(t, err)
	cleanupAdaptive(t, cancel, p)

	waitForHeight(t, p, 5)
	// Wait for second poll to return Unimplemented.
	waitActiveSource(t, p, SourceActiveChain, 3*time.Second)
}

func TestAdaptive_OnlyOneRunnerApplies(t *testing.T) {
	srv := testserver.New()
	srv.SetHandlers(
		testserver.FullConfig(TestRuntimeConfigProto(10, 1, "raw")),
		testserver.FullConfig(TestRuntimeConfigProto(11, 2, "raw")),
	)
	grpcClient := testserver.Dial(t, srv)

	clock := newFakeClock(time.Unix(0, 0))
	inner := &fakeFetcher{
		responses: []fakeFetchResponse{
			{snap: Snapshot{ParamsBlockHeight: 500, CurrentEpochID: 8, LogprobsMode: "raw"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cfg := adaptiveTestConfig(t, clock, grpcClient, inner)
	p, err := NewAdaptive(ctx, cfg)
	require.NoError(t, err)
	cleanupAdaptive(t, cancel, p)

	waitForHeight(t, p, 10)
	before := inner.Calls()

	clock.Advance(100 * time.Millisecond)
	time.Sleep(30 * time.Millisecond)

	// gRPC active: chain fetcher should not be polled.
	assert.Equal(t, before, inner.Calls())
	assert.Equal(t, SourceActiveGRPC, p.ActiveSource())
}

func TestAdaptive_RoundTrip_GRPCChainGRPC(t *testing.T) {
	// Supervisor timers and the gRPC runner's error backoff must not share a
	// clock. Stepping the stale interval would otherwise release that backoff,
	// and the following ok apply would clear the error count before GRPCStale
	// elapses.
	sup := newFakeClock(time.Unix(0, 0))
	grpcClock := newFakeClock(time.Unix(0, 0))
	okAt50 := func() (*gen.GetRuntimeConfigResponse, error) {
		return &gen.GetRuntimeConfigResponse{
			Config: TestRuntimeConfigProto(50, 3, "raw"),
		}, nil
	}
	client := &scriptNMClient{
		handlers: []func() (*gen.GetRuntimeConfigResponse, error){
			func() (*gen.GetRuntimeConfigResponse, error) {
				return &gen.GetRuntimeConfigResponse{Unchanged: true}, nil
			},
			func() (*gen.GetRuntimeConfigResponse, error) {
				return &gen.GetRuntimeConfigResponse{
					Config: TestRuntimeConfigProto(20, 1, "raw"),
				}, nil
			},
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unavailable, "down")
			},
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unavailable, "down")
			},
			okAt50, okAt50, okAt50,
		},
	}
	fetcher := &fakeFetcher{
		responses: []fakeFetchResponse{
			{snap: Snapshot{ParamsBlockHeight: 200, CurrentEpochID: 9, LogprobsMode: "raw"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cfg := adaptiveTestConfig(t, sup, client, fetcher)
	cfg.GRPC.Clock = grpcClock
	p, err := NewAdaptive(ctx, cfg)
	require.NoError(t, err)
	cleanupAdaptive(t, cancel, p)

	waitForHeight(t, p, 20)
	waitActiveSource(t, p, SourceActiveGRPC, time.Second)

	// Boot probe, the height-20 apply, then both scripted Unavailable polls.
	// Leave the runner parked on grpcClock so the ok handlers stay for the
	// failback probes.
	waitCalls(t, client, 3)
	grpcClock.advanceNextTimer(t, 0)
	waitCalls(t, client, 4)
	grpcClock.waitNextTimer(t, 0)

	stepClockUntilSource(t, sup, p, cfg.StaleCheckInterval, SourceActiveChain)
	stepClockUntilSource(t, sup, p, cfg.GRPCReprobe, SourceActiveGRPC)
	waitForHeight(t, p, 50)
}

func TestAdaptive_OnEpochChange_FiresOnceOnChainTransition(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	client := &scriptNMClient{
		handlers: []func() (*gen.GetRuntimeConfigResponse, error){
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unimplemented, "not implemented")
			},
		},
	}
	fetcher := &fakeFetcher{
		responses: []fakeFetchResponse{
			{snap: Snapshot{ParamsBlockHeight: 100, CurrentEpochID: 1, LogprobsMode: "raw"}},
			{snap: Snapshot{ParamsBlockHeight: 200, CurrentEpochID: 2, LogprobsMode: "raw"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cfg := adaptiveTestConfig(t, clock, client, fetcher)
	p, err := NewAdaptive(ctx, cfg)
	require.NoError(t, err)
	cleanupAdaptive(t, cancel, p)

	var transitions []struct{ old, new uint64 }
	var mu sync.Mutex
	unsub := p.OnEpochChange(func(oldE, newE uint64) {
		mu.Lock()
		transitions = append(transitions, struct{ old, new uint64 }{oldE, newE})
		mu.Unlock()
	})
	defer unsub()

	waitActiveSource(t, p, SourceActiveChain, 2*time.Second)
	waitChainHeight(t, p, 100)

	clock.Advance(cfg.Chain.RefreshInterval)
	time.Sleep(30 * time.Millisecond)
	waitChainHeight(t, p, 200)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, transitions, 1)
	assert.Equal(t, uint64(1), transitions[0].old)
	assert.Equal(t, uint64(2), transitions[0].new)
}

func TestAdaptive_FailbackHysteresis_NeedsConsecutiveProbes(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	ok := func() (*gen.GetRuntimeConfigResponse, error) {
		return &gen.GetRuntimeConfigResponse{Unchanged: true}, nil
	}
	fail := func() (*gen.GetRuntimeConfigResponse, error) {
		return nil, status.Error(codes.Unavailable, "nope")
	}
	client := &scriptNMClient{
		handlers: []func() (*gen.GetRuntimeConfigResponse, error){
			func() (*gen.GetRuntimeConfigResponse, error) {
				return nil, status.Error(codes.Unimplemented, "not implemented")
			},
			ok,     // reprobe 1 — streak 1, still chain
			fail,   // reprobe 2 — reset streak
			ok, ok, // reprobes 3–4 — failback to gRPC
		},
	}
	fetcher := &fakeFetcher{
		responses: []fakeFetchResponse{
			{snap: Snapshot{ParamsBlockHeight: 10, CurrentEpochID: 1, LogprobsMode: "raw"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cfg := adaptiveTestConfig(t, clock, client, fetcher)
	// Chain refresh must not share the supervisor clock. Its 20ms timer is
	// always due on a 30ms reprobe advance, and a deadline match there used
	// to let the test Advance before the next reprobe timer existed.
	cfg.Chain.Clock = realClock{}
	p, err := NewAdaptive(ctx, cfg)
	require.NoError(t, err)
	cleanupAdaptive(t, cancel, p)

	waitActiveSource(t, p, SourceActiveChain, 2*time.Second)
	waitCalls(t, client, 1) // boot probe

	var armed uint64
	armed = clock.waitTimerArmed(t, cfg.GRPCReprobe, armed)
	clock.Advance(cfg.GRPCReprobe)
	waitCalls(t, client, 2)
	armed = clock.waitTimerArmed(t, cfg.GRPCReprobe, armed)
	assert.Equal(t, SourceActiveChain, p.ActiveSource(), "one healthy probe must not fail back")

	clock.Advance(cfg.GRPCReprobe)
	waitCalls(t, client, 3)
	armed = clock.waitTimerArmed(t, cfg.GRPCReprobe, armed)
	assert.Equal(t, SourceActiveChain, p.ActiveSource(), "failed reprobe must reset streak")

	clock.Advance(cfg.GRPCReprobe)
	waitCalls(t, client, 4)
	clock.waitTimerArmed(t, cfg.GRPCReprobe, armed)
	clock.Advance(cfg.GRPCReprobe)
	waitCalls(t, client, 5)
	waitActiveSource(t, p, SourceActiveGRPC, 3*time.Second)
}

func waitCalls(t *testing.T, client *scriptNMClient, n int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if client.calls.Load() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timeout waiting for %d GetRuntimeConfig calls, got %d", n, client.calls.Load())
}
