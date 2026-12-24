package video

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Ask about a video an ML node answers with each state the plugin's store gives.
//  2. Assert the status, the progress and the text of a failure are read.
func TestThePluginsStatesAreRead(t *testing.T) {
	const head = `{"id":"c0de","created_at":1798128368,"request":{"prompt":"a cat","seconds":"5","seed":7},`
	for name, testCase := range map[string]struct {
		rest     string
		status   Status
		progress int
		error    string
	}{
		"queued":         {`"status":"queued"}`, StatusQueued, 0, ""},
		"in progress":    {`"status":"in_progress","step":21,"steps":40,"progress":50}`, StatusInProgress, 50, ""},
		"completed":      {`"status":"completed","commitment":{"id":"c0de","root":"beef"},"seconds":186.2}`, StatusCompleted, 0, ""},
		"failed":         {`"status":"failed","error":"num_frames must be between 4 and 15 seconds","seconds":1.5}`, StatusFailed, 0, "num_frames must be between 4 and 15 seconds"},
		"engine stopped": {`"status":"failed","error":"the engine stopped"}`, StatusFailed, 0, "the engine stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: nodeAnswer(func(*http.Request) (*http.Response, error) {
				return jsonAnswer(http.StatusOK, head+testCase.rest)
			})}

			state, err := node{client, testEndpoint}.state(t.Context(), "c0de")

			require.NoError(t, err)
			require.Equal(t, testCase.status, state.Status)
			require.Equal(t, testCase.progress, state.Progress)
			require.Equal(t, testCase.error, state.Error)
		})
	}
}
