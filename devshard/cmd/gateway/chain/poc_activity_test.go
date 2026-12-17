package chain

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type pocCheckTransport struct{ handler http.Handler }

func (t pocCheckTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}

type pocCheckChain struct {
	*phaseObserverStub
	active   bool
	failures int32
	reads    atomic.Int32
}

func (s *pocCheckChain) ParticipantUnderPoCChallenge(_ context.Context, participant string) (bool, error) {
	if s.reads.Add(1) <= s.failures {
		return false, errors.New("chain read failed")
	}
	return s.active && participant == "gonka1executor", nil
}

func pocActivityObserver(t *testing.T, stub *pocCheckChain) *PhaseObserver {
	t.Helper()
	stub.setEpoch(http.StatusOK, observerEpochJSON(100, 1, EpochPhaseInference))
	stub.setParticipants(http.StatusOK, observerParticipantsJSON("gonka1executor", "http://executor.example", 5))
	observer, err := NewPhaseObserver(ObserverConfig{
		PublicAPIBaseURL: "http://public-api.example",
		Chain:            stub,
		HTTPClient:       &http.Client{Transport: pocCheckTransport{handler: stub.handler()}},
	})
	require.NoError(t, err)
	observer.versions = NewVersionsCache(observer.client, time.Minute, time.Now)
	observer.Start(context.Background())
	synctest.Wait()
	return observer
}

func TestPoCActivityWaitsForTwoSuccessfulPhasePolls(t *testing.T) {
	ordinaryPhase := observerEpochJSON(101, 1, EpochPhaseInference)
	for _, tc := range []struct {
		name            string
		epoch           string
		activeChallenge bool
		readFailures    int32
		want            PoCActivity
		reads           int32
	}{
		{name: "regular generation", epoch: observerEpochJSON(101, 1, EpochPhasePoCGenerate), want: PoCGenerationStarted},
		{name: "confirmation generation", epoch: observerEpochConfirmationJSON(ConfirmationPoCGeneration, 101), want: PoCGenerationStarted},
		{name: "executor on an open challenge", epoch: ordinaryPhase, activeChallenge: true, want: PoCParticipantChallenged, reads: 1},
		{name: "no check on executor", epoch: ordinaryPhase, want: PoCActivityNone, reads: 1},
		{name: "retry failed challenge read", epoch: ordinaryPhase, readFailures: 1, want: PoCActivityNone, reads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &pocCheckChain{phaseObserverStub: newPhaseObserverStub(), active: tc.activeChallenge, failures: tc.readFailures}
				observer := pocActivityObserver(t, stub)
				defer observer.Stop()
				time.Sleep(time.Second)
				window := PoCWindow{Participant: "gonka1executor", StartedAt: time.Now().Add(-500 * time.Millisecond), CompletedAt: time.Now()}
				results := make(chan PoCActivity, 1)
				require.True(t, observer.WatchPoCActivity(window, func(result PoCActivity) { results <- result }))

				stub.setEpoch(http.StatusBadGateway, "")
				time.Sleep(DefaultObserverPollInterval)
				synctest.Wait()
				require.Empty(t, results)

				stub.setEpoch(http.StatusOK, tc.epoch)
				time.Sleep(DefaultObserverPollInterval)
				synctest.Wait()
				require.Empty(t, results)
				require.Zero(t, stub.reads.Load())

				time.Sleep(DefaultObserverPollInterval)
				if tc.readFailures != 0 {
					synctest.Wait()
					require.Empty(t, results)
					time.Sleep(DefaultObserverPollInterval)
				}
				synctest.Wait()
				require.Len(t, results, 1)
				require.Equal(t, tc.want, <-results)
				require.Equal(t, tc.reads, stub.reads.Load())
			})
		})
	}
}

func TestPoCActivityReadFailureTimesOutAndStopDrainsCallbacks(t *testing.T) {
	for _, stopEarly := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			stub := &pocCheckChain{phaseObserverStub: newPhaseObserverStub(), failures: 1000}
			observer := pocActivityObserver(t, stub)
			defer observer.Stop()
			time.Sleep(time.Second)
			window := PoCWindow{Participant: "gonka1executor", StartedAt: time.Now(), CompletedAt: time.Now()}
			results := make(chan PoCActivity, 1)
			report := func(result PoCActivity) {
				if stopEarly {
					// Only a Stop that joins the callback outlasts this pause.
					time.Sleep(time.Second)
				}
				results <- result
			}
			require.True(t, observer.WatchPoCActivity(window, report))
			if stopEarly {
				observer.Stop()
				require.False(t, observer.WatchPoCActivity(window, report))
				require.Zero(t, stub.reads.Load())
			} else {
				time.Sleep(3 * time.Minute)
				synctest.Wait()
				require.Greater(t, stub.reads.Load(), int32(1))
			}
			require.Len(t, results, 1)
			require.Equal(t, PoCActivityUnknown, <-results)
		})
	}
}
