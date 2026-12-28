package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"devshard/transport"
	"devshard/user"
)

// Test flow:
//  1. Write a closed floor gate's error through `writeErrorFor`.
//  2. Assert the response is 503 with Retry-After 5 and the gate's code in the devshard error header.
func TestAClosedFloorGateIsAnsweredUnavailableWithItsCode(t *testing.T) {
	recorder := httptest.NewRecorder()
	refusal := &user.HeightSeedError{Code: transport.DevshardErrorHeightSeedIncomplete, Seeded: 1, Slots: 3}

	newErrorsTestServer().writeErrorFor(recorder, fmt.Errorf("picking: %w", refusal))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
	if got := recorder.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("Retry-After = %q, want %q", got, "5")
	}
	if got := recorder.Header().Get(transport.HeaderDevshardError); got != transport.DevshardErrorHeightSeedIncomplete {
		t.Fatalf("%s = %q, want %q", transport.HeaderDevshardError, got, transport.DevshardErrorHeightSeedIncomplete)
	}
}
