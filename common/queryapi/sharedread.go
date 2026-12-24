package queryapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/labstack/echo/v4"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"golang.org/x/sync/singleflight"

	"common/logging"
)

// errChainReadBusy is returned when a read would have to start a new chain
// query and every slot for that is taken, and when a caller has waited
// callerWait for a load that is still running.
var errChainReadBusy = errors.New("chain queries busy")

// sharedReadConfig sets how one sharedRead behaves.
type sharedReadConfig struct {
	// fresh: an answer younger than this is returned as it is.
	fresh time.Duration
	// usable: an older answer is still returned, and one refresh is started
	// behind it, until it reaches this age. After that a caller waits for a
	// new answer.
	usable time.Duration
	// retry: after a failed load, callers get that error for this long before
	// another load is tried.
	retry time.Duration
	// loadLimit is the deadline of one load's context. The load runs detached
	// from its caller, so this is the only deadline it has. Over gRPC it ends
	// the query. Over CometBFT RPC, which the API container always uses and
	// edge-api uses as its fallback, the SDK client does not pass the context
	// to the call: a call in progress runs until the node answers or the
	// connection drops, and only a check between two calls sees the deadline.
	loadLimit time.Duration
	// callerWait is how long a caller waits for a load before it is told the
	// chain is busy. The load goes on and its answer is stored for the next
	// caller. This is what bounds a caller when the node is slow. 0 leaves the
	// caller waiting for as long as its own request lives.
	callerWait time.Duration
	// slots is how many loads may run at once, over all keys.
	slots int
	// slotWait is how long a load waits for a slot before it gives up as busy.
	slotWait time.Duration
	// maxWaiting is how many loads may be waiting for a slot. One more is
	// refused at once, so distinct keys cannot pile up loads.
	maxWaiting int
	// maxKeys is how many keys are remembered.
	maxKeys int
}

// sharedRead answers many callers from one chain read.
//
// The reads behind it are costly for the node: a full participants scan takes
// seconds. With it:
//
//   - callers within the fresh window get the stored answer and reach no chain;
//   - callers that miss at the same moment wait for one load, not one each;
//   - the load does not stop when its first caller hangs up, so a load that
//     was started is finished and its answer reused;
//   - loads for different keys share a small number of slots.
type sharedRead[V any] struct {
	cfg sharedReadConfig
	now func() time.Time

	// lifetime, when set, may give one answer its own fresh and usable times in
	// place of the config's. It sees the answer and how long its load took.
	// ok false keeps the config's values.
	lifetime func(v V, took time.Duration) (fresh, usable time.Duration, ok bool)

	slots   chan struct{}
	waiting atomic.Int64
	flights singleflight.Group

	mu      sync.Mutex
	entries map[string]*sharedEntry[V]
}

type sharedEntry[V any] struct {
	value    V
	hasValue bool
	loadedAt time.Time
	// fresh and usable are this answer's own lifetime, set when it is stored.
	fresh  time.Duration
	usable time.Duration

	err      error
	failedAt time.Time

	// refreshing: a refresh behind this answer has been started and has not
	// ended. A successful refresh replaces the entry, which clears it.
	refreshing bool
}

func newSharedRead[V any](cfg sharedReadConfig) *sharedRead[V] {
	return &sharedRead[V]{
		cfg:     cfg,
		now:     time.Now,
		slots:   make(chan struct{}, cfg.slots),
		entries: make(map[string]*sharedEntry[V]),
	}
}

// get returns the answer for key, loading it with load when there is none to
// reuse. load receives a context that is not the caller's: it carries the
// caller's values but is cancelled only by the load limit.
func (s *sharedRead[V]) get(ctx context.Context, key string, load func(context.Context) (V, error)) (V, error) {
	var zero V

	now := s.now()
	s.mu.Lock()
	var (
		old           V
		haveOld       bool
		recentFailure error
		startRefresh  bool
	)
	if e := s.entries[key]; e != nil {
		if e.hasValue {
			age := now.Sub(e.loadedAt)
			if age < e.fresh {
				v := e.value
				s.mu.Unlock()
				return v, nil
			}
			if age < e.usable {
				old, haveOld = e.value, true
			}
		}
		if e.err != nil && now.Sub(e.failedAt) < s.cfg.retry {
			recentFailure = e.err
		}
		// Only the first caller in the stale window starts the refresh. The
		// others take the old answer and register nothing, so a slow refresh
		// does not collect one waiter per request.
		if haveOld && recentFailure == nil && !e.refreshing {
			e.refreshing = true
			startRefresh = true
		}
	}
	s.mu.Unlock()

	if haveOld {
		if startRefresh {
			done := s.startLoad(ctx, key, load)
			go func() {
				<-done
				s.refreshEnded(key)
			}()
		}
		return old, nil
	}
	if recentFailure != nil {
		return zero, recentFailure
	}

	// A nil channel never fires: without callerWait only the load and the
	// caller's own context end the wait.
	var waited <-chan time.Time
	if s.cfg.callerWait > 0 {
		wait := time.NewTimer(s.cfg.callerWait)
		defer wait.Stop()
		waited = wait.C
	}

	select {
	case r := <-s.startLoad(ctx, key, load):
		if r.Err != nil {
			return zero, r.Err
		}
		return r.Val.(V), nil
	case <-waited:
		// The load is not stopped and no second one is started: the next
		// caller joins it or finds its answer.
		return zero, errChainReadBusy
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// refreshEnded lets the next caller in the stale window start a refresh again.
// It matters when the refresh failed or was refused: a successful one stored a
// new entry already.
func (s *sharedRead[V]) refreshEnded(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[key]; e != nil {
		e.refreshing = false
	}
}

// startLoad starts the load for key, or joins the one already running.
func (s *sharedRead[V]) startLoad(ctx context.Context, key string, load func(context.Context) (V, error)) <-chan singleflight.Result {
	return s.flights.DoChan(key, func() (val any, err error) {
		// This runs outside the request's goroutine, where the server's
		// recover middleware does not reach. A panic here would end the process.
		defer func() {
			if r := recover(); r != nil {
				// The panic goes to the log. The caller gets a plain 500, so
				// its text does not reach the client.
				logging.Error("Shared chain read panicked", inferencetypes.Server,
					"key", key, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
				err = echo.NewHTTPError(http.StatusInternalServerError)
				s.storeFailure(key, err)
			}
		}()

		// A caller that missed just before another load stored its answer
		// arrives here after that load has ended. It takes the stored answer.
		if v, ok := s.freshValue(key); ok {
			return v, nil
		}

		release, err := s.takeSlot()
		if err != nil {
			// Not stored: a refused load says nothing about the key.
			return nil, err
		}
		defer release()

		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.loadLimit)
		defer cancel()

		started := s.now()
		v, err := load(loadCtx)
		if err != nil {
			s.storeFailure(key, err)
			return nil, err
		}
		s.storeValue(key, v, s.now().Sub(started))
		return v, nil
	})
}

func (s *sharedRead[V]) freshValue(key string) (V, bool) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[key]; e != nil && e.hasValue && now.Sub(e.loadedAt) < e.fresh {
		return e.value, true
	}
	var zero V
	return zero, false
}

func (s *sharedRead[V]) takeSlot() (release func(), err error) {
	release = func() { <-s.slots }

	select {
	case s.slots <- struct{}{}:
		return release, nil
	default:
	}

	if s.waiting.Add(1) > int64(s.cfg.maxWaiting) {
		s.waiting.Add(-1)
		return nil, errChainReadBusy
	}
	defer s.waiting.Add(-1)

	wait := time.NewTimer(s.cfg.slotWait)
	defer wait.Stop()
	select {
	case s.slots <- struct{}{}:
		return release, nil
	case <-wait.C:
		return nil, errChainReadBusy
	}
}

func (s *sharedRead[V]) storeValue(key string, v V, took time.Duration) {
	fresh, usable := s.cfg.fresh, s.cfg.usable
	if s.lifetime != nil {
		if f, u, ok := s.lifetime(v, took); ok {
			fresh, usable = f, u
		}
	}

	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.makeRoom(key, now, true)
	s.entries[key] = &sharedEntry[V]{value: v, hasValue: true, loadedAt: now, fresh: fresh, usable: usable}
}

// storeFailure records a failed load and keeps an earlier answer, which stays
// usable for as long as its own age allows. A failure for a new key is not
// recorded when that would push a stored answer out.
func (s *sharedRead[V]) storeFailure(key string, err error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[key]
	if e == nil {
		if !s.makeRoom(key, now, false) {
			return
		}
		e = &sharedEntry[V]{}
		s.entries[key] = e
	}
	e.err, e.failedAt = err, now
}

// makeRoom keeps the number of keys within maxKeys before key is added. It
// drops what can no longer be returned, then remembered failures, then
// answers; within each, the one that would expire first. An answer is dropped
// only to store another answer: a run over keys that fail cannot push the
// answers out. It reports whether key may be added. Callers hold s.mu.
func (s *sharedRead[V]) makeRoom(key string, now time.Time, forAnswer bool) bool {
	if _, ok := s.entries[key]; ok || len(s.entries) < s.cfg.maxKeys {
		return true
	}
	for k, e := range s.entries {
		if s.expires(e, now).IsZero() {
			delete(s.entries, k)
		}
	}
	for len(s.entries) >= s.cfg.maxKeys {
		var (
			dropKey      string
			dropIsAnswer bool
			dropExpires  time.Time
			found        bool
		)
		for k, e := range s.entries {
			isAnswer := s.hasUsableValue(e, now)
			t := s.expires(e, now)
			if !found || (dropIsAnswer && !isAnswer) || (dropIsAnswer == isAnswer && t.Before(dropExpires)) {
				dropKey, dropIsAnswer, dropExpires, found = k, isAnswer, t, true
			}
		}
		if !found || (dropIsAnswer && !forAnswer) {
			return false
		}
		delete(s.entries, dropKey)
	}
	return true
}

func (s *sharedRead[V]) hasUsableValue(e *sharedEntry[V], now time.Time) bool {
	return e.hasValue && now.Sub(e.loadedAt) < e.usable
}

// expires is when the last thing in the entry stops being returned: its
// answer, or its remembered failure. It is the zero time when nothing in the
// entry can be returned any more.
func (s *sharedRead[V]) expires(e *sharedEntry[V], now time.Time) time.Time {
	var t time.Time
	if s.hasUsableValue(e, now) {
		t = e.loadedAt.Add(e.usable)
	}
	if e.err != nil && now.Sub(e.failedAt) < s.cfg.retry {
		if until := e.failedAt.Add(s.cfg.retry); until.After(t) {
			t = until
		}
	}
	return t
}

// sharedReadError turns an error from sharedRead.get into the HTTP answer.
func sharedReadError(c echo.Context, err error) error {
	if errors.Is(err, errChainReadBusy) {
		c.Response().Header().Set(echo.HeaderRetryAfter, "1")
		return echo.NewHTTPError(http.StatusServiceUnavailable, errChainReadBusy.Error())
	}
	return grpcErrorToHTTP(err)
}
