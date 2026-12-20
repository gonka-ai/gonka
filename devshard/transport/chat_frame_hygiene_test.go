package transport

import (
	"context"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"
)

// Test flow:
//  1. Send a chat frame whose chunk is not gzip and whose signature is the wrong size.
//  2. Assert parseChatStream fails and the frame check still records the invalid signature.
func TestParseChatStream_PreSSEFailureKeepsTheFrameCheck(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	srv := startScriptChatServer(t, func(ctx context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error {
		return stream.Send(&rpcpb.ChatFrame{
			Chunk:            []byte("not-gzip"),
			Sig:              []byte{1, 2, 3},
			StreamBytes:      8,
			TokenCount:       1,
			EventTokenCounts: []uint64{1},
		})
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := rpcpbconnect.NewSessionServiceClient(srv.Client(), srv.URL)
	cs, err := client.Chat(ctx, connect.NewRequest(&rpcpb.SignedEnvelope{}))
	require.NoError(t, err)
	defer func() { require.NoError(t, cs.Close()) }()

	rpc := &RPCClient{HTTPClient: &HTTPClient{escrowID: "escrow-1", config: DefaultClientConfig()}}
	res, err := rpc.parseChatStream(ctx, 1, cs, io.Discard, nil, v, nil)
	require.ErrorIs(t, err, ErrSSEStreamTruncated)
	require.NotNil(t, res)
	require.NotEmpty(t, res.ChatFrames.Invalid)
}

// Test flow:
//  1. Read the same non-gzip signed frame through PeerConn.Send.
//  2. Assert the send fails and the chat-frame check is kept on the result.
func TestParseChatStream_PreSSEFailureThroughSend(t *testing.T) {
	peer := testutil.MustGenerateKey(t)
	hostAddr := testutil.MustGenerateKey(t).Address()
	srv := startScriptChatServer(t, func(_ context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error {
		return stream.Send(&rpcpb.ChatFrame{
			Chunk:            []byte("not-gzip"),
			Sig:              []byte{1, 2, 3},
			StreamBytes:      8,
			TokenCount:       1,
			EventTokenCounts: []uint64{1},
		})
	})
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:      srv.URL,
		HostAddress:  hostAddr,
		Signer:       peer,
		DirectMux:    true,
		DoorEscrowID: "escrow-1",
	})
	t.Cleanup(pc.Close)
	pc.publishToken([]byte("tok"), time.Now().Add(time.Hour))
	pc.setState(stateReady)

	rpc := NewRPCClient(NewHTTPClient(srv.URL, "escrow-1", peer), pc, ParseRPCEndpoints(EndpointChat))
	res, err := rpc.Send(context.Background(), host.HostRequest{
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:    []byte("x"),
			Model:     "llama",
			MaxTokens: 1,
			StartedAt: 1,
		},
		PromptHash:         append([]byte(nil), testPromptHash...),
		FrameSignerAllowed: func(addr string) bool { return addr == hostAddr },
	}, io.Discard, nil)
	require.ErrorIs(t, err, ErrSSEStreamTruncated)
	require.NotNil(t, res)
	require.NotEmpty(t, res.ChatFrames.Invalid)
}

// Test flow:
//  1. Write a role-only line past 1 MiB in 32 KiB pieces, then close.
//  2. Assert the oversized role line is not a content token and the stream verifies.
func TestChatFrameSink_OversizeRoleLineIsNotAToken(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	sink.SignFrames(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

	prefix := `data: {"choices":[{"delta":{"role":"assistant","pad":"`
	closing := `"}}]}` + "\n\n"
	body := prefix + strings.Repeat("x", 1100<<10) + closing
	for len(body) > 0 {
		n := 32 << 10
		if n > len(body) {
			n = len(body)
		}
		_, err := sink.Write([]byte(body[:n]))
		require.NoError(t, err)
		body = body[n:]
	}
	require.NoError(t, relaySSELines(contentEvent("after"), sink))
	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())

	_, check := verifyFrames(t, frames, func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.False(t, check.TokenCountMismatch)
	require.Equal(t, uint64(1), check.ContentTokens)

	var signed sentFrame
	for _, frame := range frames {
		if len(frame.sig) > 0 {
			signed = frame
		}
	}
	require.NotEmpty(t, signed.sig)
	text := inflateSent(t, frames)
	var events [][]byte
	for rest := []byte(text); len(rest) > 0; {
		i := indexSSEEventEnd(rest)
		require.Greater(t, i, 0)
		events = append(events, append([]byte(nil), rest[:i]...))
		rest = rest[i:]
	}
	require.GreaterOrEqual(t, len(events), len(signed.chunkTokenCounts))
	n := len(signed.chunkTokenCounts)
	hashes := make([][]byte, n)
	for i := 0; i < n; i++ {
		hashes[i] = types.ChatFrameEventHash(events[i])
	}
	ev := ChatFrameEventCountEvidence{
		PrevContentHash:  types.ChatFrameSeed("escrow-1", 1, testPromptHash),
		EventHashes:      hashes,
		OpenIndex:        0,
		OpenEvent:        events[0],
		ClaimedCounts:    signed.chunkTokenCounts,
		WindowTokenCount: signed.tokenCount,
	}
	require.False(t, ev.CountMismatch())
}

// Test flow:
//  1. Write a content line, then a role-only line past 1 MiB in the same event.
//  2. Assert the earlier content still counts and the oversized role line does not.
func TestChatFrameSink_OversizeRoleLineKeepsTheContentBeforeIt(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	sink.SignFrames(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

	// One event: a content line, then a role-only line, with no blank line between them.
	_, err := sink.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n"))
	require.NoError(t, err)

	prefix := `data: {"choices":[{"delta":{"role":"assistant","pad":"`
	closing := `"}}]}` + "\n\n"
	body := prefix + strings.Repeat("x", 1100<<10) + closing
	for len(body) > 0 {
		n := 32 << 10
		if n > len(body) {
			n = len(body)
		}
		_, err := sink.Write([]byte(body[:n]))
		require.NoError(t, err)
		body = body[n:]
	}
	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())

	_, check := verifyFrames(t, frames, func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.False(t, check.TokenCountMismatch)
	require.Equal(t, uint64(1), check.ContentTokens)
}

// Test flow:
//  1. Write a content line with no blank line, FlushNow, then finish the event and [DONE].
//  2. Assert the unfinished event is kept and the stream verifies.
func TestChatFrameSink_FlushNowKeepsAnUnfinishedEvent(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

	_, err := sink.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n"))
	require.NoError(t, err)
	require.NoError(t, sink.FlushNow())
	_, err = sink.Write([]byte("\ndata: [DONE]\n\n"))
	require.NoError(t, err)
	require.NoError(t, sink.Close())

	_, check := verifyFrames(t, frames, func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.False(t, check.TokenCountMismatch)
}

// Test flow:
//  1. On an unsigned sink, write a CRLF-terminated event, then an event that ends in CR LF LF.
//  2. Assert the CRLF event flushes, and CR LF LF does not count as a finished event.
func TestChatFrameSink_UnsignedCRLFFlushesAtTheEvent(t *testing.T) {
	var n int
	sink := NewChatFrameSink(func(chunk []byte) error {
		if len(chunk) > 0 {
			n++
		}
		return nil
	})
	_, err := sink.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r\n\r\n"))
	require.NoError(t, err)
	require.NoError(t, sink.FlushErr())
	require.Equal(t, 1, n)

	_, err = sink.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\r\n\n"))
	require.NoError(t, err)
	require.NoError(t, sink.FlushErr())
	require.Equal(t, 1, n)

	_, err = sink.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"c\"}}]}\n\n"))
	require.NoError(t, err)
	require.NoError(t, sink.FlushErr())
	require.Equal(t, 2, n)
}

// Test flow:
//  1. Set the gzip coalesce cut to MaxInt32+1.
//  2. Assert the stored cut clamps to the coalesce maximum.
func TestSetChatGzipCoalesce_ClampsAboveInt32(t *testing.T) {
	prev := chatGzipCut()
	t.Cleanup(func() { SetChatGzipCoalesce(prev) })
	SetChatGzipCoalesce(int(int64(math.MaxInt32) + 1))
	require.Equal(t, chatGzipCoalesceMax, chatGzipCut())
}
