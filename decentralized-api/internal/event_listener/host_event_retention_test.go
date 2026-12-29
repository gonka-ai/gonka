package event_listener

import (
	"fmt"
	"path/filepath"
	"testing"

	"decentralized-api/apiconfig"

	"github.com/stretchr/testify/require"
)

// retentionEpochStarts is the shared epoch calendar for Prune and catchUpTooOld.
var retentionEpochStarts = map[uint64]int64{0: 1, 1: 100, 2: 200, 3: 300, 4: 400}

func TestHostEventRetention_PruneAndCatchUpAgree(t *testing.T) {
	cases := []struct {
		current uint64
		epoch   uint64
		retain  bool
	}{
		{1, 0, true},
		{1, 1, true},
		{2, 0, false},
		{2, 1, true},
		{2, 2, true},
		{3, 0, false},
		{3, 1, false},
		{3, 2, true},
		{3, 3, true},
		{4, 1, false},
		{4, 2, false},
		{4, 3, true},
		{4, 4, true},
	}

	pruned := map[uint64]*dbStore{}
	feeds := map[uint64]*HostEventFeed{}
	for _, current := range []uint64{1, 2, 3, 4} {
		s, err := openSQLiteStore(filepath.Join(t.TempDir(), hostEventDBFile), fmt.Sprintf("retain-%d", current))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		s.generation = 1
		next := uint64(1)
		var prev int64
		for epoch := uint64(0); epoch <= current; epoch++ {
			h := retentionEpochStarts[epoch]
			_, err = s.AppendHeight(t.Context(), h, epoch, []apiconfig.HostEvent{blockOnly(h, epoch)}, at(s, next, prev))
			require.NoError(t, err)
			next++
			prev = h
		}
		require.NoError(t, s.Prune(t.Context(), current))
		pruned[current] = s

		starts := map[uint64]int64{}
		for epoch, start := range retentionEpochStarts {
			starts[epoch] = start
		}
		f, _, _ := newTestFeed(t, newFeedRPC(), mapEpochs{
			latestIdx: current, latestStart: retentionEpochStarts[current], ok: true, starts: starts,
		}, nil)
		feeds[current] = f
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("current_%d_epoch_%d", tc.current, tc.epoch), func(t *testing.T) {
			h := retentionEpochStarts[tc.epoch]
			_, found, _, err := pruned[tc.current].ResolveBlock(t.Context(), h)
			require.NoError(t, err)
			require.Equal(t, tc.retain, found, "Prune current=%d epoch=%d height=%d", tc.current, tc.epoch, h)

			tooOld, err := feeds[tc.current].catchUpTooOld(t.Context(), h)
			require.NoError(t, err)
			require.Equal(t, !tc.retain, tooOld, "catchUpTooOld current=%d epoch=%d height=%d", tc.current, tc.epoch, h)

			if tc.epoch < tc.current {
				last := retentionEpochStarts[tc.epoch+1] - 1
				tooOld, err = feeds[tc.current].catchUpTooOld(t.Context(), last)
				require.NoError(t, err)
				require.Equal(t, !tc.retain, tooOld, "catchUpTooOld current=%d epoch=%d last height=%d", tc.current, tc.epoch, last)
			}
		})
	}
}
