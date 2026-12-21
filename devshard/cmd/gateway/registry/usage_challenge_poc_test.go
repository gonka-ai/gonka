package registry

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/chain"
	"devshard/user"
)

type pocActivityStub struct {
	started  bool
	activity chain.PoCActivity
	window   chain.PoCWindow
}

func (s *pocActivityStub) WatchPoCActivity(window chain.PoCWindow, done func(chain.PoCActivity)) bool {
	s.window = window
	if s.started {
		done(s.activity)
	}
	return s.started
}

// Test flow:
//  1. Supply different chain activity results for an empty stream.
//  2. Check the opening decision for each result.
func TestEmptyStreamPoCDecidesFromChainFacts(t *testing.T) {
	check := user.UsageChallengePoCCheck{Participant: "gonka1executor", StartedAt: time.Unix(10, 0), CompletedAt: time.Unix(20, 0)}
	for _, tc := range []struct {
		name     string
		activity chain.PoCActivity
		want     user.UsageChallengePoCResult
	}{
		{name: "generation started", activity: chain.PoCGenerationStarted, want: user.UsageChallengePoCExplains},
		{name: "participant challenged", activity: chain.PoCParticipantChallenged, want: user.UsageChallengePoCExplains},
		{name: "no activity", activity: chain.PoCActivityNone, want: user.UsageChallengePoCDoesNotExplain},
		{name: "unknown", activity: chain.PoCActivityUnknown, want: user.UsageChallengePoCUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observer := &pocActivityStub{started: true, activity: tc.activity}
			var results []user.UsageChallengePoCResult

			require.True(t, NewEmptyStreamPoC(observer).CheckEmptyStream(check, func(result user.UsageChallengePoCResult) { results = append(results, result) }))

			require.Equal(t, []user.UsageChallengePoCResult{tc.want}, results)
			require.Equal(t, chain.PoCWindow{Participant: "gonka1executor", StartedAt: time.Unix(10, 0), CompletedAt: time.Unix(20, 0)}, observer.window)
		})
	}

	t.Run("stopped observer", func(t *testing.T) {
		require.False(t, NewEmptyStreamPoC(&pocActivityStub{}).CheckEmptyStream(check, func(user.UsageChallengePoCResult) {
			t.Error("a stopped observer must not report a result")
		}))
	})
}
