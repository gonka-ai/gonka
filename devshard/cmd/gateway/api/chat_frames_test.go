package api

import (
	"net/http"
	"testing"

	"devshard/cmd/gateway/config"
	"devshard/user"
)

// Test flow:
//  1. Post one chat for each header combination: no header, an enable, a disable, an unrecognized word, a join, a non-integer join, and a join above the cap, including a process default that is off.
//  2. Read the inference parameters the race was handed.
//  3. Assert the header overrides the process default, an unrecognized word disables only this request, the join is stored unclamped, and ChatFrames itself is still nil.
func TestChatFrameHeadersReachTheRaceBeforeTheSessionIsKnown(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		process bool
		headers map[string]string
		enabled bool
		join    uint32
	}{
		{name: "unset header keeps the process default", process: true, enabled: true},
		{name: "header enables a process that is off", process: false, headers: map[string]string{chatFramesHeader: "on"}, enabled: true},
		{name: "header disables a process that is on", process: true, headers: map[string]string{chatFramesHeader: "off"}, enabled: false},
		{name: "an unrecognized header disables this request", process: true, headers: map[string]string{chatFramesHeader: "maybe"}, enabled: false},
		{name: "a positive join is stored for the session to clamp", process: true, headers: map[string]string{chatFrameJoinHeader: "80"}, enabled: true, join: 80},
		{name: "a non-integer join leaves the session value", process: true, headers: map[string]string{chatFrameJoinHeader: "nope"}, enabled: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			live := newHarness(t, func(configuration *config.Config) {
				configuration.Server.ChatFramesEnabled = testCase.process
			})
			if recorder := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, testCase.headers); recorder.Code != http.StatusOK {
				t.Fatalf("chat: got %d (%s)", recorder.Code, recorder.Body.String())
			}
			params := live.inference.raced.Load().Params.(user.InferenceParams)
			if params.ChatFramesEnabled != testCase.enabled || params.ChatFrameJoinOverride != testCase.join || params.ChatFrames != nil {
				t.Fatalf("enabled=%v join=%d schedule=%v, want enabled=%v join=%d and a nil schedule",
					params.ChatFramesEnabled, params.ChatFrameJoinOverride, params.ChatFrames, testCase.enabled, testCase.join)
			}
		})
	}
}
