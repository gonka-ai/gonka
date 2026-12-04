package hostevents_test

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"common/nodemanager/gen"
	"devshard/chainoracle/blocks/headertime"
	"devshard/hostevents"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Test flow:
//  1. Serve one BLOCK, so dapi is the primary block writer, then fail every poll with DeadlineExceeded, as a dapi whose calls time out does.
//  2. Assert the feed stays live while the failures span less than three block intervals, and turns not live once they span three, on the gauge and in the log.
//  3. Serve a BLOCK again and assert the feed is live again.
func TestPoller_FailingPollsForThreeBlockIntervalsAreNotLive(t *testing.T) {
	clock := &stepClock{now: time.Unix(1_000, 0)}
	var n atomic.Int32
	third := make(chan struct{})
	release := make(chan struct{})
	logs := &syncBuffer{}
	timedOut := status.Error(codes.DeadlineExceeded, "dapi did not answer")
	block := func(height int64) *gen.GetHostEventsResponse {
		return &gen.GetHostEventsResponse{
			Generation: 1, NextCursor: uint64(height) + 1, SupportedKinds: blockKinds(),
			Events: []*gen.HostEvent{{
				Seq: uint64(height) + 1, Kind: gen.HostEventKind_HOST_EVENT_KIND_BLOCK,
				Block: &gen.BlockPayload{Height: height, Hash: []byte{byte(height)}, HeaderTimeUnixMs: 1_000 + int64(height)},
			}},
		}
	}
	srv := &fakeHostEventsServer{}
	srv.SetSticky(func(ctx context.Context, _ *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error) {
		switch n.Add(1) {
		case 1:
			return block(1), nil
		case 2:
			clock.Advance(2 * time.Second)
			return nil, timedOut
		case 3:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-third:
			}
			clock.Advance(time.Second)
			return nil, timedOut
		default:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
			return block(2), nil
		}
	})
	src := headertime.New(headertime.WithBlockInterval(time.Second))
	p := hostevents.NewPoller(hostevents.PollerConfig{
		Config: hostevents.Config{
			Client: dialFake(t, srv), ServerMaxWait: 20 * time.Millisecond, Clock: clock,
			ErrorBackoffMin: time.Millisecond, ErrorBackoffMax: 2 * time.Millisecond,
			Log: slog.New(slog.NewTextHandler(logs, nil)),
		},
		Source: src, BlocksVerified: true,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()

	require.Eventually(t, func() bool { return n.Load() >= 3 }, 2*time.Second, time.Millisecond)
	require.True(t, p.BlockFeedLive(), "two seconds of failed polls are less than three block intervals")
	require.Equal(t, float64(1), liveGauge(t))

	close(third)
	require.Eventually(t, func() bool { return n.Load() >= 4 }, 2*time.Second, time.Millisecond)
	require.False(t, p.BlockFeedLive(), "three block intervals without a BLOCK, every poll failing")
	require.Equal(t, float64(0), liveGauge(t))
	require.Contains(t, logs.String(), "hostevents: block feed not live")

	close(release)
	require.Eventually(t, func() bool { return p.BlockFeedLive() }, 2*time.Second, time.Millisecond)
	require.Equal(t, float64(1), liveGauge(t))
	cancel()
	<-done
}

// Test flow:
//  1. Fail every poll with DeadlineExceeded from the start, so dapi never answers and no BLOCK ever arrives.
//  2. Assert the feed, live when the poller is built, stays live after the first failed poll and turns not live once the failures span three block intervals.
func TestPoller_DapiThatNeverAnswersIsNotLiveAfterThreeBlockIntervals(t *testing.T) {
	clock := &stepClock{now: time.Unix(1_000, 0)}
	var n atomic.Int32
	second := make(chan struct{})
	timedOut := status.Error(codes.DeadlineExceeded, "dapi did not answer")
	srv := &fakeHostEventsServer{}
	srv.SetSticky(func(ctx context.Context, _ *gen.GetHostEventsRequest) (*gen.GetHostEventsResponse, error) {
		switch n.Add(1) {
		case 1:
			return nil, timedOut
		case 2:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-second:
			}
			clock.Advance(3 * time.Second)
			return nil, timedOut
		default:
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	p := hostevents.NewPoller(hostevents.PollerConfig{
		Config: hostevents.Config{
			Client: dialFake(t, srv), ServerMaxWait: 20 * time.Millisecond, Clock: clock,
			ErrorBackoffMin: time.Millisecond, ErrorBackoffMax: 2 * time.Millisecond,
		},
		Source: headertime.New(headertime.WithBlockInterval(time.Second)), BlocksVerified: true,
	})
	require.True(t, p.BlockFeedLive(), "a poller with a client starts live")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()

	require.Eventually(t, func() bool { return n.Load() >= 2 }, 2*time.Second, time.Millisecond)
	require.True(t, p.BlockFeedLive(), "one failed poll is not three block intervals")
	require.Equal(t, float64(1), liveGauge(t))

	close(second)
	require.Eventually(t, func() bool { return n.Load() >= 3 }, 2*time.Second, time.Millisecond)
	require.False(t, p.BlockFeedLive(), "three block intervals of failed polls and no BLOCK yet")
	require.Equal(t, float64(0), liveGauge(t))
	cancel()
	<-done
}
