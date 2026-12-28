package api

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
)

// Test flow:
//  1. Cap concurrent normalizations at one and mark one normalization as already running.
//  2. Send a body with a client key and assert it is refused 503 at once, with a Retry-After, the cap's text and a `request refused` line naming `normalizations_full`.
//  3. Send a body with the admin key and assert it is served 200 although the cap is full.
//  4. Mark the running normalization finished, send the client key's body again and assert it is served 200 and the count is back to zero.
func TestANormalizationPastTheCapIsRefused503AtOnceButNotTheAdmins(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t, func(c *config.Config) { c.Limits.MaxConcurrentNormalizations = 1 })
	live.server.normalizing.Store(1)

	refused := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, callerHeaders(clientKey))
	admin := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, adminHeaders())
	live.server.normalizing.Store(0)
	served := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, callerHeaders(clientKey))

	require.Equal(t, http.StatusServiceUnavailable, refused.Code, refused.Body.String())
	require.NotEmpty(t, refused.Header().Get("Retry-After"))
	require.True(t, strings.Contains(refused.Body.String(), ErrNormalizationsFull.Error()), refused.Body.String())
	refusedLines := refusalLines(t, live, lines, refusedLineMessage)
	require.Len(t, refusedLines, 1)
	require.Equal(t, refusalNormalizationsFull, logcapture.Field(refusedLines[0], logkey.Reason))
	require.Equal(t, http.StatusOK, admin.Code, admin.Body.String())
	require.Equal(t, http.StatusOK, served.Code, served.Body.String())
	require.Zero(t, live.server.normalizing.Load())
}

// Test flow:
//  1. Give the server a clock that moves 1500 microseconds on every reading.
//  2. Send a body that is served and a body a filter rejects after the structural pass.
//  3. Assert the `request finished` and `request refused` lines each carry `normalize_us` of 1500.
func TestTheRequestLinesCarryTheTimeNormalizationTook(t *testing.T) {
	lines := logcapture.Install(t)
	live := newHarness(t)
	var readings atomic.Int64
	live.server.now = func() time.Time {
		return harnessClock.Add(time.Duration(readings.Add(1)) * 1500 * time.Microsecond)
	}

	live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, callerHeaders(clientKey))
	live.request(t, http.MethodPost, "/v1/chat/completions", `{"model":"qwen","messages":[{"role":"user","content":"x"}],"unknown_parameter_name":1}`, callerHeaders(clientKey))
	live.events.Flush()

	for _, message := range []string{"request finished", refusedLineMessage} {
		entry, found := lines.Find(message)
		require.True(t, found, message)
		require.Equal(t, int64(1500), logcapture.Field(entry, logkey.NormalizeUS), message)
	}
}

// Test flow:
//  1. Enable capture, cap concurrent normalizations at one and mark one normalization as already running.
//  2. Send a body with a client key and assert it is refused 503.
//  3. Assert no filter-rejected capture file was written, since the filters never saw the body.
func TestANormalizationRefusedByTheCapIsNotCapturedAsAFilterRejection(t *testing.T) {
	live := newHarness(t, capturing(), func(c *config.Config) { c.Limits.MaxConcurrentNormalizations = 1 })
	live.server.normalizing.Store(1)

	refused := live.request(t, http.MethodPost, "/v1/chat/completions", chatBody, callerHeaders(clientKey))

	require.Equal(t, http.StatusServiceUnavailable, refused.Code, refused.Body.String())
	require.Empty(t, capturedFiles(t, live.storageDir, captureFilterRejected))
}
