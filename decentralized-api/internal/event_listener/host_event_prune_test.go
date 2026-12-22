package event_listener

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHostEventFeed_PruneRollbackKeepsServing(t *testing.T) {
	epochs := &liveEpoch{idx: 1, start: 1}
	f, bo, ring := newTestFeed(t, newFeedRPC(), epochs, nil)
	s, _ := openFeedSQLite(t, f, "writer-delete-failure")
	bo.updateStatus(1, true)
	require.False(t, f.walk(t.Context()))

	_, err := s.db.Exec("CREATE TRIGGER reject_delete BEFORE DELETE ON host_events BEGIN SELECT RAISE(ABORT, 'delete failed'); END")
	require.NoError(t, err)
	s.loadErr = errors.New("a rolled-back delete must not reload the ring")
	epochs.idx = 6
	for height := int64(2); height <= 4; height++ {
		bo.updateStatus(height, true)
		require.False(t, f.walk(t.Context()))
		require.False(t, f.Stalled())
		require.True(t, f.RingRestored())
		require.Equal(t, height, f.EmittedHeight())
		require.Equal(t, 2, s.pruneCalls, "back off pruning independently of new blocks")
	}
	require.Equal(t, []int64{1, 2, 3, 4}, heightsOf(ringEvents(t, ring)))
	require.Equal(t, uint64(1), f.prunedEpoch)
	require.Equal(t, pruneRetryMin, f.pruneDelay)
	f.pruneRetryAt = time.Time{}
	bo.updateStatus(5, true)
	require.False(t, f.walk(t.Context()))
	require.Equal(t, 3, s.pruneCalls)
	require.Equal(t, 2*pruneRetryMin, f.pruneDelay)

	_, err = s.db.Exec("DROP TRIGGER reject_delete")
	require.NoError(t, err)
	f.pruneRetryAt = time.Time{}
	bo.updateStatus(6, true)
	require.False(t, f.walk(t.Context()))
	require.Equal(t, 4, s.pruneCalls)
	require.Equal(t, uint64(6), f.prunedEpoch)
	require.Zero(t, f.pruneDelay)
	require.True(t, f.pruneRetryAt.IsZero())
	require.Equal(t, []int64{2, 3, 4, 5, 6}, heightsOf(ringEvents(t, ring)))
	s.loadErr = nil
	snap, err := s.Load(t.Context())
	require.NoError(t, err)
	require.Equal(t, heightsOf(snap.Tail), heightsOf(ringEvents(t, ring)))
}

func TestHostEventFeed_PruneWriterLossRequiresRestore(t *testing.T) {
	f, bo, _ := newTestFeed(t, newFeedRPC(), defaultEpochs(), nil)
	s, _ := openFeedSQLite(t, f, "writer-prune-loss")
	s.onPrune = func() { s.stmtErr = errors.New("lost writer before prune") }
	bo.updateStatus(1, true)
	require.True(t, f.walk(t.Context()))
	require.False(t, f.RingRestored())
	require.True(t, f.Stalled())
	require.Nil(t, s.conn)

	s.onPrune = nil
	s.loadErr = errors.New("restore unavailable")
	require.True(t, f.walk(t.Context()))
	require.NotNil(t, s.conn)
	require.False(t, f.RingRestored())
	s.loadErr = nil
	require.False(t, f.walk(t.Context()))
	require.True(t, f.RingRestored())
	require.False(t, f.Stalled())
	require.Equal(t, int64(1), f.EmittedHeight())
}

func TestHostEventStore_PruneBoundaryReadRollsBackDelete(t *testing.T) {
	f, bo, ring := newTestFeed(t, newFeedRPC(), &liveEpoch{idx: 1, start: 1}, nil)
	s, _ := openFeedSQLite(t, f, "writer-boundary")
	bo.updateStatus(1, true)
	require.False(t, f.walk(t.Context()))

	// Make the generation unreadable as uint64 only after DELETE succeeds.
	_, err := s.db.Exec(`CREATE TRIGGER break_boundary AFTER DELETE ON host_events
		BEGIN UPDATE host_event_feed SET generation = -1 WHERE writer = OLD.writer; END`)
	require.NoError(t, err)
	_, err = s.Prune(t.Context(), 4)
	require.ErrorIs(t, err, errPruneDeferred)

	snap, err := s.Load(t.Context())
	require.NoError(t, err)
	require.Equal(t, ring.Generation(), snap.Generation)
	require.Equal(t, []int64{1}, heightsOf(snap.Tail))
}
