package testutil

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/storage"
	"devshard/types"
)

func MustMemoryStore(
	t testing.TB,
	escrowID string,
	creatorAddr string,
	config types.SessionConfig,
	group []types.SlotAssignment,
	initialBalance uint64,
) *storage.Memory {
	t.Helper()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       escrowID,
		EpochID:        1,
		Version:        SessionVersion(),
		CreatorAddr:    creatorAddr,
		Config:         config,
		Group:          group,
		InitialBalance: initialBalance,
	}))
	return store
}
