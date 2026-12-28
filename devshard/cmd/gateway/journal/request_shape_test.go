package journal

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
)

// Test flow:
//  1. Build a journal with a `logcapture.Recorder`.
//  2. Finish, refuse and throttle one request each, all carrying the shape of 3 messages, 120 nodes, 40 members and 2 tools.
//  3. Flush the journal.
//  4. Assert each line carries exactly those four values under their keys.
func TestEveryRequestLineCarriesTheCountsOfItsShape(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})
	shape := filters.Shape{Messages: 3, Nodes: 120, MaxMembers: 40, Tools: 2}

	events.RequestFinished(RequestLine{RequestID: "request-1", Model: "qwen", APIKeyID: "acf99d94", Shape: shape, Verdict: "served"})
	events.RequestRefused(RequestLine{RequestID: "request-2", Model: "qwen", APIKeyID: "acf99d94", Shape: shape, Status: 400, RefusalReason: "filter_rejected"})
	events.RequestThrottled(RequestLine{RequestID: "request-3", Model: "qwen", APIKeyID: "acf99d94", Shape: shape, Status: 503, LimiterReason: "queue_bytes"})
	events.Flush()

	for _, message := range []string{"request finished", "request refused", "gateway limiter turned a request away"} {
		entry, found := lines.Find(message)
		require.True(t, found, message)
		require.Equal(t, 3, logcapture.Field(entry, logkey.Messages), message)
		require.Equal(t, 120, logcapture.Field(entry, logkey.Nodes), message)
		require.Equal(t, 40, logcapture.Field(entry, logkey.MaxMembers), message)
		require.Equal(t, 2, logcapture.Field(entry, logkey.Tools), message)
	}
}
