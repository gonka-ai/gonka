package chain

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Start the observer with a known phase and finish an attempt.
//  2. Return an empty JSON object for every subsequent epoch poll and a negative participant answer.
//  3. Require the watch to expire with an unknown disposition and no participant lookup.
func TestPoCActivityRemainsUnknownWhenEpochPhaseIsMissing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			participant = "gonka1executor"
			missing     = "{}"
		)
		stub := &pocCheckChain{phaseObserverStub: newPhaseObserverStub()}
		observer := pocActivityObserver(t, stub)
		defer observer.Stop()
		stub.setEpoch(http.StatusOK, missing)
		window := PoCWindow{Participant: participant, StartedAt: time.Now().Add(-time.Second), CompletedAt: time.Now()}
		results := make(chan PoCActivity, 1)
		require.True(t, observer.WatchPoCActivity(window, func(result PoCActivity) { results <- result }))
		require.Equal(t, PoCActivityUnknown, <-results)
		require.Zero(t, stub.reads.Load())
	})
}
