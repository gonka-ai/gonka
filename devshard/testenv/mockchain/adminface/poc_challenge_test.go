package adminface

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"devshard/testenv/mockchain/seed"
	"devshard/testenv/mockchain/store"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Submit an unknown target and update one configured participant twice.
//  2. Verify only the participant's latest record is visible.
//  3. Reseed with the same participant and then remove it, checking that each replacement clears its records.
func TestPoCChallengeTargetsFollowParticipantRoster(t *testing.T) {
	t.Parallel()
	const documentedPath = "/testenv/poc-challenge"
	require.Equal(t, documentedPath, poCChallengePath)
	state := seed.Defaults()
	handler := NewServer(state, nil, nil).Handler()
	patch := func(target string, generating bool, status int) {
		t.Helper()
		body, err := json.Marshal(PoCChallengeRequest{Target: target, Generating: generating})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, poCChallengePath, bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, request)
		require.Equal(t, status, reply.Code)
	}
	patch("unknown", true, http.StatusBadRequest)
	require.Empty(t, state.GetOpenPoCChallenges())
	participant := state.ListParticipants()[0].Address
	patch(participant, true, http.StatusNoContent)
	patch(participant, false, http.StatusNoContent)
	records := state.GetOpenPoCChallenges()
	require.Len(t, records, 1)
	require.Equal(t, participant, records[0].Challenge.Target)
	require.False(t, records[0].Generating)
	state.Replace(seed.Defaults())
	require.Empty(t, state.GetOpenPoCChallenges())
	patch(participant, true, http.StatusNoContent)
	state.Replace(store.New())
	require.Empty(t, state.GetOpenPoCChallenges())
	patch(participant, true, http.StatusBadRequest)
}
