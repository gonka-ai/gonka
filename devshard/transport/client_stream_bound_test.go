package transport

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	streamBoundEscrowID = "escrow-stream-bound"
	sseTerminator       = "data: [DONE]\n\n"
)

func sseFrames(frameCount, contentBytes int) string {
	var frames strings.Builder
	for i := 0; i < frameCount; i++ {
		frames.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("A", contentBytes) + "\"}}]}\n\n")
	}
	return frames.String()
}

func streamBoundClient(limit int64) *HTTPClient {
	config := DefaultClientConfig()
	config.MaxSSEStreamBytes = limit
	return &HTTPClient{escrowID: streamBoundEscrowID, config: config}
}

// Test flow:
// 1. Serve a stream of short lines that never ends.
// 2. Require the total-stream bound to abort it, which the per-line cap misses.
func TestParseSSE_StreamPastTheTotalBoundAborts(t *testing.T) {
	stream := sseFrames(8, 64) + sseTerminator
	client := streamBoundClient(int64(len(stream)) - 1)

	_, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(stream), nil, nil)

	require.ErrorIs(t, err, ErrSSEStreamTooLarge)
}

func TestParseSSE_StreamAtTheTotalBoundCompletes(t *testing.T) {
	stream := sseFrames(8, 64) + sseTerminator
	client := streamBoundClient(int64(len(stream)))

	_, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(stream), nil, nil)

	require.NoError(t, err, "a stream that lands exactly on the bound is within it")
}

// Test flow:
// 1. Serve a stream whose crossing line arrives whole.
// 2. Require that line to be delivered, so a meta tail is not lost.
func TestParseSSE_StreamDeliversTheLineThatCrossesTheBound(t *testing.T) {
	frames := sseFrames(8, 64)
	client := streamBoundClient(int64(len(frames)))
	var forwarded bytes.Buffer

	_, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(frames+sseTerminator), &forwarded, nil)

	require.ErrorIs(t, err, ErrSSEStreamTooLarge)
	require.Contains(t, forwarded.String(), "[DONE]",
		"the frame that crossed the bound was complete and must still be handled")
}

// Test flow:
// 1. Serve one event, then end the stream with an unexpected EOF.
// 2. Require the unexpected EOF to be reported as a truncated stream.
func TestParseSSE_UnexpectedEOFIsATruncatedStream(t *testing.T) {
	client := streamBoundClient(DefaultMaxSSEStreamBytes)

	_, err := client.parseSSEResponse(context.Background(), 0,
		&truncatedReader{data: []byte("data: {\"choices\":[]}\n\n")}, nil, nil)

	require.ErrorIs(t, err, ErrSSEStreamTruncated)
}

type resetReader struct{ remaining string }

func (r *resetReader) Read(p []byte) (int, error) {
	if r.remaining == "" {
		return 0, errors.New("connection reset by peer")
	}
	n := copy(p, r.remaining)
	r.remaining = r.remaining[n:]
	return n, nil
}

// Test flow:
// 1. End a stream with an error that is not EOF-shaped.
// 2. Require it to keep its own name.
func TestParseSSE_NonEOFErrorKeepsItsOwnName(t *testing.T) {
	client := streamBoundClient(DefaultMaxSSEStreamBytes)

	_, err := client.parseSSEResponse(context.Background(), 0,
		&resetReader{remaining: "data: {\"choices\":[]}\n\n"}, nil, nil)

	require.Error(t, err)
	require.NotErrorIs(t, err, ErrSSEStreamTruncated)
}

// Test flow:
// 1. Cancel a stream that already carried a meta tail.
// 2. Require the cancellation to be blamed on the caller.
func TestParseSSE_CancelledStreamWithMetaBlamesTheCaller(t *testing.T) {
	client := streamBoundClient(DefaultMaxSSEStreamBytes)
	body := receiptOnlySSE + "data: [DONE]\n\n" + sseMetaWithFinish(t, 1)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := client.parseSSEResponse(ctx, 0, &truncatedReader{data: []byte(body)}, nil, nil)

	require.ErrorIs(t, err, context.Canceled)
	require.True(t, userHasFinish(result.Mempool, 1), "the artifact the host did send must survive")
}
