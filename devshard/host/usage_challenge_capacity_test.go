package host

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/storage"
	"devshard/types"
)

type pendingChallengeStore struct {
	*storage.Memory
	started chan uint64
}

func (store *pendingChallengeStore) LoadUsageChallengeVote(ctx context.Context, _ string, inferenceID uint64) ([]byte, error) {
	store.started <- inferenceID
	<-ctx.Done()
	return nil, ctx.Err()
}

// Test flow:
//  1. Hold vote reads open for distinct requests exceeding one session's verification capacity.
//  2. Join the first lookup while at capacity and cancel its original waiter.
//  3. Drain the workers and check the duplicate shared the lookup and the excess request was refused.
func TestVerifyUsageChallengeBoundsPendingLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requestCount = maxConcurrentAnswers + 1
		fixture := newUsageTestFixture(t, requestCount, nil)
		store := &pendingChallengeStore{Memory: fixture.store, started: make(chan uint64, requestCount)}
		fixture.host.store = store
		replies := make([]<-chan usageTestReply, requestCount)
		first, cancel := context.WithCancel(t.Context())
		const firstInference = 1
		replies[0] = callUsageTestHost(fixture.host, first, firstInference)
		synctest.Wait()
		for index := 1; index < requestCount; index++ {
			replies[index] = callUsageTestHost(fixture.host, t.Context(), uint64(index+1))
		}
		synctest.Wait()
		duplicate := callUsageTestHost(fixture.host, t.Context(), firstInference)
		synctest.Wait()
		cancel()
		require.ErrorIs(t, (<-replies[0]).err, context.Canceled)
		pending := len(store.started)
		fixture.host.Close()
		require.ErrorIs(t, (<-duplicate).err, context.Canceled)
		refusals := 0
		for _, reply := range replies[1:] {
			err := (<-reply).err
			if errors.Is(err, ErrAnswerBusy) {
				refusals++
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
		}
		require.Equal(t, requestCount-maxConcurrentAnswers, refusals)
		require.LessOrEqual(t, pending, maxConcurrentAnswers)
	})
}

// Test flow:
//  1. Save a signed answer and occupy all verification slots.
//  2. Require a busy response before lookup and the original answer after releasing capacity.
func TestVerifyUsageChallengeBoundsCachedLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inference = 1
		fixture := newUsageTestFixture(t, inference, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		answer, err := fixture.host.VerifyUsageChallenge(t.Context(), inference, nil, nil)
		require.NoError(t, err)
		var releases []func(bool)
		for index := range maxConcurrentAnswers {
			release, err := fixture.host.TryHold(uint64(index+1), types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
			require.NoError(t, err)
			releases = append(releases, release)
		}
		vote, err := fixture.host.VerifyUsageChallenge(t.Context(), inference, nil, nil)
		require.ErrorIs(t, err, ErrAnswerBusy)
		require.Nil(t, vote)
		for _, release := range releases {
			release(false)
		}
		replay, err := fixture.host.VerifyUsageChallenge(t.Context(), inference, nil, nil)
		require.NoError(t, err)
		require.True(t, proto.Equal(answer, replay))
	})
}
