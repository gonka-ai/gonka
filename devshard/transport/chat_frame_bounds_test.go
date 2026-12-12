package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
)

func TestChatFrameVerifier_RejectsOversizedEventTokenCountsBeforeQueueing(t *testing.T) {
	t.Run("oversized eventTokenCounts", func(t *testing.T) {
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, nil)
		sig := make([]byte, signing.CompactSignatureSize)
		oversized := make([]uint64, 100_000)
		v.Frame(sig, 1024, 100_000, testChunkTime, oversized)

		require.NotEmpty(t, v.Check().Invalid)
		require.Empty(t, v.pending)
	})

	t.Run("empty eventTokenCounts", func(t *testing.T) {
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, nil)
		sig := make([]byte, signing.CompactSignatureSize)
		v.Frame(sig, 1024, 0, testChunkTime, nil)

		require.NotEmpty(t, v.Check().Invalid)
		require.Empty(t, v.pending)
	})
}

type observingCountingReader struct {
	*countingReader
	maxGroup  int
	maxCounts int
}

func (o *observingCountingReader) NoteEvent(ev []byte) {
	o.countingReader.NoteEvent(ev)
	if n := len(o.frames.group); n > o.maxGroup {
		o.maxGroup = n
	}
	if n := len(o.frames.eventCounts); n > o.maxCounts {
		o.maxCounts = n
	}
}

func TestChatFrameVerifier_BoundsUnsignedAndSettledEventSlices(t *testing.T) {
	const limit = MaxChatFrameSignEvery * 4

	t.Run("unsigned stream bounds event slices and stays valid", func(t *testing.T) {
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(string) bool {
			t.Fatal("unsigned stream must not ask about a signer")
			return false
		})
		ev := []byte(contentEvent("tok"))
		const totalEvents = 20_000
		for i := 0; i < totalEvents; i++ {
			v.Frame(nil, 0, 0, testChunkTime, nil)
			v.Write(ev)
			v.NoteEvent(ev)
		}
		require.LessOrEqual(t, len(v.group), limit)
		require.LessOrEqual(t, len(v.eventCounts), limit)

		v.Close()
		check := v.Check()
		require.Empty(t, check.Invalid)
		require.Zero(t, check.Signed)
		require.Equal(t, uint64(totalEvents), check.Frames)
	})

	t.Run("signature after event window overflow fails cleanly", func(t *testing.T) {
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, nil)
		ev := []byte(contentEvent("tok"))
		const totalEvents = limit + 10
		for i := 0; i < totalEvents; i++ {
			v.Frame(nil, 0, 0, testChunkTime, nil)
			v.Write(ev)
			v.NoteEvent(ev)
		}
		v.Frame(make([]byte, signing.CompactSignatureSize), uint64(totalEvents*len(ev))+16, 1, testChunkTime, []uint64{1})
		require.NotEmpty(t, v.Check().Invalid)
		require.Empty(t, v.pending)
		require.Empty(t, v.group)
		require.Empty(t, v.eventCounts)
	})

	t.Run("signed windows drain settled event slices", func(t *testing.T) {
		signer := testutil.MustGenerateKey(t)
		schedule := &host.ChatFrameSchedule{Join: 5, SignEvery: 20}
		_, frames := executorStream(t, schedule, signer, 500)

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
			return addr == signer.Address()
		})
		gz, err := gzip.NewReader(&frameFeed{frames: frames, verifier: v})
		require.NoError(t, err)
		defer gz.Close()

		obs := &observingCountingReader{
			countingReader: &countingReader{r: gz, frames: v},
		}
		client := &HTTPClient{config: DefaultClientConfig()}
		_, err = client.parseSSEResponse(context.Background(), 1, obs, io.Discard, nil)
		require.NoError(t, err)

		require.Less(t, obs.maxGroup, 50, "settled event hashes must drain after each verified window")
		require.Less(t, obs.maxCounts, 50, "settled event counts must drain after each verified window")
		require.Empty(t, v.group)
		require.Empty(t, v.eventCounts)

		v.Close()
		check := v.Check()
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.GreaterOrEqual(t, check.Signed, uint64(25))
		require.Equal(t, uint64(500), check.ContentTokens)
	})
}

type scriptChatHandler struct {
	rpcpbconnect.UnimplementedSessionServiceHandler
	send func(ctx context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error
}

func (h *scriptChatHandler) Chat(ctx context.Context, _ *connect.Request[rpcpb.SignedEnvelope], stream *connect.ServerStream[rpcpb.ChatFrame]) error {
	return h.send(ctx, stream)
}

func startScriptChatServer(t *testing.T, send func(ctx context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error) *httptest.Server {
	t.Helper()
	path, handler := rpcpbconnect.NewSessionServiceHandler(&scriptChatHandler{send: send})
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestParseChatStream_AbortsEmptyDeflateFrameFlood(t *testing.T) {
	// Valid 10-byte RFC 1952 gzip header (CM=8 deflate, FLG=0, OS=unknown).
	gzipHeader := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff}
	// Non-final empty RFC 1951 DEFLATE stored block (BFINAL=0, BTYPE=00, LEN=0, NLEN=0xffff).
	emptyStoredBlock := []byte{0x00, 0x00, 0x00, 0xff, 0xff}

	t.Run("five-byte empty deflate stored block frames", func(t *testing.T) {
		srv := startScriptChatServer(t, func(ctx context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error {
			if err := stream.Send(&rpcpb.ChatFrame{Chunk: gzipHeader}); err != nil {
				return err
			}
			for i := 0; i < 5_000; i++ {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := stream.Send(&rpcpb.ChatFrame{Chunk: emptyStoredBlock}); err != nil {
					return err
				}
			}
			return nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := rpcpbconnect.NewSessionServiceClient(srv.Client(), srv.URL)
		cs, err := client.Chat(ctx, connect.NewRequest(&rpcpb.SignedEnvelope{}))
		require.NoError(t, err)
		defer cs.Close()

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, nil)
		rpc := &RPCClient{HTTPClient: &HTTPClient{config: DefaultClientConfig()}}
		_, err = rpc.parseChatStream(ctx, 1, cs, io.Discard, nil, v)

		require.ErrorIs(t, err, ErrSSEStreamTooLarge)
		require.LessOrEqual(t, v.Check().Frames, uint64(100), "must abort empty-DEFLATE flood well before consuming all 5000 frames")
	})

	t.Run("compressed bytes ceiling with one-byte progress per frame", func(t *testing.T) {
		// One stored block of 1 byte (':') followed by 2048 empty stored blocks (~10 KiB compressed per 1 byte output).
		var paddedFrame bytes.Buffer
		paddedFrame.Write([]byte{0x00, 0x01, 0x00, 0xfe, 0xff, ':'})
		for i := 0; i < 2048; i++ {
			paddedFrame.Write(emptyStoredBlock)
		}
		chunk := paddedFrame.Bytes()

		srv := startScriptChatServer(t, func(ctx context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error {
			if err := stream.Send(&rpcpb.ChatFrame{Chunk: gzipHeader}); err != nil {
				return err
			}
			for i := 0; i < 200; i++ {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := stream.Send(&rpcpb.ChatFrame{Chunk: chunk}); err != nil {
					return err
				}
			}
			return nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := rpcpbconnect.NewSessionServiceClient(srv.Client(), srv.URL)
		cs, err := client.Chat(ctx, connect.NewRequest(&rpcpb.SignedEnvelope{}))
		require.NoError(t, err)
		defer cs.Close()

		cfg := DefaultClientConfig()
		cfg.MaxSSEStreamBytes = 4 << 10
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, nil)
		rpc := &RPCClient{HTTPClient: &HTTPClient{config: cfg}}
		_, err = rpc.parseChatStream(ctx, 1, cs, io.Discard, nil, v)

		require.ErrorIs(t, err, ErrSSEStreamTooLarge)
		require.Less(t, v.Check().Frames, uint64(150))
	})
}

func TestParseSSEResponse_RejectsOversizedMultiLineEvent(t *testing.T) {
	cfg := DefaultClientConfig()
	cfg.MaxSSEEventBytes = 64 * 1024
	client := &HTTPClient{escrowID: "escrow-1", config: cfg}

	line := ": " + strings.Repeat("p", 1021) + "\n"
	require.Len(t, line, 1024)
	payload := strings.Repeat(line, 256) + "\ndata: [DONE]\n\n"

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, nil)
	cr := &countingReader{r: strings.NewReader(payload), frames: v}

	_, err := client.parseSSEResponse(context.Background(), 1, cr, io.Discard, nil)
	require.ErrorIs(t, err, ErrSSEEventTooLarge)
	require.Less(t, cr.n, int64(len(payload)), "must abort near MaxSSEEventBytes rather than reading the whole payload")
}
