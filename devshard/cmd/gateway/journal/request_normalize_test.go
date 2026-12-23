package journal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
)

// Test flow:
//  1. Build a journal with a `logcapture.Recorder`.
//  2. Finish, serve from the cache, refuse and throttle one request each, all normalized in 1500 microseconds.
//  3. Flush the journal.
//  4. Assert every line carries `normalize_us` of 1500.
func TestEveryRequestLineCarriesTheTimeNormalizationTook(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})
	took := 1500 * time.Microsecond

	events.RequestFinished(RequestLine{RequestID: "request-1", Model: "qwen", NormalizeTime: took, Verdict: "served"})
	events.RequestFinished(RequestLine{RequestID: "request-2", Model: "qwen", NormalizeTime: took, CacheHit: true})
	events.RequestRefused(RequestLine{RequestID: "request-3", Model: "qwen", NormalizeTime: took, Status: 400, RefusalReason: "filter_rejected"})
	events.RequestThrottled(RequestLine{RequestID: "request-4", Model: "qwen", NormalizeTime: took, Status: 503, LimiterReason: "queue_bytes"})
	events.Flush()

	entries := lines.All()
	require.Len(t, entries, 4)
	for _, entry := range entries {
		require.Equal(t, int64(1500), logcapture.Field(entry, logkey.NormalizeUS), entry.Msg)
	}
}
