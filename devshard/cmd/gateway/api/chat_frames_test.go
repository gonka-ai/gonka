package api

import (
	"net/http"
	"testing"

	"devshard/cmd/gateway/config"
	"devshard/gatewayprotocol/chatframe"
	"devshard/user"
)

// Test flow:
//  1. Post chats with and without legacy chat-frame headers, including a process
//     default that is off and a zero sample percent.
//  2. Read the inference parameters the race was handed.
//  3. Assert enablement comes only from GATEWAY_CHAT_FRAMES + sampling; client
//     headers never override enablement or Join (D2).
func TestChatFrameScheduleIgnoresClientHeaders(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		process bool
		sample  *int64
		headers map[string]string
		enabled bool
	}{
		{name: "process on keeps frames enabled", process: true, enabled: true},
		{name: "a zero sample signs no request while the process is on", process: true, sample: int64Pointer(0), enabled: false},
		{name: "enable header cannot turn a process that is off back on", process: false, headers: map[string]string{ChatFramesHeader: "on"}, enabled: false},
		{name: "enable header t is ignored while the process is off", process: false, headers: map[string]string{ChatFramesHeader: "t"}, enabled: false},
		{name: "disable header cannot turn a process that is on off", process: true, headers: map[string]string{ChatFramesHeader: "off"}, enabled: true},
		{name: "disable header f is ignored while the process is on", process: true, headers: map[string]string{ChatFramesHeader: "f"}, enabled: true},
		{name: "an unrecognized enable header is ignored", process: true, headers: map[string]string{ChatFramesHeader: "maybe"}, enabled: true},
		{name: "a positive join header is ignored", process: true, headers: map[string]string{ChatFrameJoinHeader: "80"}, enabled: true},
		{name: "join and frames headers together are ignored", process: true, headers: map[string]string{
			ChatFramesHeader:    "off",
			ChatFrameJoinHeader: "1",
		}, enabled: true},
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
			if params.ChatFramesEnabled != testCase.enabled || params.ChatFrameJoinOverride != chatframe.Unset || params.ChatFrames != nil {
				t.Fatalf("enabled=%v join=%d schedule=%v, want enabled=%v join=Unset and a nil schedule",
					params.ChatFramesEnabled, params.ChatFrameJoinOverride, params.ChatFrames, testCase.enabled)
			}
		})
	}
}

// Test flow:
//  1. Decide frames for a process that is on, at 0%, 10%, and 100%.
//  2. Assert 0% keeps every request unsigned, 100% keeps every enabled request signed, and 10% follows the draw.
//  3. Frames and the signature are the same bool, so one draw cannot sign without frames or the reverse.
func TestChatFrameSampleKeepsFramesAndSignaturesTogether(t *testing.T) {
	on := config.Server{ChatFramesEnabled: true, ChatFramesSamplePercent: 10}
	for draw := range 100 {
		got := chatFramesForRequest(on, draw)
		if got != (draw < 10) {
			t.Fatalf("draw %d enabled=%v, want %v", draw, got, draw < 10)
		}
	}

	none := on
	none.ChatFramesSamplePercent = 0
	if chatFramesForRequest(none, 0) {
		t.Fatal("0% enabled a request")
	}
	all := on
	all.ChatFramesSamplePercent = 100
	if !chatFramesForRequest(all, 99) {
		t.Fatal("100% dropped a request")
	}
	off := config.Server{ChatFramesEnabled: false, ChatFramesSamplePercent: 0}
	if chatFramesForRequest(off, 0) {
		t.Fatal("a process that is off was enabled")
	}
}

func int64Pointer(value int64) *int64 { return &value }
