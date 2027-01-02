package user

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/storage"
)

type closeCountingStore struct {
	storage.Storage
	closeCalls int
}

func (s *closeCountingStore) Close() error {
	s.closeCalls++
	return nil
}

// Test flow:
// 1. Close a session with a store.
// 2. Require the store closed.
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
