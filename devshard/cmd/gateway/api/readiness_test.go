package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
)

func offerQwenAndKimi(configuration *config.Config) {
	grantAccess(configuration, map[string]string{"qwen": config.ModelAccessOpen, "kimi": config.ModelAccessOpen})
}

func turnRelaxedPoCOff(configuration *config.Config) { configuration.Modes.PoCMode = config.PoCModeOff }

func decodeReadiness(t *testing.T, recorder *httptest.ResponseRecorder) readinessResponse {
	t.Helper()
	var reported readinessResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &reported); err != nil {
		t.Fatalf("decoding /readyz: %v (%s)", err, recorder.Body.String())
	}
	return reported
}

func findReadiness(t *testing.T, reported readinessResponse, model string) modelReadiness {
	t.Helper()
	index := slices.IndexFunc(reported.Models, func(entry modelReadiness) bool { return entry.Model == model })
	if index < 0 {
		t.Fatalf("/readyz lists no model %q: %+v", model, reported.Models)
	}
	return reported.Models[index]
}

// Test flow:
//  1. Build a harness whose one offered model has a routable escrow and capacity.
//  2. GET /readyz.
//  3. Assert it answers 200 and lists the model as ready with no reason.
func TestReadyzAnswersOKWhileAModelIsServed(t *testing.T) {
	live := newHarness(t)

	recorder := live.request(t, http.MethodGet, "/readyz", "", nil)

	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /readyz = %d, want 200: %s", recorder.Code, recorder.Body)
	}
	reported := decodeReadiness(t, recorder)
	if got := findReadiness(t, reported, "qwen"); !reported.Ready || !got.Ready || got.Reason != readinessNone {
		t.Fatalf("GET /readyz = %+v, want qwen ready with no reason", reported)
	}
}

// Test flow:
//  1. Offer two models while only one has a routable escrow.
//  2. Define a table of the forms /readyz takes: plain, all true, all false, each model alone, and a model together with all.
//  3. Assert the plain form and all=false answer 200, all=1 answers 503, and a named model answers for itself whatever all says.
func TestReadyzJudgesAnyModelEveryModelOrTheOneAsked(t *testing.T) {
	live := newHarness(t, offerQwenAndKimi)

	testCases := []struct {
		name   string
		target string
		want   int
	}{
		{name: "any model", target: "/readyz", want: http.StatusOK},
		{name: "every model", target: "/readyz?all=1", want: http.StatusServiceUnavailable},
		{name: "all turned off", target: "/readyz?all=false", want: http.StatusOK},
		{name: "served model", target: "/readyz?model=qwen", want: http.StatusOK},
		{name: "served model with all", target: "/readyz?model=qwen&all=1", want: http.StatusOK},
		{name: "unserved model", target: "/readyz?model=kimi", want: http.StatusServiceUnavailable},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := live.request(t, http.MethodGet, testCase.target, "", nil).Code; got != testCase.want {
				t.Fatalf("GET %s = %d, want %d", testCase.target, got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Build a harness whose one offered model is served.
//  2. GET /readyz?all=1.
//  3. Assert it answers 200.
func TestReadyzAllAnswersOKOnceEveryModelIsServed(t *testing.T) {
	live := newHarness(t)

	if got := live.request(t, http.MethodGet, "/readyz?all=1", "", nil).Code; got != http.StatusOK {
		t.Fatalf("GET /readyz?all=1 = %d, want 200", got)
	}
}

// Test flow:
//  1. Offer no model and route to none.
//  2. GET /readyz and /readyz?all=1.
//  3. Assert both answer 503 and the body carries an empty models list, not null.
func TestReadyzAnswersUnavailableWhenNoModelIsOfferedOrRouted(t *testing.T) {
	live := newHarness(t, func(configuration *config.Config) { grantAccess(configuration, map[string]string{}) })
	live.escrows.models = nil

	for _, target := range []string{"/readyz", "/readyz?all=1"} {
		recorder := live.request(t, http.MethodGet, target, "", nil)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s = %d, want 503: %s", target, recorder.Code, recorder.Body)
		}
		if !strings.Contains(recorder.Body.String(), `"models":[]`) {
			t.Fatalf("GET %s = %s, want an empty models list", target, recorder.Body)
		}
	}
}

// Test flow:
//  1. Offer two models.
//  2. GET /readyz?model= for a model neither offered nor routed.
//  3. Assert it answers 404.
func TestReadyzAnswersNotFoundForAModelNobodyOffersOrRoutes(t *testing.T) {
	live := newHarness(t, offerQwenAndKimi)

	if got := live.request(t, http.MethodGet, "/readyz?model=nobody", "", nil).Code; got != http.StatusNotFound {
		t.Fatalf("GET /readyz?model=nobody = %d, want 404", got)
	}
}

// Test flow:
//  1. Define a table of all values that are not booleans: a word and an empty value.
//  2. GET /readyz with each.
//  3. Assert it answers 400.
func TestReadyzRefusesAnAllThatIsNotABoolean(t *testing.T) {
	live := newHarness(t)

	for _, target := range []string{"/readyz?all=maybe", "/readyz?all"} {
		if got := live.request(t, http.MethodGet, target, "", nil).Code; got != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400", target, got)
		}
	}
}

// Test flow:
//  1. Offer two models.
//  2. GET /readyz?model=kimi.
//  3. Assert the body lists that model alone.
func TestReadyzNarrowsTheBodyToTheModelAsked(t *testing.T) {
	live := newHarness(t, offerQwenAndKimi)

	reported := decodeReadiness(t, live.request(t, http.MethodGet, "/readyz?model=kimi", "", nil))

	if len(reported.Models) != 1 || reported.Models[0].Model != "kimi" {
		t.Fatalf("GET /readyz?model=kimi = %+v, want kimi alone", reported.Models)
	}
}

// Test flow:
//  1. Offer two models while only one has a routable escrow.
//  2. GET /readyz.
//  3. Assert the model without an escrow is not ready and names no_routable_escrow.
func TestReadyzNamesAModelNothingRoutesTo(t *testing.T) {
	live := newHarness(t, offerQwenAndKimi)

	reported := decodeReadiness(t, live.request(t, http.MethodGet, "/readyz", "", nil))

	if got := findReadiness(t, reported, "kimi"); got.Ready || got.Reason != readinessNoRoutableEscrow {
		t.Fatalf("GET /readyz kimi = %+v, want not ready with %q", got, readinessNoRoutableEscrow)
	}
}

// Test flow:
//  1. Route to a model the operator does not offer.
//  2. GET /readyz.
//  3. Assert the body lists that model as ready beside the offered one.
func TestReadyzListsAModelTheRegistryRoutesToThatNobodyOffers(t *testing.T) {
	live := newHarness(t)
	live.escrows.models = []string{"qwen", "glm"}

	reported := decodeReadiness(t, live.request(t, http.MethodGet, "/readyz", "", nil))

	if got := findReadiness(t, reported, "glm"); !got.Ready {
		t.Fatalf("GET /readyz glm = %+v, want ready", got)
	}
}

// Test flow:
//  1. Make the limiter turn every request for the served model away, outside any PoC phase.
//  2. GET /readyz.
//  3. Assert it answers 503 and names no_capacity.
func TestReadyzRefusesAModelTheLimiterTurnsEveryRequestAwayFrom(t *testing.T) {
	live := newHarness(t)
	live.limiter.refusesEvery = true

	recorder := live.request(t, http.MethodGet, "/readyz", "", nil)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz = %d, want 503: %s", recorder.Code, recorder.Body)
	}
	if got := findReadiness(t, decodeReadiness(t, recorder), "qwen").Reason; got != readinessNoCapacity {
		t.Fatalf("GET /readyz qwen reason = %q, want %q", got, readinessNoCapacity)
	}
}

// Test flow:
//  1. Run relaxed PoC mode while the chain is in a PoC phase and the limiter turns every request for the model away.
//  2. GET /readyz.
//  3. Assert it answers 503 and names poc_no_capacity, not the outage reason.
func TestReadyzNamesNoCapacityDuringPoCAsThePoCNotAnOutage(t *testing.T) {
	live := newHarness(t)
	live.snapshots.snapshot.RequestsBlocked = true
	live.snapshots.snapshot.BlockReason = chain.BlockReasonPoC
	live.limiter.refusesEvery = true

	recorder := live.request(t, http.MethodGet, "/readyz", "", nil)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz = %d, want 503: %s", recorder.Code, recorder.Body)
	}
	if got := findReadiness(t, decodeReadiness(t, recorder), "qwen").Reason; got != readinessPoCNoCapacity {
		t.Fatalf("GET /readyz qwen reason = %q, want %q", got, readinessPoCNoCapacity)
	}
}

// Test flow:
//  1. Run relaxed PoC mode while the chain is in a PoC phase and the limiter still admits the model.
//  2. GET /readyz.
//  3. Assert it answers 200, since relaxed mode is serving traffic.
func TestReadyzStaysReadyThroughARelaxedPoCThatKeepsCapacity(t *testing.T) {
	live := newHarness(t)
	live.snapshots.snapshot.RequestsBlocked = true
	live.snapshots.snapshot.BlockReason = chain.BlockReasonPoC

	if got := live.request(t, http.MethodGet, "/readyz", "", nil).Code; got != http.StatusOK {
		t.Fatalf("GET /readyz = %d, want 200", got)
	}
}

// Test flow:
//  1. Define a table of gateway-wide refusals: the kill switch, a stale chain snapshot and, with relaxed mode off, a PoC, a confirmation PoC and a block the snapshot does not name.
//  2. For each case, GET /readyz on a harness in that state.
//  3. Assert it answers 503 and the served model names that refusal.
func TestReadyzNamesTheGatewayWideRefusalOnEveryModel(t *testing.T) {
	testCases := []struct {
		name     string
		tune     func(*config.Config)
		snapshot chain.PhaseSnapshot
		want     readinessReason
	}{
		{
			name: "switched off",
			tune: func(configuration *config.Config) { configuration.Modes.Enabled = false },
			want: readinessDisabled,
		},
		{
			name:     "stale chain snapshot",
			tune:     func(configuration *config.Config) { configuration.Chain.SnapshotMaxAgeSeconds = 30 },
			snapshot: chain.PhaseSnapshot{LastHealthyAt: harnessClock.Add(-time.Hour)},
			want:     readinessReason(chain.BlockReasonSnapshotStale),
		},
		{
			name:     "blocking PoC",
			tune:     turnRelaxedPoCOff,
			snapshot: chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonPoC},
			want:     readinessReason(chain.BlockReasonPoC),
		},
		{
			name:     "blocking confirmation PoC",
			tune:     turnRelaxedPoCOff,
			snapshot: chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonConfirmationPoC},
			want:     readinessReason(chain.BlockReasonConfirmationPoC),
		},
		{
			name:     "blocked without a named reason",
			tune:     turnRelaxedPoCOff,
			snapshot: chain.PhaseSnapshot{RequestsBlocked: true},
			want:     readinessRequestsBlocked,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			live := newHarness(t, testCase.tune)
			live.snapshots.snapshot = testCase.snapshot

			recorder := live.request(t, http.MethodGet, "/readyz", "", nil)

			if recorder.Code != http.StatusServiceUnavailable {
				t.Fatalf("GET /readyz = %d, want 503: %s", recorder.Code, recorder.Body)
			}
			if got := findReadiness(t, decodeReadiness(t, recorder), "qwen").Reason; got != testCase.want {
				t.Fatalf("GET /readyz qwen reason = %q, want %q", got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Switch the gateway off while one offered model has no routable escrow.
//  2. GET /readyz.
//  3. Assert that model names the kill switch, the gateway-wide refusal, and not its own.
func TestReadyzNamesTheGatewayWideRefusalBeforeAModelsOwn(t *testing.T) {
	live := newHarness(t, offerQwenAndKimi, func(configuration *config.Config) { configuration.Modes.Enabled = false })

	reported := decodeReadiness(t, live.request(t, http.MethodGet, "/readyz", "", nil))

	if got := findReadiness(t, reported, "kimi").Reason; got != readinessDisabled {
		t.Fatalf("GET /readyz kimi reason = %q, want %q", got, readinessDisabled)
	}
}

// Test flow:
//  1. Offer two models, one with no routable escrow.
//  2. Read ReadinessByModel, the source of the readiness gauges.
//  3. Assert the served model carries no reason and the other carries no_routable_escrow.
func TestReadinessByModelCarriesWhatReadyzReports(t *testing.T) {
	live := newHarness(t, offerQwenAndKimi)

	byModel := live.server.ReadinessByModel()

	if reason, listed := byModel["qwen"]; !listed || reason != string(readinessNone) {
		t.Fatalf("ReadinessByModel()[qwen] = %q, %t, want listed with no reason", reason, listed)
	}
	if got := byModel["kimi"]; got != string(readinessNoRoutableEscrow) {
		t.Fatalf("ReadinessByModel()[kimi] = %q, want %q", got, readinessNoRoutableEscrow)
	}
}
