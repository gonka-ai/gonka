package queryapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/labstack/echo/v4"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"common/chain"
	"common/queryapi/gen"
)

// testClock is a clock the test moves by hand.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func testSharedRead(cfg sharedReadConfig) (*sharedRead[int], *testClock) {
	clock := &testClock{t: time.Unix(1_700_000_000, 0)}
	s := newSharedRead[int](cfg)
	s.now = clock.now
	return s, clock
}

var testReadConfig = sharedReadConfig{
	fresh:      10 * time.Second,
	usable:     10 * time.Second,
	retry:      2 * time.Second,
	loadLimit:  5 * time.Second,
	slots:      1,
	slotWait:   50 * time.Millisecond,
	maxWaiting: 1,
	maxKeys:    4,
}

func TestSharedRead_CallersThatMissTogetherShareOneLoad(t *testing.T) {
	s, _ := testSharedRead(testReadConfig)

	var loads atomic.Int64
	release := make(chan struct{})
	load := func(context.Context) (int, error) {
		loads.Add(1)
		<-release
		return 42, nil
	}

	const callers = 200
	var wg sync.WaitGroup
	results := make([]int, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = s.get(context.Background(), "k", load)
		}(i)
	}

	require.Eventually(t, func() bool { return loads.Load() == 1 }, time.Second, time.Millisecond)
	// Give the other callers time to arrive while the load is still running.
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, int64(1), loads.Load())
	for i := 0; i < callers; i++ {
		require.NoError(t, errs[i])
		require.Equal(t, 42, results[i])
	}
}

func TestSharedRead_FreshAnswerIsReusedThenReloaded(t *testing.T) {
	s, clock := testSharedRead(testReadConfig)

	var loads atomic.Int64
	load := func(context.Context) (int, error) { return int(loads.Add(1)), nil }

	v, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.Equal(t, 1, v)

	clock.advance(9 * time.Second)
	v, err = s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.Equal(t, 1, v, "inside the fresh window the stored answer is returned")
	require.Equal(t, int64(1), loads.Load())

	clock.advance(2 * time.Second)
	v, err = s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.Equal(t, 2, v, "past the fresh window the answer is loaded again")
}

func TestSharedRead_LateJoinerTakesTheAnswerJustStored(t *testing.T) {
	s, _ := testSharedRead(testReadConfig)

	_, err := s.get(context.Background(), "k", func(context.Context) (int, error) { return 1, nil })
	require.NoError(t, err)

	// A caller that saw no answer, and reaches the load only after the first
	// load has stored one, must not load again.
	r := <-s.startLoad(context.Background(), "k", func(context.Context) (int, error) {
		t.Error("loaded again although a fresh answer was stored")
		return 2, nil
	})
	require.NoError(t, r.Err)
	require.Equal(t, 1, r.Val.(int))
}

func TestSharedRead_OldAnswerIsServedWhileOneRefreshRuns(t *testing.T) {
	cfg := testReadConfig
	cfg.usable = time.Minute
	s, clock := testSharedRead(cfg)

	var loads atomic.Int64
	release := make(chan struct{})
	load := func(context.Context) (int, error) {
		n := loads.Add(1)
		if n > 1 {
			<-release
		}
		return int(n), nil
	}

	v, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.Equal(t, 1, v)

	clock.advance(20 * time.Second)

	// Past fresh, inside usable: every caller gets the old answer at once.
	for i := 0; i < 50; i++ {
		v, err = s.get(context.Background(), "k", load)
		require.NoError(t, err)
		require.Equal(t, 1, v)
	}
	require.Eventually(t, func() bool { return loads.Load() == 2 }, time.Second, time.Millisecond)
	time.Sleep(10 * time.Millisecond)
	require.Equal(t, int64(2), loads.Load(), "one refresh, however many callers")

	close(release)
	require.Eventually(t, func() bool {
		v, err := s.get(context.Background(), "k", load)
		return err == nil && v == 2
	}, time.Second, time.Millisecond)
}

func TestSharedRead_AnswerPastUsableIsNotServed(t *testing.T) {
	cfg := testReadConfig
	cfg.usable = time.Minute
	s, clock := testSharedRead(cfg)

	var loads atomic.Int64
	load := func(context.Context) (int, error) { return int(loads.Add(1)), nil }

	_, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)

	clock.advance(2 * time.Minute)
	v, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.Equal(t, 2, v)
}

func TestSharedRead_CallerHangingUpDoesNotStopTheLoad(t *testing.T) {
	s, _ := testSharedRead(testReadConfig)

	var loads atomic.Int64
	started := make(chan struct{})
	release := make(chan struct{})
	loadCtxErr := make(chan error, 1)
	load := func(ctx context.Context) (int, error) {
		loads.Add(1)
		close(started)
		<-release
		loadCtxErr <- ctx.Err()
		return 7, nil
	}

	callerCtx, hangUp := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.get(callerCtx, "k", load)
		done <- err
	}()

	<-started
	hangUp()
	require.ErrorIs(t, <-done, context.Canceled)

	close(release)
	require.NoError(t, <-loadCtxErr, "the load's context is not the caller's")

	// The answer the abandoned caller started is there for the next one.
	require.Eventually(t, func() bool {
		v, err := s.get(context.Background(), "k", func(context.Context) (int, error) {
			loads.Add(1)
			return 0, errors.New("must not load again")
		})
		return err == nil && v == 7
	}, time.Second, time.Millisecond)
	require.Equal(t, int64(1), loads.Load())
}

func TestSharedRead_LoadIsBoundedByLoadLimit(t *testing.T) {
	cfg := testReadConfig
	cfg.loadLimit = 20 * time.Millisecond
	s, _ := testSharedRead(cfg)

	_, err := s.get(context.Background(), "k", func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestSharedRead_CallerStopsWaitingAfterCallerWait(t *testing.T) {
	cfg := testReadConfig
	cfg.callerWait = 30 * time.Millisecond
	s, _ := testSharedRead(cfg)

	// A load that does not look at its context, as a query over CometBFT RPC
	// does not: the load limit cannot end it.
	var loads atomic.Int64
	release := make(chan struct{})
	load := func(context.Context) (int, error) {
		loads.Add(1)
		<-release
		return 7, nil
	}

	_, err := s.get(context.Background(), "k", load)
	require.ErrorIs(t, err, errChainReadBusy)

	// The next caller joins the same load and is let go the same way.
	_, err = s.get(context.Background(), "k", load)
	require.ErrorIs(t, err, errChainReadBusy)
	require.Equal(t, int64(1), loads.Load(), "no second load behind one that is stuck")

	// When the load ends, its answer is there for the next caller.
	close(release)
	require.Eventually(t, func() bool {
		v, err := s.get(context.Background(), "k", load)
		return err == nil && v == 7
	}, time.Second, time.Millisecond)
	require.Equal(t, int64(1), loads.Load())
}

func TestSharedRead_FailureIsReturnedUntilRetry(t *testing.T) {
	s, clock := testSharedRead(testReadConfig)

	boom := errors.New("chain unavailable")
	var loads atomic.Int64
	load := func(context.Context) (int, error) {
		if loads.Add(1) == 1 {
			return 0, boom
		}
		return 5, nil
	}

	_, err := s.get(context.Background(), "k", load)
	require.ErrorIs(t, err, boom)

	clock.advance(time.Second)
	_, err = s.get(context.Background(), "k", load)
	require.ErrorIs(t, err, boom, "inside the retry window the failure is returned without a load")
	require.Equal(t, int64(1), loads.Load())

	clock.advance(2 * time.Second)
	v, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.Equal(t, 5, v)
}

func TestSharedRead_OnlyTheFirstStaleCallerStartsTheRefresh(t *testing.T) {
	cfg := testReadConfig
	cfg.usable = time.Minute
	s, clock := testSharedRead(cfg)

	var loads atomic.Int64
	release := make(chan struct{})
	load := func(context.Context) (int, error) {
		n := loads.Add(1)
		if n > 1 {
			<-release
		}
		return int(n), nil
	}
	refreshing := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.entries["k"].refreshing
	}

	_, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.False(t, refreshing())

	clock.advance(20 * time.Second)
	for i := 0; i < 1000; i++ {
		v, err := s.get(context.Background(), "k", load)
		require.NoError(t, err)
		require.Equal(t, 1, v)
	}
	require.True(t, refreshing(), "the refresh is marked as running, so later callers start nothing")
	require.Eventually(t, func() bool { return loads.Load() == 2 }, time.Second, time.Millisecond)

	close(release)
	require.Eventually(t, func() bool {
		v, err := s.get(context.Background(), "k", load)
		return err == nil && v == 2
	}, time.Second, time.Millisecond)
	require.False(t, refreshing(), "the new answer has no refresh behind it")
}

func TestSharedRead_AFailedRefreshCanBeTriedAgain(t *testing.T) {
	cfg := testReadConfig // retry is 2 seconds
	cfg.usable = time.Minute
	s, clock := testSharedRead(cfg)

	var loads atomic.Int64
	load := func(context.Context) (int, error) {
		switch loads.Add(1) {
		case 1:
			return 1, nil
		case 2:
			return 0, errors.New("chain unavailable")
		}
		return 3, nil
	}

	_, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)

	clock.advance(20 * time.Second)
	_, err = s.get(context.Background(), "k", load) // starts the refresh that fails
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return loads.Load() == 2 && !s.entries["k"].refreshing
	}, time.Second, time.Millisecond)

	// Past the retry window, still inside usable: the next caller starts a
	// refresh again, and this one succeeds.
	clock.advance(3 * time.Second)
	v, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.Equal(t, 1, v)
	require.Eventually(t, func() bool {
		v, err := s.get(context.Background(), "k", load)
		return err == nil && v == 3
	}, time.Second, time.Millisecond)
	require.Equal(t, int64(3), loads.Load())
}

func TestSharedRead_FailedRefreshKeepsTheOldAnswer(t *testing.T) {
	cfg := testReadConfig
	cfg.usable = time.Minute
	s, clock := testSharedRead(cfg)

	var loads atomic.Int64
	load := func(context.Context) (int, error) {
		if loads.Add(1) == 1 {
			return 1, nil
		}
		return 0, errors.New("chain unavailable")
	}

	_, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)

	clock.advance(20 * time.Second)
	v, err := s.get(context.Background(), "k", load)
	require.NoError(t, err)
	require.Equal(t, 1, v)
	require.Eventually(t, func() bool { return loads.Load() == 2 }, time.Second, time.Millisecond)

	// The refresh failed. The old answer is still returned, and inside the
	// retry window no further load is started.
	time.Sleep(10 * time.Millisecond)
	for i := 0; i < 20; i++ {
		v, err = s.get(context.Background(), "k", load)
		require.NoError(t, err)
		require.Equal(t, 1, v)
	}
	require.Equal(t, int64(2), loads.Load())
}

func TestSharedRead_DifferentKeysShareTheSlots(t *testing.T) {
	cfg := testReadConfig
	cfg.slots = 2
	cfg.maxWaiting = 3
	cfg.maxKeys = 64
	s, _ := testSharedRead(cfg)

	var running, peak, loads atomic.Int64
	release := make(chan struct{})
	load := func(context.Context) (int, error) {
		loads.Add(1)
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		running.Add(-1)
		return 1, nil
	}

	const keys = 40
	var wg sync.WaitGroup
	var busy atomic.Int64
	for i := 0; i < keys; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.get(context.Background(), strconv.Itoa(i), load)
			if errors.Is(err, errChainReadBusy) {
				busy.Add(1)
			}
		}(i)
	}

	// Everything beyond the two slots is refused: at once past the waiting
	// line, or after slotWait inside it.
	require.Eventually(t, func() bool { return busy.Load() == keys-2 }, 2*time.Second, time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, int64(2), peak.Load(), "never more loads at once than slots")
	assert.Equal(t, int64(2), loads.Load())
}

func TestSharedRead_PanicInLoadBecomesAnError(t *testing.T) {
	s, _ := testSharedRead(testReadConfig)

	_, err := s.get(context.Background(), "k", func(context.Context) (int, error) {
		panic("boom")
	})
	var httpErr *echo.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusInternalServerError, httpErr.Code)
	require.NotContains(t, err.Error(), "boom", "the panic's text is not for the client")

	// The slot was given back.
	v, err := s.get(context.Background(), "other", func(context.Context) (int, error) { return 3, nil })
	require.NoError(t, err)
	require.Equal(t, 3, v)
}

func TestSharedRead_RemembersAtMostMaxKeys(t *testing.T) {
	cfg := testReadConfig
	cfg.maxKeys = 3
	s, clock := testSharedRead(cfg)

	for i := 0; i < 10; i++ {
		_, err := s.get(context.Background(), strconv.Itoa(i), func(context.Context) (int, error) { return i, nil })
		require.NoError(t, err)
		clock.advance(time.Millisecond)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	require.Len(t, s.entries, 3)
	for _, k := range []string{"7", "8", "9"} {
		require.Contains(t, s.entries, k, "the newest answers are the ones kept")
	}
}

func TestSharedRead_FailuresDoNotPushAnswersOut(t *testing.T) {
	cfg := testReadConfig
	cfg.maxKeys = 3
	s, clock := testSharedRead(cfg)

	for _, k := range []string{"a", "b", "c"} {
		_, err := s.get(context.Background(), k, func(context.Context) (int, error) { return 1, nil })
		require.NoError(t, err)
		clock.advance(time.Millisecond)
	}

	// A run over keys that fail, while every place holds an answer.
	for i := 0; i < 20; i++ {
		_, err := s.get(context.Background(), "missing-"+strconv.Itoa(i), func(context.Context) (int, error) {
			return 0, errors.New("not found")
		})
		require.Error(t, err)
		clock.advance(time.Millisecond)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	require.Len(t, s.entries, 3)
	for _, k := range []string{"a", "b", "c"} {
		require.Contains(t, s.entries, k, "the answers are still held")
	}
}

func TestSharedRead_AFailureGoesBeforeAnAnswer(t *testing.T) {
	cfg := testReadConfig
	cfg.maxKeys = 3
	s, clock := testSharedRead(cfg)

	ok := func(context.Context) (int, error) { return 1, nil }
	fail := func(context.Context) (int, error) { return 0, errors.New("not found") }

	_, _ = s.get(context.Background(), "old-answer", ok)
	clock.advance(time.Millisecond)
	_, _ = s.get(context.Background(), "failure", fail)
	clock.advance(time.Millisecond)
	_, _ = s.get(context.Background(), "new-answer", ok)
	clock.advance(time.Millisecond)

	// A fourth key needs a place. The remembered failure is newer than
	// "old-answer", and it is still the one that goes.
	_, err := s.get(context.Background(), "another-answer", ok)
	require.NoError(t, err)

	s.mu.Lock()
	defer s.mu.Unlock()
	require.Len(t, s.entries, 3)
	require.NotContains(t, s.entries, "failure")
	require.Contains(t, s.entries, "old-answer")
}

func TestSharedRead_LifetimeGivesOneAnswerItsOwnLifetime(t *testing.T) {
	s, clock := testSharedRead(testReadConfig) // fresh and usable are 10 seconds
	s.lifetime = func(v int, _ time.Duration) (time.Duration, time.Duration, bool) {
		if v == 100 {
			return time.Hour, time.Hour, true
		}
		return 0, 0, false
	}

	var loads atomic.Int64
	load := func(v int) func(context.Context) (int, error) {
		return func(context.Context) (int, error) {
			loads.Add(1)
			return v, nil
		}
	}

	_, err := s.get(context.Background(), "kept", load(100))
	require.NoError(t, err)
	_, err = s.get(context.Background(), "ordinary", load(1))
	require.NoError(t, err)
	require.Equal(t, int64(2), loads.Load())

	// Well past the config's 10 seconds, inside the hour.
	clock.advance(59 * time.Minute)

	v, err := s.get(context.Background(), "kept", load(100))
	require.NoError(t, err)
	require.Equal(t, 100, v)
	require.Equal(t, int64(2), loads.Load(), "the kept answer needs no load")

	_, err = s.get(context.Background(), "ordinary", load(1))
	require.NoError(t, err)
	require.Equal(t, int64(3), loads.Load(), "the ordinary answer is loaded again")

	// Past the hour the kept answer is loaded again too.
	clock.advance(2 * time.Minute)
	_, err = s.get(context.Background(), "kept", load(100))
	require.NoError(t, err)
	require.Equal(t, int64(4), loads.Load())
}

func TestSharedRead_LifetimeSeesHowLongTheLoadTook(t *testing.T) {
	s, clock := testSharedRead(testReadConfig)
	var seen time.Duration
	s.lifetime = func(_ int, took time.Duration) (time.Duration, time.Duration, bool) {
		seen = took
		return 0, 0, false
	}

	_, err := s.get(context.Background(), "k", func(context.Context) (int, error) {
		clock.advance(7 * time.Second) // the load takes seven seconds
		return 1, nil
	})
	require.NoError(t, err)
	require.Equal(t, 7*time.Second, seen)
}

func TestSharedRead_TheAnswerClosestToExpiryGoesFirst(t *testing.T) {
	cfg := testReadConfig
	cfg.maxKeys = 2
	s, clock := testSharedRead(cfg)
	s.lifetime = func(v int, _ time.Duration) (time.Duration, time.Duration, bool) {
		if v == 100 {
			return time.Hour, time.Hour, true
		}
		return 0, 0, false
	}
	load := func(v int) func(context.Context) (int, error) {
		return func(context.Context) (int, error) { return v, nil }
	}

	_, _ = s.get(context.Background(), "long-lived", load(100)) // loaded first, an hour left
	clock.advance(time.Second)
	_, _ = s.get(context.Background(), "short-lived", load(1)) // loaded later, seconds left
	clock.advance(time.Second)
	_, _ = s.get(context.Background(), "new", load(1))

	s.mu.Lock()
	defer s.mu.Unlock()
	require.Contains(t, s.entries, "long-lived")
	require.NotContains(t, s.entries, "short-lived")
}

func TestParticipantsLifetime_FollowsTheScanTime(t *testing.T) {
	cases := []struct {
		name   string
		took   time.Duration
		fresh  time.Duration
		usable time.Duration
	}{
		// No old answer is served on a small chain: past the minimum, the
		// next caller waits for a new scan.
		{"a test chain, milliseconds", 5 * time.Millisecond, time.Second, time.Second},
		{"a small chain, half a second", 500 * time.Millisecond, 15 * time.Second, 15 * time.Second},
		{"a large chain, a quick scan", 6 * time.Second, 3 * time.Minute, 6 * time.Minute},
		{"a large chain, a slow scan", 9 * time.Second, 4*time.Minute + 30*time.Second, 9 * time.Minute},
		{"a loaded node", 40 * time.Second, 5 * time.Minute, 10 * time.Minute},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fresh, usable, ok := participantsLifetime(gen.ParticipantsResponse{}, c.took)
			require.True(t, ok)
			require.Equal(t, c.fresh, fresh)
			require.Equal(t, c.usable, usable)
		})
	}
}

// endlessParticipants answers every page with one more page to read, and does
// not look at the context, as a query over CometBFT RPC does not.
type endlessParticipants struct {
	chain.InferenceClient

	pages     atomic.Int64
	afterPage func()
}

func (f *endlessParticipants) ParticipantsWithBalances(context.Context, *inferencetypes.QueryParticipantsWithBalancesRequest, ...grpc.CallOption) (*inferencetypes.QueryParticipantsWithBalancesResponse, error) {
	f.pages.Add(1)
	if f.afterPage != nil {
		defer f.afterPage()
	}
	return &inferencetypes.QueryParticipantsWithBalancesResponse{
		BlockHeight: 100,
		Pagination:  &query.PageResponse{NextKey: []byte("more")},
	}, nil
}

type endlessChain struct {
	settledChain
	participants *endlessParticipants
}

func (c *endlessChain) InferenceQueryClient() chain.InferenceClient { return c.participants }

func TestScanParticipants_StopsAtItsDeadlineBetweenPages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The deadline passes while the third page is being read.
	c := &endlessChain{participants: &endlessParticipants{}}
	c.participants.afterPage = func() {
		if c.participants.pages.Load() == 3 {
			cancel()
		}
	}

	_, err := NewHandlers(c).scanParticipants(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int64(3), c.participants.pages.Load(), "no page is asked for after the deadline")
}

func TestSharedReadError_BusyIs503WithRetryAfter(t *testing.T) {
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

	err := sharedReadError(c, errChainReadBusy)

	var httpErr *echo.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusServiceUnavailable, httpErr.Code)
	require.Equal(t, "1", rec.Header().Get(echo.HeaderRetryAfter))
}
