package journal

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/store"
	"devshard/cmd/gateway/videos"
)

// Test flow:
//  1. Record a video that was made, one its host refused, and one whose host never answered.
//  2. Assert one line each: info with the tokens paid for the first, warn with the reason for the others, and the error only where there is one.
func TestVideoLinesNameTheOutcomeAndItsReason(t *testing.T) {
	unreachable := errors.New("connection refused")
	base := videos.Result{ID: "video_1", Escrow: "7", Participant: "gonka1abcdefghijkl", Model: "wan", Nonce: 42, Tokens: 86_400, Total: 90 * time.Second}
	with := func(status store.VideoStatus, failure store.VideoFailure, err error) videos.Result {
		result := base
		result.Status, result.Failure, result.Err = status, failure, err
		return result
	}
	common := []any{"request", "video_1", "escrow", "7", "nonce", uint64(42), "host", "efghijkl", "model", "wan", "duration_ms", int64(90_000)}
	for _, testCase := range []struct {
		name   string
		result videos.Result
		want   logcapture.Entry
	}{
		{"made", with(store.VideoCompleted, store.VideoFailureNone, nil), logcapture.Entry{Level: "info", Msg: "video generated", Fields: append(slices.Clip(common), "output_tokens", uint64(86_400))}},
		{"refused", with(store.VideoFailed, store.VideoFailureGeneration, nil), logcapture.Entry{Level: "warn", Msg: "video not generated", Fields: append(slices.Clip(common), "reason", "generation_failed")}},
		{"unanswered", with(store.VideoFailed, store.VideoFailureHostSilent, unreachable), logcapture.Entry{Level: "warn", Msg: "video not generated", Fields: append(slices.Clip(common), "reason", "host_unavailable", "error", unreachable.Error())}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			lines := &logcapture.Recorder{}
			events := newJournal(t, Settings{Lines: lines})

			events.VideoFinished(testCase.result)
			events.Flush()

			require.Equal(t, []logcapture.Entry{testCase.want}, lines.All())
		})
	}
}
