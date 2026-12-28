package user

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Prepare an inference whose params carry a session key, with the executor's client wrapped to record each request.
//  2. Send it.
//  3. Assert the host received the session key.
func TestSendOnlyHandsTheHostTheSessionKey(t *testing.T) {
	s, _, _ := setupSession(t, 3, 100000, 10)
	params := completionParams()
	params.SessionKey = "session-key"
	prepared, err := s.PrepareInference(t.Context(), params)
	require.NoError(t, err)
	recording := &droppingClient{inner: s.clients[prepared.HostIdx()]}
	s.clients[prepared.HostIdx()] = recording

	_, err = s.SendOnly(t.Context(), prepared, nil, nil)

	require.NoError(t, err)
	require.Len(t, recording.requests(), 1)
	require.Equal(t, "session-key", recording.requests()[0].SessionKey)
}
