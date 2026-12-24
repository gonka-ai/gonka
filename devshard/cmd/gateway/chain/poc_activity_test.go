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
	observer.Start(t.Context())
	synctest.Wait()
	return observer
}

// Test flow:
//  1. Observe a participant across successful and failed phase reads.
//  2. Check when the observer can resolve its activity.
func TestPoCActivityWaitsForTwoSuccessfulPhasePolls(t *testing.T) {
	ordinaryPhase := observerEpochJSON(101, 1, EpochPhaseInference)
	for _, testCase := range []struct {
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
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &pocCheckChain{phaseObserverStub: newPhaseObserverStub(), active: testCase.activeChallenge, failures: testCase.readFailures}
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

				stub.setEpoch(http.StatusOK, testCase.epoch)
				time.Sleep(DefaultObserverPollInterval)
				synctest.Wait()
				require.Empty(t, results)
				require.Zero(t, stub.reads.Load())

				time.Sleep(DefaultObserverPollInterval)
				if testCase.readFailures != 0 {
					synctest.Wait()
					require.Empty(t, results)
					time.Sleep(DefaultObserverPollInterval)
				}
				synctest.Wait()
				require.Len(t, results, 1)
				require.Equal(t, testCase.want, <-results)
				require.Equal(t, testCase.reads, stub.reads.Load())
			})
		})
	}
}

// Test flow:
//  1. Fail reads for three minutes or stop the observer early.
//  2. Delay the stop callback by one second to check that shutdown joins it.
func TestPoCActivityReadFailureTimesOutAndStopDrainsCallbacks(t *testing.T) {
	const expectedTimeout = 3 * time.Minute
	for _, testCase := range []struct {
		name      string
		stopEarly bool
	}{{"deadline", false}, {"stop", true}} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &pocCheckChain{phaseObserverStub: newPhaseObserverStub(), failures: 1000}
				observer := pocActivityObserver(t, stub)
				defer observer.Stop()
				time.Sleep(time.Second)
				window := PoCWindow{Participant: "gonka1executor", StartedAt: time.Now(), CompletedAt: time.Now()}
				results := make(chan PoCActivity, 1)
				report := func(result PoCActivity) {
					if testCase.stopEarly {
						time.Sleep(time.Second)
					}
					results <- result
				}
				require.True(t, observer.WatchPoCActivity(window, report))
				if testCase.stopEarly {
					observer.Stop()
					require.False(t, observer.WatchPoCActivity(window, report))
					require.Zero(t, stub.reads.Load())
				} else {
					time.Sleep(expectedTimeout)
					synctest.Wait()
					require.Greater(t, stub.reads.Load(), int32(1))
				}
				require.Len(t, results, 1)
				require.Equal(t, PoCActivityUnknown, <-results)
			})
		})
	}
}

func advancePoCClock(t *testing.T, duration time.Duration) {
	t.Helper()
	elapsed, cancel := context.WithTimeout(t.Context(), duration)
	defer cancel()
	<-elapsed.Done()
	synctest.Wait()
}

// Test flow:
//  1. Hold an epoch read across completion of a stream.
//  2. Release it and let one new poll return without clearing the stream.
//  3. Require the watch to resolve after the second poll started after completion.
func TestPoCActivityExcludesTheReadAlreadyInFlightAtCompletion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const participant = "gonka1executor"
		stub := &pocCheckChain{phaseObserverStub: newPhaseObserverStub()}
		stub.setEpoch(http.StatusOK, observerEpochJSON(100, 1, EpochPhaseInference))
		entered, release := make(chan struct{}), make(chan struct{})
		handler := stub.handler()
		client := &http.Client{Transport: pocCheckTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == epochInfoPath && stub.epochHitCount() == 0 {
				close(entered)
				<-release
			}
			handler(w, r)
		})}}
		observer, err := NewPhaseObserver(ObserverConfig{PublicAPIBaseURL: "http://public-api.example", HTTPClient: client, Chain: stub})
		require.NoError(t, err)
		observer.versions = NewVersionsCache(client, time.Minute, time.Now)
		observer.Start(t.Context())
		defer observer.Stop()
		<-entered
		started := time.Now()
		advancePoCClock(t, time.Second)
		results := make(chan PoCActivity, 1)
		window := PoCWindow{Participant: participant, StartedAt: started, CompletedAt: time.Now()}
		close(release)
		require.True(t, observer.WatchPoCActivity(window, func(result PoCActivity) { results <- result }))
		synctest.Wait()
		advancePoCClock(t, DefaultObserverPollInterval)
		require.Empty(t, results)
		require.Zero(t, stub.reads.Load())
		advancePoCClock(t, DefaultObserverPollInterval)
		require.Len(t, results, 1)
		require.Equal(t, PoCActivityNone, <-results)
		require.EqualValues(t, 1, stub.reads.Load())
	})
}
