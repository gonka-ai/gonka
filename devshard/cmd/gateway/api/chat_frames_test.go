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
		sample  *int64
		headers map[string]string
		enabled bool
		join    uint32
	}{
		{name: "unset header keeps the process default", process: true, enabled: true},
		{name: "a zero sample signs no request while the process is on", process: true, sample: int64Pointer(0), enabled: false},
		{name: "header enables a process that is off", process: false, headers: map[string]string{ChatFramesHeader: "on"}, enabled: true},
		{name: "header t enables a process that is off", process: false, headers: map[string]string{ChatFramesHeader: "t"}, enabled: true},
		{name: "header disables a process that is on", process: true, headers: map[string]string{ChatFramesHeader: "off"}, enabled: false},
		{name: "header f disables a process that is on", process: true, headers: map[string]string{ChatFramesHeader: "f"}, enabled: false},
		{name: "an unrecognized header disables this request", process: true, headers: map[string]string{ChatFramesHeader: "maybe"}, enabled: false},
		{name: "a positive join is stored for the session to clamp", process: true, headers: map[string]string{ChatFrameJoinHeader: "80"}, enabled: true, join: 80},
		{name: "a zero join leaves the session value", process: true, headers: map[string]string{ChatFrameJoinHeader: "0"}, enabled: true},
		{name: "a non-integer join leaves the session value", process: true, headers: map[string]string{ChatFrameJoinHeader: "nope"}, enabled: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			live := newHarness(t, func(configuration *config.Config) {
				configuration.Server.ChatFramesEnabled = testCase.process
				if testCase.sample != nil {
					configuration.Server.ChatFramesSamplePercent = *testCase.sample
				}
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

// Test flow:
//  1. Decide frames for a process that is on, at 0%, 10%, and 100%, and for a header that turns one request off or on.
//  2. Assert 0% keeps every request unsigned, 100% keeps every enabled request signed, and 10% follows the draw.
//  3. Assert a header that disables is off at every draw, and a header that enables while the process is off stays on.
//  4. Frames and the signature are the same bool, so one draw cannot sign without frames or the reverse.
func TestChatFrameSampleKeepsFramesAndSignaturesTogether(t *testing.T) {
	on := config.Server{ChatFramesEnabled: true, ChatFramesSamplePercent: 10}
	for draw := range 100 {
		got := chatFramesForRequest(on, "", draw)
		if got != (draw < 10) {
			t.Fatalf("draw %d enabled=%v, want %v", draw, got, draw < 10)
		}
	}

	none := on
	none.ChatFramesSamplePercent = 0
	if chatFramesForRequest(none, "", 0) {
		t.Fatal("0% enabled a request")
	}
	all := on
	all.ChatFramesSamplePercent = 100
	if !chatFramesForRequest(all, "", 99) {
		t.Fatal("100% dropped a request")
	}
	if chatFramesForRequest(on, "off", 0) {
		t.Fatal("a disabling header was sampled back on")
	}
	off := config.Server{ChatFramesEnabled: false, ChatFramesSamplePercent: 0}
	if !chatFramesForRequest(off, "on", 99) {
		t.Fatal("a header enable while the process is off was dropped")
	}
}

func int64Pointer(value int64) *int64 { return &value }
