package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/ondemand"
	"devshard/cmd/gateway/store"
)

type namedAnswer struct {
	escrowID string
	nonce    uint64
}

type fakeOnDemand struct {
	requested []namedAnswer
	err       error
}

func (f *fakeOnDemand) Request(_ context.Context, escrowID string, nonce uint64) (store.OnDemandValidation, error) {
	f.requested = append(f.requested, namedAnswer{escrowID, nonce})
	return store.OnDemandValidation{EscrowID: escrowID, Nonce: nonce, State: store.OnDemandWaiting, Executor: "participant-A"}, f.err
}

func (f *fakeOnDemand) Find(_ context.Context, escrowID string, nonce uint64) (store.OnDemandValidation, bool, error) {
	found := slices.Contains(f.requested, namedAnswer{escrowID, nonce})
	return store.OnDemandValidation{EscrowID: escrowID, Nonce: nonce, State: store.OnDemandValid, Executor: "participant-A"}, found, f.err
}

func switchedOn(configuration *config.Config) {
	configuration.Modes.OnDemandValidationEnabled = true
}

func bearer(key string) map[string]string { return map[string]string{"Authorization": "Bearer " + key} }

func expectReply(t *testing.T, live *harness, method, target, key string, status int, body string) {
	t.Helper()
	reply := live.request(t, method, target, "", bearer(key))
	if reply.Code != status || (body != "" && reply.Body.String() != body) {
		t.Fatalf("%s %s = %d %s, want %d %s", method, target, reply.Code, reply.Body, status, body)
	}
}

// Test flow:
//  1. Ask without a key, with a wrong one and with a client's.
//  2. Expect a refusal and no validation.
func TestAValidationNeedsTheAdminKey(t *testing.T) {
	onDemand := &fakeOnDemand{}
	live := newHarnessWithOnDemand(t, onDemand, switchedOn)
	for _, headers := range []map[string]string{nil, bearer("wrong"), bearer(clientKey)} {
		if reply := live.request(t, http.MethodPost, "/v1/admin/devshards/7/validation/40", "", headers); reply.Code != http.StatusUnauthorized {
			t.Fatalf("POST with %v = %d, want 401", headers, reply.Code)
		}
	}
	if len(onDemand.requested) != 0 {
		t.Fatalf("requested %+v, want none", onDemand.requested)
	}
}

// Test flow:
//  1. Read a validation nobody requested, then let the operator name an escrow and a nonce and read it back.
//  2. Expect 404 first, then that escrow and nonce requested once, and the escrow and executor in the reply.
//  3. Expect 400 for a nonce that is no number.
func TestOperatorValidatesAnyAnswer(t *testing.T) {
	onDemand := &fakeOnDemand{}
	live := newHarnessWithOnDemand(t, onDemand, switchedOn)
	expectReply(t, live, http.MethodGet, "/v1/admin/devshards/7/validation/41", adminKey, http.StatusNotFound, "")
	expectReply(t, live, http.MethodPost, "/v1/admin/devshards/7/validation/41", adminKey, http.StatusAccepted, "")
	if want := []namedAnswer{{"7", 41}}; !slices.Equal(onDemand.requested, want) {
		t.Fatalf("requested %+v, want %+v", onDemand.requested, want)
	}
	expectReply(t, live, http.MethodGet, "/v1/admin/devshards/7/validation/41", adminKey, http.StatusOK,
		`{"escrow_id":"7","nonce":41,"state":"valid","votes_valid":0,"votes_invalid":0,"vote_threshold":0,"requested_at":"0001-01-01T00:00:00Z","updated_at":"0001-01-01T00:00:00Z","executor":"participant-A","requests":0,"host_answers":null}`+"\n")
	expectReply(t, live, http.MethodPost, "/v1/admin/devshards/7/validation/last", adminKey, http.StatusBadRequest, "")
}

// Test flow:
//  1. Let the service refuse with each of its errors, and let its store fail.
//  2. Expect 404 for a refusal, and 500 with the cause for the store with POST and GET.
func TestOnDemandFailuresHaveAStatus(t *testing.T) {
	for _, refusal := range []error{ondemand.ErrUnknownAnswer, ondemand.ErrUnknownEscrow} {
		live := newHarnessWithOnDemand(t, &fakeOnDemand{err: fmt.Errorf("%w: detail", refusal)}, switchedOn)
		expectReply(t, live, http.MethodPost, "/v1/admin/devshards/7/validation/40", adminKey, http.StatusNotFound, "")
	}
	live := newHarnessWithOnDemand(t, &fakeOnDemand{err: errors.New("disk gone")}, switchedOn)
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		expectReply(t, live, method, "/v1/admin/devshards/7/validation/40", adminKey, http.StatusInternalServerError, `{"error":{"message":"disk gone"}}`+"\n")
	}
}

// Test flow:
//  1. Ask for a validation by a request's id and by a video's id, as a client and as the operator.
//  2. Expect the reply of an unknown path and no validation.
func TestAClientHasNoValidationRoutes(t *testing.T) {
	onDemand := &fakeOnDemand{}
	live := newHarnessWithOnDemand(t, onDemand, switchedOn)
	for _, key := range []string{clientKey, adminKey} {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			unknownPath := live.request(t, method, "/v1/no-such-path", "", bearer(key))
			if unknownPath.Code != http.StatusNotFound {
				t.Fatalf("%s of an unknown path = %d, want 404", method, unknownPath.Code)
			}
			expectReply(t, live, method, "/v1/requests/request-1/check", key, unknownPath.Code, unknownPath.Body.String())
			expectReply(t, live, method, "/v1/videos/video-1/check", key, unknownPath.Code, unknownPath.Body.String())
		}
	}
	if len(onDemand.requested) != 0 {
		t.Fatalf("requested %+v, want none", onDemand.requested)
	}
}

// Test flow:
//  1. Start a validation, then turn the switch off and ask for the same answer again.
//  2. Expect 409 that names the setting and nothing requested, and GET still answered.
func TestSwitchedOffAPostIsRefusedAndGetAnswers(t *testing.T) {
	onDemand := &fakeOnDemand{}
	live := newHarnessWithOnDemand(t, onDemand, switchedOn)
	expectReply(t, live, http.MethodPost, "/v1/admin/devshards/7/validation/40", adminKey, http.StatusAccepted, "")
	switchedOff := *live.config.Load()
	switchedOff.Modes.OnDemandValidationEnabled = false
	live.config.Swap(&switchedOff)
	expectReply(t, live, http.MethodPost, "/v1/admin/devshards/7/validation/40", adminKey, http.StatusConflict,
		`{"error":{"message":"on-demand validation is off; turn it on with on_demand_validation_enabled in /v1/admin/settings"}}`+"\n")
	expectReply(t, live, http.MethodGet, "/v1/admin/devshards/7/validation/40", adminKey, http.StatusOK, "")
	if len(onDemand.requested) != 1 {
		t.Fatalf("requested %+v, want only the first", onDemand.requested)
	}
}
