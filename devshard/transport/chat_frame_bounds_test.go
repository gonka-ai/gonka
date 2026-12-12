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
	"devshard/types"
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

func TestChatFrameVerifier_CapsSignatureCadenceAndCount(t *testing.T) {
	t.Run("tiny signed events hit cadence ceiling early", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
		ev := []byte(contentEvent("tok"))
		require.Less(t, len(ev), 64)

		type signedEv struct {
			sig         []byte
			streamBytes uint64
			tokens      uint64
			counts      []uint64
		}
		const total = 50
		items := make([]signedEv, 0, total)
		for i := 1; i <= total; i++ {
			signer.add(ev)
			signer.endEvent(1)
			sig, streamBytes, counts, err := signer.sign(uint64(i))
			require.NoError(t, err)
			items = append(items, signedEv{
				sig:         sig,
				streamBytes: streamBytes,
				tokens:      uint64(i),
				counts:      counts,
			})
		}

		// Streaming delivery: verifier verifies only within initial slack and
		// stops verifying before spending CPU on the remaining 40+ signatures.
		vStream := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
			return addr == key.Address()
		})
		for _, it := range items {
			vStream.Frame(it.sig, it.streamBytes, it.tokens, testChunkTime, it.counts)
			vStream.Write(ev)
			vStream.NoteEvent(ev)
		}
		vStream.Close()
		checkStream := vStream.Check()
		require.NotEmpty(t, checkStream.Invalid)
		require.Contains(t, checkStream.Invalid, "cadence")
		require.LessOrEqual(t, vStream.verified, uint64(10), "secp256k1 verification must stop early")
		require.LessOrEqual(t, checkStream.Signed, uint64(10))
		require.LessOrEqual(t, len(checkStream.TokenCounts), 10)

		// Queued-ahead delivery: cadence rejection happens in Frame before any
		// signature is verified, leaving Signed == 0 and verified == 0.
		vQueued := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
			return addr == key.Address()
		})
		for _, it := range items {
			vQueued.Frame(it.sig, it.streamBytes, it.tokens, testChunkTime, it.counts)
		}
		for range items {
			vQueued.Write(ev)
			vQueued.NoteEvent(ev)
		}
		vQueued.Close()
		checkQueued := vQueued.Check()
		require.NotEmpty(t, checkQueued.Invalid)
		require.Contains(t, checkQueued.Invalid, "cadence")
		require.Zero(t, vQueued.verified)
		require.Zero(t, checkQueued.Signed)
	})

	t.Run("four rapid signatures pass under initial slack", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
			return addr == key.Address()
		})

		steps := []struct {
			ev    string
			count uint64
			total uint64
		}{
			{ev: "data: {\"devshard_receipt\":{}}\n\n", count: 0, total: 0},
			{ev: contentEvent("t1"), count: 1, total: 1},
			{ev: contentEvent("t2"), count: 1, total: 2},
			{ev: "data: [DONE]\n\n", count: 0, total: 2},
		}
		for _, st := range steps {
			raw := []byte(st.ev)
			signer.add(raw)
			signer.endEvent(st.count)
			sig, streamBytes, counts, err := signer.sign(st.total)
			require.NoError(t, err)
			v.Frame(sig, streamBytes, st.total, testChunkTime, counts)
			v.Write(raw)
			v.NoteEvent(raw)
		}
		require.Less(t, v.streamBytes, uint64(512), "total stream stays below one 512B cadence step")
		v.Close()

		check := v.Check()
		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(4), check.Signed)
		require.Equal(t, []uint64{0, 1, 2, 2}, check.TokenCounts)
		require.False(t, check.TokenCountMismatch)
	})

	t.Run("absolute count cap at 4096 rejects 4097th signature", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		ev := []byte(contentEvent("tok"))
		prev := types.ChatFrameSeed("escrow-1", 1, testPromptHash)
		contentHash := types.ChatFrameCombine(prev, [][]byte{types.ChatFrameEventHash(ev)})
		preimage, err := chatFramePreimage("escrow-1", 1, contentHash, 1, []uint64{1})
		require.NoError(t, err)
		full, err := key.Sign(preimage)
		require.NoError(t, err)
		sig, err := signing.CompactSignature(full)
		require.NoError(t, err)

		// Byte-rate budget at 5,000,000 bytes is 4 + 5_000_000/512 = 9769 >> 4097,
		// isolating the absolute 4096-signature stream cap.
		const hugeStreamBytes uint64 = 5_000_000

		// Frame rejects the 4097th signature before queueing or verifying.
		vFrame := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
			return addr == key.Address()
		})
		vFrame.verified = 4096
		vFrame.lastAt = hugeStreamBytes - uint64(len(ev))
		vFrame.streamBytes = hugeStreamBytes - uint64(len(ev))
		vFrame.notedBytes = hugeStreamBytes - uint64(len(ev))

		vFrame.Frame(sig, hugeStreamBytes, 1, testChunkTime, []uint64{1})
		vFrame.Write(ev)
		vFrame.NoteEvent(ev)
		vFrame.Close()

		checkFrame := vFrame.Check()
		require.NotEmpty(t, checkFrame.Invalid)
		require.Contains(t, checkFrame.Invalid, "4096")
		require.Equal(t, uint64(4096), vFrame.verified)
		require.Empty(t, vFrame.pending)
		require.Zero(t, checkFrame.Signed)

		// verify also enforces the cap before running secp256k1 recovery/verify.
		vVerify := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
			return addr == key.Address()
		})
		vVerify.verified = 4096
		vVerify.group = [][]byte{types.ChatFrameEventHash(ev)}
		vVerify.eventCounts = []uint64{1}

		vVerify.verify(pendingFrameSig{
			frame:       4097,
			at:          hugeStreamBytes,
			tokens:      1,
			eventCounts: []uint64{1},
			sig:         sig,
		})
		require.NotEmpty(t, vVerify.Check().Invalid)
		require.Contains(t, vVerify.Check().Invalid, "4096")
		require.Equal(t, uint64(4096), vVerify.verified)
		require.Empty(t, vVerify.candidates)
	})
}
