package registry

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/types"
)

// Test flow:
//  1. Open two escrows on one schedule whose posting limit is one, and register three due votes: an older mark on the first escrow, a newer mark on the second, and a newest mark back on the first.
//  2. Move both floors past every mark.
//  3. Assert the votes run oldest mark first, across escrows, and the single place is the whole limit for whichever escrow is next.
func TestThePostingLimitRunsTheOldestMarkFirstAcrossEscrows(t *testing.T) {
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 1 }})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		schedule.Stop(ctx)
	})
	schedule.Open("1", timeouts.Lane{})
	schedule.Open("2", timeouts.Lane{})
	schedule.FloorMoved("1", 1)
	schedule.FloorMoved("2", 1)
	release := make(chan struct{})
	var order []string
	var mu sync.Mutex
	run := func(name string) func(context.Context) timeouts.Result {
		return func(context.Context) timeouts.Result {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			<-release
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		}
	}
	require.True(t, schedule.Register(timeouts.Action{EscrowID: "2", Nonce: 1, Kind: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, MarkMs: 200, Run: run("newer")}))
	require.True(t, schedule.Register(timeouts.Action{EscrowID: "1", Nonce: 1, Kind: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, MarkMs: 100, Run: run("oldest")}))
	require.True(t, schedule.Register(timeouts.Action{EscrowID: "1", Nonce: 2, Kind: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, MarkMs: 300, Run: run("newest")}))
	schedule.FloorMoved("1", 1_000)
	schedule.FloorMoved("2", 1_000)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 1
	}, 2*time.Second, time.Millisecond)
	close(release)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 3
	}, 2*time.Second, time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"oldest", "newer", "newest"}, order)
}
