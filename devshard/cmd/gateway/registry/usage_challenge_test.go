package registry

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/types"
	"devshard/user"
)

// Test flow:
//  1. Hold a draining escrow for an opening.
//  2. Check the request count and release the hold.
func TestUsageChallengeOpeningHoldsADrainingEscrowWithoutCountingARequest(t *testing.T) {
	session := newFakeSession("hostA")
	registry := New(Deps{
		ServingSessions: newSessions(map[string]*fakeSession{"1": session}).open,
		Timeouts:        timeouts.New(timeouts.Config{}),
		Now:             fixedClock(),
	})
	t.Cleanup(func() { require.NoError(t, registry.Close()) })
	mustAdd(t, registry, "1", "qwen")

	lane := registry.timeoutSink.(*timeoutLane)
	release, held := lane.HoldUsageChallenge("1")
	require.True(t, held)
	t.Cleanup(release)
	require.True(t, registry.IsBusy("1"))
	candidate, found := registry.Routable("1")
	require.True(t, found)
	require.Zero(t, candidate.ActiveUsers)
	require.NoError(t, registry.Retire("1"))
	require.Zero(t, session.closeCalls.Load())

	require.False(t, lane.RegisterUsageChallenge("1", 7, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM, 200, release))
	require.True(t, registry.IsBusy("1"))
	release()
	awaitDrainClose(t, registry, func() bool { return session.closeCalls.Load() == 1 })
	require.False(t, registry.IsBusy("1"))
}

// Test flow:
//  1. Request holds on absent and closing escrows.
//  2. Verify both requests are refused.
func TestUsageChallengeHoldRefusesMissingAndClosingEscrows(t *testing.T) {
	session := newFakeSession("hostA")
	registry := New(Deps{
		ServingSessions: newSessions(map[string]*fakeSession{"1": session}).open,
		Timeouts:        timeouts.New(timeouts.Config{}),
		Now:             fixedClock(),
	})
	t.Cleanup(func() { require.NoError(t, registry.Close()) })
	mustAdd(t, registry, "1", "qwen")
	_, releaseRequest, acquired := registry.Acquire("1")
	require.True(t, acquired)
	require.NoError(t, registry.Retire("1"))
	flushing, finishFlush := make(chan struct{}), make(chan struct{})
	session.onFlush = func() {
		close(flushing)
		<-finishFlush
	}

	releaseRequest()
	<-flushing
	lane := registry.timeoutSink.(*timeoutLane)
	releaseClosing, closing := lane.HoldUsageChallenge("1")
	releaseMissing, missing := lane.HoldUsageChallenge("missing")
	close(finishFlush)
	awaitDrainClose(t, registry, func() bool { return session.closeCalls.Load() == 1 })
	require.False(t, closing)
	require.False(t, missing)
	require.Nil(t, releaseClosing)
	require.Nil(t, releaseMissing)
}

// Test flow:
//  1. Send a session event through the timeout lane.
//  2. Compare the observer's event with the source.
func TestUsageChallengeLaneReportsTheSessionEvent(t *testing.T) {
	var reports []user.UsageChallengeEvent
	registry := New(Deps{
		Timeouts: timeouts.New(timeouts.Config{}),
		UsageChallenges: func(event user.UsageChallengeEvent) {
			reports = append(reports, event)
		},
	})
	event := user.UsageChallengeEvent{
		EscrowID: "1", Nonce: 7, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
		Stage: user.UsageChallengeSkipped, Detail: "hold_unavailable",
	}

	registry.timeoutSink.(*timeoutLane).ReportUsageChallenge(event)

	require.Equal(t, []user.UsageChallengeEvent{event}, reports)
}

// Test flow:
//  1. Cancel a registered dispute before polling starts.
//  2. Check both escrow holds are released.
func TestUsageChallengeCancellationBeforePollingReleasesBothHolds(t *testing.T) {
	session := newFakeSession("hostA")
	schedule := timeouts.New(timeouts.Config{Now: fixedClock()})
	events := make(chan user.UsageChallengeEvent, 1)
	registry := New(Deps{
		ServingSessions: newSessions(map[string]*fakeSession{"1": session}).open,
		Timeouts:        schedule,
		Now:             fixedClock(),
		UsageChallenges: func(event user.UsageChallengeEvent) { events <- event },
	})
	t.Cleanup(func() { require.NoError(t, registry.Close()) })
	mustAdd(t, registry, "1", "qwen")
	lane := registry.timeoutSink.(*timeoutLane)
	lane.Open("1")
	release, held := lane.HoldUsageChallenge("1")
	require.True(t, held)
	var releases atomic.Int64
	releaseShort := func() {
		releases.Add(1)
		release()
	}
	reason := types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM
	require.True(t, lane.RegisterUsageChallenge("1", 7, reason, 200, releaseShort))
	require.False(t, lane.RegisterUsageChallenge("1", 7, reason, 100, releaseShort))
	due, _, _ := schedule.Flush(t.Context(), "1", 8)
	require.Zero(t, due)
	require.True(t, registry.IsBusy("1"))
	require.Zero(t, releases.Load())
	require.NoError(t, registry.Retire("1"))
	require.True(t, registry.IsBusy("1"))

	lane.CancelUsageChallenge("1", 7, "ml_closed")
	_, _, _ = schedule.Flush(t.Context(), "1", 8)
	require.Len(t, events, 1)
	require.Equal(t, user.UsageChallengeEvent{
		EscrowID: "1", Nonce: 7, Reason: reason,
		Stage: user.UsageChallengeFinished, Detail: "ml_closed",
	}, <-events)
	require.EqualValues(t, 1, releases.Load())
	awaitDrainClose(t, registry, func() bool { return session.closeCalls.Load() == 1 })
	require.False(t, registry.IsBusy("1"))
}

// Test flow:
//  1. Register the same dispute during retries.
//  2. Check the original retry sequence survives.
func TestUsageChallengeDuplicateRegistrationKeepsTheRunningRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		session := newFakeSession("hostA")
		schedule := timeouts.New(timeouts.Config{})
		registry := New(Deps{
			ServingSessions: newSessions(map[string]*fakeSession{"1": session}).open,
			Timeouts:        schedule,
			Now:             time.Now,
		})
		defer func() { require.NoError(t, registry.Close()) }()
		defer schedule.Stop(ctx)
		mustAdd(t, registry, "1", "qwen")
		lane := registry.timeoutSink.(*timeoutLane)
		lane.Open("1")
		lane.FloorMoved("1", 1_000)

		started := make(chan time.Time, 3)
		finished := make(chan string, 1)
		finishSecond := make(chan struct{})
		var rounds, duplicateReleases atomic.Int64
		require.True(t, schedule.RegisterIfAbsent(timeouts.Action{
			EscrowID: "1", Nonce: 7, Kind: timeouts.UsageChallenge, MarkMs: 200, HoldRetries: true,
			Finished: func(detail string) { finished <- detail },
			Run: func(ctx context.Context) timeouts.Result {
				at := time.Now()
				round := rounds.Add(1)
				started <- at
				switch round {
				case 1:
					return timeouts.Result{Outcome: timeouts.Retry, RetryAt: at.Add(15 * time.Second)}
				case 2:
					select {
					case <-finishSecond:
						return timeouts.Result{Outcome: timeouts.Retry, RetryAt: at.Add(30 * time.Second)}
					case <-ctx.Done():
						return timeouts.Result{Detail: "rpc_canceled"}
					}
				default:
					return timeouts.Result{Detail: "no_signed_votes"}
				}
			},
		}))
		nextRound := func() time.Time {
			t.Helper()
			select {
			case at := <-started:
				return at
			case <-ctx.Done():
				require.NoError(t, ctx.Err(), "the registered round did not run")
				return time.Time{}
			}
		}
		first, second := nextRound(), nextRound()
		require.Equal(t, 15*time.Second, second.Sub(first))
		require.True(t, registry.IsBusy("1"))
		release, held := lane.HoldUsageChallenge("1")
		require.True(t, held)
		defer release()
		accepted := lane.RegisterUsageChallenge("1", 7, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM, 200, func() {
			duplicateReleases.Add(1)
			release()
		})
		close(finishSecond)
		require.False(t, accepted)
		release()
		require.Equal(t, 30*time.Second, nextRound().Sub(second))
		select {
		case detail := <-finished:
			require.Equal(t, "no_signed_votes", detail)
		case <-ctx.Done():
			require.NoError(t, ctx.Err(), "the original registration never finished")
		}
		schedule.Stop(ctx)
		require.EqualValues(t, 3, rounds.Load())
		require.Zero(t, duplicateReleases.Load())
		require.False(t, registry.IsBusy("1"))
	})
}

// Test flow:
//  1. Report a wait before and after applying an answer.
//  2. Check the returned retry times and the completion detail.
func TestUsageChallengePollKeepsItsActionWhileTheSessionWaits(t *testing.T) {
	now := fixedClock()
	registry := New(Deps{Timeouts: timeouts.New(timeouts.Config{Now: now}), Now: now})
	t.Cleanup(func() { require.NoError(t, registry.Close()) })
	polling := &usageChallengePolling{lane: registry.timeoutSink.(*timeoutLane)}

	wait := polling.stopped(user.UsageChallengePollResult{Outcome: user.UsageChallengePollWait, Detail: "floor_unknown"})
	require.Equal(t, timeouts.Wait, wait.Outcome)
	require.Equal(t, now().Add(registry.retryEvery()), wait.RetryAt)

	wait = polling.stopped(user.UsageChallengePollResult{Outcome: user.UsageChallengePollWait, Applied: true, Detail: "ml_history_pending"})
	require.Equal(t, timeouts.Wait, wait.Outcome)
	require.True(t, wait.Applied)

	done := polling.stopped(user.UsageChallengePollResult{Outcome: user.UsageChallengePollDone, Detail: "challenge_closed"})
	require.Equal(t, timeouts.Result{Detail: "challenge_closed"}, done)
}

// Test flow:
//  1. Register a challenge with the chain nonce cap still unknown and hold it for a flush.
//  2. Flush once and require the escrow to remain busy without releasing the opening.
//  3. Publish the cap and flush the missing inference to completion with a single release.
func TestUsageChallengeResumesAfterTheChainPublishesItsCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			nonce     = 1
			capacity  = 1000
			oneAction = 1
		)
		session, machine := floorGateSession(t, "v7")
		schedule := timeouts.New(timeouts.Config{})
		events := make(chan user.UsageChallengeEvent, 1)
		registry := New(Deps{
			ServingSessions: func(context.Context, string) (EscrowSession, error) {
				return keptOpenSession{EscrowSession: NewSessionHandle(session, machine)}, nil
			},
			Timeouts:        schedule,
			Now:             time.Now,
			UsageChallenges: func(event user.UsageChallengeEvent) { events <- event },
		})
		defer func() { require.NoError(t, registry.Close()) }()
		defer schedule.Stop(t.Context())
		mustAdd(t, registry, floorGateEscrowID, "qwen")
		lane := registry.timeoutSink.(*timeoutLane)
		lane.Open(floorGateEscrowID)
		unclaim := schedule.Claim(floorGateEscrowID, nonce)
		defer unclaim()
		release, held := lane.HoldUsageChallenge(floorGateEscrowID)
		require.True(t, held)
		var releases atomic.Int32
		require.True(t, lane.RegisterUsageChallenge(floorGateEscrowID, nonce, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM, 0, func() {
			releases.Add(1)
			release()
		}))
		flush := func() int {
			due, _, _ := schedule.Flush(t.Context(), floorGateEscrowID, oneAction)
			return due
		}
		require.Equal(t, oneAction, flush())
		require.True(t, registry.IsBusy(floorGateEscrowID))
		require.Empty(t, events)
		require.Zero(t, releases.Load())
		registry.ShareChainMaxNonce(capacity)
		require.Equal(t, oneAction, flush())
		require.Len(t, events, 1)
		require.Equal(t, user.UsageChallengeDetailInferenceSealed, (<-events).Detail)
		require.EqualValues(t, 1, releases.Load())
		require.Zero(t, flush())
		require.False(t, registry.IsBusy(floorGateEscrowID))
	})
}
