package user

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/storage"
	"devshard/types"
)

// closeCountingStore is a storage.Storage that records how many times Close is
// called. The embedded storage.Storage is intentionally nil: this fake exists
// only to prove that Session.Close releases the underlying store, which is the
// resource the per-runtime memory leak was failing to free. Embedding the
// interface keeps the fake conformant as storage.Storage grows, so the only
// method with real behavior is Close; any other call would nil-panic, which is
// the correct signal for an unexpected use of this inert fake.
type closeCountingStore struct {
	storage.Storage
	closeCalls int
}

func (s *closeCountingStore) Close() error {
	s.closeCalls++
	return nil
}

// TestSession_Close_ClosesUnderlyingStore proves the resource-release leg of the
// leak fix: closing a Session must close the storage it owns. The gateway-side
// tests prove rt.close() is now invoked on every automatic deactivation path;
// this proves that invocation actually frees the SQLite store the session holds.
func TestSession_Close_ClosesUnderlyingStore(t *testing.T) {
	store := &closeCountingStore{}
	session, _, _ := setupSessionWithOptions(t, 1, 1_000_000, 0, WithStorage(store))

	require.NoError(t, session.Close())
	require.Equal(t, 1, store.closeCalls, "Session.Close must close the injected storage exactly once")
}

type closeCountingHostClient struct {
	InProcessClient
	n int
}

func (c *closeCountingHostClient) Close() { c.n++ }

func TestSession_Close_ClosesHostClients(t *testing.T) {
	session, _, _ := setupSessionWithOptions(t, 1, 1_000_000, 0)
	c := &closeCountingHostClient{}
	session.clients[0] = c
	require.NoError(t, session.Close())
	require.Equal(t, 1, c.n)
}

// closeWatchSource is a HeaderTimeSource + HeaderTimeWatch that records how
// many deferred stamp-scan watchers are registered on it.
type closeWatchSource struct {
	mu        sync.Mutex
	listeners int
	cancelled int
}

func (c *closeWatchSource) HeaderTimeMs(uint64, []byte) (int64, error) {
	return 0, types.ErrHeaderPending
}

func (c *closeWatchSource) Watch(func()) func() {
	c.mu.Lock()
	c.listeners++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.listeners--
			c.cancelled++
			c.mu.Unlock()
		})
	}
}

func (c *closeWatchSource) counts() (listeners, cancelled int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listeners, c.cancelled
}

// TestSession_Close_CancelsStampWatch proves Session.Close cancels the state
// machine's deferred stamp-time watch, not only the session's own floor-gate
// watch, so a closed session no longer scans the shared header map.
//
// Test flow:
//  1. Build a session and point its machine at a counting watch source.
//  2. Assert both the session gate and the stamp scanner registered watchers.
//  3. Close the session and assert every watcher was cancelled and none left registered.
func TestSession_Close_CancelsStampWatch(t *testing.T) {
	session, _, _ := setupSessionWithOptions(t, 1, 1_000_000, 0)
	src := &closeWatchSource{}
	session.sm.SetHeaderTimes(src)
	before, _ := src.counts()
	require.GreaterOrEqual(t, before, 2, "session gate and stamp scanner both watch the shared map")

	require.NoError(t, session.Close())
	listeners, cancelled := src.counts()
	require.Zero(t, listeners, "the closed session's stamp scanner must be removed")
	require.Equal(t, before, cancelled)
}
