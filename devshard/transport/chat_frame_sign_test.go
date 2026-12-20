package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"common/completionapi"

	"devshard/gatewayprotocol/streamevidence"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"
)

type sentFrame struct {
	chunk            []byte
	sig              []byte
	streamBytes      uint64
	tokenCount       uint64
	chunkTokenCounts []uint64
	timestamp        int64
}

const testChunkTime int64 = 1_700_000_000_000

func newRecordingSink(frames *[]sentFrame) *ChatFrameSink {
	return NewSignedChatFrameSink(func(chunk, sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, chunkTokenCounts []uint64) error {
		*frames = append(*frames, sentFrame{
			chunk:            append([]byte(nil), chunk...),
			sig:              append([]byte(nil), sig...),
			streamBytes:      streamBytes,
			tokenCount:       tokenCount,
			chunkTokenCounts: append([]uint64(nil), chunkTokenCounts...),
			timestamp:        timestampUnixMs,
		})
		return nil
	})
}

var testPromptHash = bytes.Repeat([]byte{7}, 32)

// executorStream runs the executor's write pattern through a signing sink:
// the receipt with FlushNow, n content tokens, [DONE] and meta. A role-only
// delta is not part of this helper's pattern (see RoleOnlyBindsTheServedHash).
func executorStream(t *testing.T, schedule *host.ChatFrameSchedule, signer signing.Signer, n int) (string, []sentFrame) {
	t.Helper()
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	sink.SignFrames(schedule, NewChatFrameSigner(signer, "escrow-1", 1, testPromptHash))
	var body strings.Builder
	write := func(event string) {
		body.WriteString(event)
		require.NoError(t, relaySSELines(event, sink))
	}
	write("data: {\"devshard_receipt\":{}}\n\n")
	require.NoError(t, sink.FlushNow())
	for i := 1; i <= n; i++ {
		write(vllmTokenEvent(i, fmt.Sprintf(" tok%d", i)))
	}
	write("data: [DONE]\n\n")
	body.WriteString("data: {\"devshard_meta\":{}}\n\n")
	_, err := fmt.Fprint(sink, "data: {\"devshard_meta\":{}}\n\n")
	require.NoError(t, err)
	require.NoError(t, sink.Close())
	return body.String(), frames
}

// verifyFrames reads frames the way the gateway does: the verifier sees each
// frame's signature as it arrives and the decompressed bytes as they inflate.
func verifyFrames(t *testing.T, frames []sentFrame, allowed func(string) bool) (string, host.ChatFrameCheck) {
	t.Helper()
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, allowed)
	r := &frameFeed{frames: frames, verifier: v}
	gz, err := gzip.NewReader(r)
	require.NoError(t, err)
	var out bytes.Buffer
	buf := make([]byte, 7) // small reads cross frame boundaries
	for {
		n, err := gz.Read(buf)
		if n > 0 {
			v.Write(buf[:n])
			out.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}
	noteFinishedEvents(v, out.Bytes())
	v.Close()
	return out.String(), v.Check()
}

func noteFinishedEvents(v *ChatFrameVerifier, stream []byte) {
	for len(stream) > 0 {
		i := bytes.Index(stream, []byte("\n\n"))
		if i < 0 {
			return
		}
		v.NoteEvent(stream[:i+2])
		stream = stream[i+2:]
	}
}

type frameFeed struct {
	frames   []sentFrame
	verifier *ChatFrameVerifier
	buf      []byte
}

func (f *frameFeed) Read(p []byte) (int, error) {
	if len(f.buf) == 0 {
		if len(f.frames) == 0 {
			return 0, io.EOF
		}
		frame := f.frames[0]
		f.frames = f.frames[1:]
		f.verifier.Frame(frame.sig, frame.streamBytes, frame.tokenCount, frame.timestamp, frame.chunkTokenCounts)
		f.buf = frame.chunk
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

func signedCount(frames []sentFrame) int {
	n := 0
	for _, f := range frames {
		if len(f.sig) > 0 {
			n++
		}
	}
	return n
}

// Test flow:
//  1. Build a chat-frame preimage from escrow, inference, content hash, token count, and event counts.
//  2. Unmarshal the protobuf body and list its fields and wire numbers.
//  3. Assert the signed message carries those five fields and omits sequence and stream bytes.
func TestChatFramePreimage_OmitsSeqAndStreamBytes(t *testing.T) {
	contentHash := bytes.Repeat([]byte{9}, 32)
	counts := []uint64{2, 5, 4}
	preimage, err := chatFramePreimage("escrow-1", 7, contentHash, 11, counts)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(preimage, []byte(types.DomainChatFrame)))
	body := preimage[len(types.DomainChatFrame):]

	msg := &types.ChatFrameSignatureContent{}
	require.NoError(t, proto.Unmarshal(body, msg))
	require.Equal(t, "escrow-1", msg.GetEscrowId())
	require.Equal(t, uint64(7), msg.GetInferenceId())
	require.Equal(t, contentHash, msg.GetContentHash())
	require.Equal(t, uint64(11), msg.GetTokenCount())
	require.Equal(t, counts, msg.GetEventTokenCounts())

	fields := msg.ProtoReflect().Descriptor().Fields()
	names := make([]string, 0, fields.Len())
	for i := 0; i < fields.Len(); i++ {
		names = append(names, string(fields.Get(i).Name()))
	}
	require.Equal(t, []string{"escrow_id", "inference_id", "content_hash", "token_count", "event_token_counts"}, names)

	var nums []protowire.Number
	rest := body
	for len(rest) > 0 {
		num, typ, n := protowire.ConsumeTag(rest)
		require.Positive(t, n)
		rest = rest[n:]
		vn := protowire.ConsumeFieldValue(num, typ, rest)
		require.Positive(t, vn)
		rest = rest[vn:]
		nums = append(nums, num)
	}
	require.Equal(t, []protowire.Number{1, 2, 3, 4, 5}, nums)

	other, err := chatFramePreimage("escrow-1", 7, contentHash, 12, counts)
	require.NoError(t, err)
	require.NotEqual(t, preimage, other, "token_count is inside the preimage")
}

// Test flow:
//  1. Ask the schedule helpers for Join and SignEvery on a nil schedule, an empty schedule, and values below, at, and above the bounds.
//  2. Assert a missing schedule takes the defaults, SignEvery below the floor clamps up, and a value past the cap clamps down.
func TestChatFrameSink_DefaultJoinAndSignConstants(t *testing.T) {
	require.Equal(t, int(types.DefaultChatFrameJoin), chatFrameJoin(nil))
	require.Equal(t, int(types.DefaultChatFrameSignEvery), chatFrameSignEvery(nil))
	require.Equal(t, int(types.DefaultChatFrameSignEvery), chatFrameSignEvery(&host.ChatFrameSchedule{}))
	require.Equal(t, int(types.MinChatFrameSignEvery), chatFrameSignEvery(&host.ChatFrameSchedule{SignEvery: 1}))
	require.Equal(t, int(types.MinChatFrameSignEvery), chatFrameSignEvery(&host.ChatFrameSchedule{SignEvery: 10}))
	require.Equal(t, int(types.MinChatFrameSignEvery), chatFrameSignEvery(&host.ChatFrameSchedule{SignEvery: 11}))
	require.Equal(t, int(types.DefaultChatFrameSignEvery), chatFrameSignEvery(&host.ChatFrameSchedule{SignEvery: 61}))
	require.Equal(t, int(types.MaxChatFrameSignEvery), chatFrameSignEvery(&host.ChatFrameSchedule{SignEvery: types.MaxChatFrameSignEvery + 1}))
}

type chunkWant struct {
	tokens []string
	done   bool
	signed bool
	count  uint64
	// absent is the content token that opened the next chunk. A signature
	// over this chunk does not cover it.
	absent string
}

// Test flow:
//  1. Drive content tokens through schedules that vary Join and SignEvery, including the defaults.
//  2. Collect the content chunks, their signatures, and the token that opens the next chunk.
//  3. Assert the first token waits, later chunks fill Join, and SignEvery plus the tail decide which chunks are signed.
func TestChatFrameSink_JoinEveryXSignEveryN(t *testing.T) {
	cases := []struct {
		name        string
		join, every uint32
		tokens      int
		want        []chunkWant
	}{
		{
			name:   "defaults, short of a checkpoint",
			join:   5,
			every:  13,
			tokens: 10,
			want: []chunkWant{
				{tokens: []string{"t1"}},
				{tokens: []string{"t2", "t3", "t4", "t5", "t6"}},
				{tokens: []string{"t7", "t8", "t9", "t10"}, done: true, signed: true, count: 10},
			},
		},
		{
			// SignEvery below 11 is raised to 11. Join=2 still packs wire frames;
			// a signature fires once 11 content tokens are attested.
			name:   "schedule below the floor signs every eleven tokens",
			join:   2,
			every:  1,
			tokens: 13,
			want: []chunkWant{
				{tokens: []string{"t1"}},
				{tokens: []string{"t2", "t3"}},
				{tokens: []string{"t4", "t5"}},
				{tokens: []string{"t6", "t7"}},
				{tokens: []string{"t8", "t9"}},
				{tokens: []string{"t10", "t11"}, signed: true, count: 11, absent: "t12"},
				{tokens: []string{"t12", "t13"}, done: true, signed: true, count: 13},
			},
		},
		{
			name:   "one token",
			join:   5,
			every:  13,
			tokens: 1,
			want: []chunkWant{
				{tokens: []string{"t1"}, done: true, signed: true, count: 1},
			},
		},
		{
			name:   "empty",
			join:   5,
			every:  13,
			tokens: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, frames := driveTokens(t, &host.ChatFrameSchedule{Join: tc.join, SignEvery: tc.every}, tc.tokens, true)
			chunks := contentChunks(t, frames)
			require.Len(t, chunks, len(tc.want))
			var signedN int
			for i, want := range tc.want {
				got := chunks[i]
				if want.signed {
					signedN++
					require.NotEmpty(t, got.frame.sig)
					require.Equal(t, want.count, got.frame.tokens, "token_count")
					prefix := inflateSent(t, sentOnly(frames)[:got.end+1])
					require.Equal(t, uint64(len(prefix)), got.frame.streamBytes)
					requireContentHash(t, key, got.frame.tokens, frames, got.end, got.frame.sig)
					if want.absent != "" {
						require.NotContains(t, prefix, contentMarker(want.absent), "the token that opened the next chunk is not in the signed prefix")
						require.Contains(t, inflateSent(t, sentOnly(frames)), contentMarker(want.absent))
					}
				} else {
					require.Empty(t, got.frame.sig)
					prefix := inflateSent(t, sentOnly(frames)[:got.end+1])
					require.Equal(t, uint64(len(prefix)), got.frame.streamBytes)
				}
				for _, tok := range want.tokens {
					require.Contains(t, got.text, contentMarker(tok))
				}
				if want.done {
					require.Contains(t, got.text, "data: [DONE]")
				} else {
					require.NotContains(t, got.text, "[DONE]")
				}
			}
			full := inflateSent(t, sentOnly(frames))
			prev := 0
			for i := 1; i <= tc.tokens; i++ {
				at := strings.Index(full, contentMarker(fmt.Sprintf("t%d", i)))
				require.GreaterOrEqual(t, at, prev, "token t%d", i)
				prev = at
			}
			if tc.tokens == 0 {
				require.NotContains(t, full, "[DONE]")
				require.Zero(t, signedCount(sentOnly(frames)))
				require.Empty(t, frames)
				return
			}
			got, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
			require.Equal(t, full, got)
			require.Empty(t, check.Invalid)
			require.Equal(t, uint64(signedN), check.Signed)
		})
	}
}

// Test flow:
//  1. Drive five content tokens with Join 2 and SignEvery 3, which is below the SignEvery floor.
//  2. Assert the first two joins leave unsigned and the tail signature covers all five tokens and [DONE].
func TestChatFrameSink_SignEveryCoversUnsignedJoins(t *testing.T) {
	// SignEvery 3 is below the floor, so these five tokens sign only on the tail.
	key, frames := driveTokens(t, &host.ChatFrameSchedule{Join: 2, SignEvery: 3}, 5, true)
	chunks := contentChunks(t, frames)
	require.Len(t, chunks, 3)
	require.Empty(t, chunks[0].frame.sig)
	require.Empty(t, chunks[1].frame.sig)
	require.NotEmpty(t, chunks[2].frame.sig, "the tail signs the unsigned joins")
	require.Equal(t, uint64(5), chunks[2].frame.tokens)

	prefix := inflateSent(t, sentOnly(frames)[:chunks[2].end+1])
	require.Contains(t, prefix, contentMarker("t1"))
	require.Contains(t, prefix, contentMarker("t2"))
	require.Contains(t, prefix, contentMarker("t3"))
	require.Contains(t, prefix, contentMarker("t4"))
	require.Contains(t, prefix, contentMarker("t5"))
	require.Contains(t, prefix, "data: [DONE]")
	requireContentHash(t, key, chunks[2].frame.tokens, frames, chunks[2].end, chunks[2].frame.sig)
	require.Equal(t, uint64(len(prefix)), chunks[2].frame.streamBytes)

	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(1), check.Signed)
}

// fakeChunkHold replaces the hold timer and clock. fire runs the timer callback
// as if it had gone off; advance moves the clock.
type fakeChunkHold struct {
	fire    func()
	arms    int
	now     time.Time
	advance func(time.Duration)
}

func hookChunkHold(t *testing.T) *fakeChunkHold {
	t.Helper()
	h := &fakeChunkHold{now: time.Unix(1_700_000_000, 0)}
	h.advance = func(d time.Duration) { h.now = h.now.Add(d) }
	prevAfter, prevNow := chatFrameAfterFunc, chatFrameHoldNow
	t.Cleanup(func() { chatFrameAfterFunc, chatFrameHoldNow = prevAfter, prevNow })
	chatFrameHoldNow = func() time.Time { return h.now }
	chatFrameAfterFunc = func(d time.Duration, f func()) *time.Timer {
		require.Equal(t, chatFrameChunkMaxHold, d)
		h.arms++
		h.fire = f
		return time.NewTimer(time.Hour)
	}
	return h
}

// Test flow:
//  1. Hook the timer and clock so the Join max-hold fires without sleeping 15s.
//  2. Open a Join=64 chunk with one content token after the first-token lookahead.
//  3. Fire the hold timer and assert the partial chunk left without waiting for Join.
//  4. Finish with [DONE] and assert the verifier accepts the signed stream.
//  5. Assert MaxChatFrameJoin is still 64.
func TestChatFrameSink_UnfilledJoinFlushesAtMaxHold(t *testing.T) {
	require.Equal(t, uint32(64), types.MaxChatFrameJoin)
	require.Equal(t, 15*time.Second, chatFrameChunkMaxHold)
	hold := hookChunkHold(t)

	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, key, &frames)

	require.NoError(t, relaySSELines("data: {\"devshard_receipt\":{}}\n\n", sink))
	require.NoError(t, sink.FlushNow())
	receiptChunks := len(contentChunks(t, frames))
	require.Greater(t, receiptChunks, 0, "FlushNow sends the receipt frame")

	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.Len(t, contentChunks(t, frames), receiptChunks, "first content token waits for the second")
	require.NoError(t, relaySSELines(contentEvent("t2"), sink))
	chunks := contentChunks(t, frames)
	require.Len(t, chunks, receiptChunks+1, "t1 leaves when t2 opens the Join=64 chunk")
	require.Contains(t, chunks[receiptChunks].text, contentMarker("t1"))
	require.NotContains(t, chunks[receiptChunks].text, contentMarker("t2"))
	require.NotNil(t, hold.fire, "open Join chunk must arm the max-hold timer")

	hold.advance(chatFrameChunkMaxHold)
	hold.fire()
	chunks = contentChunks(t, frames)
	require.Len(t, chunks, receiptChunks+2, "max-hold must flush the unfilled Join chunk")
	require.Contains(t, chunks[receiptChunks+1].text, contentMarker("t2"))
	require.NotContains(t, chunks[receiptChunks+1].text, "[DONE]")

	require.NoError(t, relaySSELines(contentEvent("t3"), sink))
	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())

	full := inflateSent(t, sentOnly(frames))
	require.Contains(t, full, contentMarker("t1"))
	require.Contains(t, full, contentMarker("t2"))
	require.Contains(t, full, contentMarker("t3"))
	require.Contains(t, full, "data: [DONE]")
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.Greater(t, check.Signed, uint64(0))
}

// driveUnfilledJoin is the UnfilledJoin stream: a receipt, one token held
// until the next, a 15s flush of the short Join chunk, then [DONE].
func driveUnfilledJoin(t *testing.T) (*signing.Secp256k1Signer, []scheduleFrame) {
	t.Helper()
	hold := hookChunkHold(t)
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, key, &frames)

	require.NoError(t, relaySSELines("data: {\"devshard_receipt\":{}}\n\n", sink))
	require.NoError(t, sink.FlushNow())
	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.NoError(t, relaySSELines(contentEvent("t2"), sink))
	require.NotNil(t, hold.fire)
	hold.advance(chatFrameChunkMaxHold)
	hold.fire()
	require.NoError(t, relaySSELines(contentEvent("t3"), sink))
	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	return key, frames
}

func lastSignedIndex(frames []sentFrame) int {
	for i := len(frames) - 1; i >= 0; i-- {
		if len(frames[i].sig) > 0 {
			return i
		}
	}
	return -1
}

// Test flow: the same 15s flush and [DONE] as UnfilledJoin. A tail signed by
// another key is not accepted. A tail whose signed per-event counts swap a 0
// and a 1, keeping the sum, still verifies and is a count mismatch.
func TestChatFrameSink_TimedFlushCatchesADishonestTail(t *testing.T) {
	t.Run("another key", func(t *testing.T) {
		key, frames := driveUnfilledJoin(t)
		sent := sentOnly(frames)
		_, honest := verifyFrames(t, sent, func(addr string) bool { return addr == key.Address() })
		require.Empty(t, honest.Invalid)
		require.Greater(t, honest.Signed, uint64(0))

		tail := lastSignedIndex(sent)
		require.GreaterOrEqual(t, tail, 0)
		other := testutil.MustGenerateKey(t)
		full, err := other.Sign([]byte("not the chat-frame preimage"))
		require.NoError(t, err)
		foreign, err := signing.CompactSignature(full)
		require.NoError(t, err)
		sent[tail].sig = foreign

		_, check := verifyFrames(t, sent, func(addr string) bool { return addr == key.Address() })
		require.NotEmpty(t, check.Invalid)
		// The first signature recovers two keys. The tail never picks one, so
		// Close does not credit that frame — or the earlier one.
		require.Equal(t, uint64(0), check.Signed)
	})

	t.Run("swapped event counts", func(t *testing.T) {
		key, frames := driveUnfilledJoin(t)
		sent := sentOnly(frames)
		tail := lastSignedIndex(sent)
		require.GreaterOrEqual(t, tail, 0)
		counts := append([]uint64(nil), sent[tail].chunkTokenCounts...)
		one, zero := -1, -1
		for i, c := range counts {
			if c == 1 && one < 0 {
				one = i
			}
			if c == 0 && zero < 0 {
				zero = i
			}
		}
		require.GreaterOrEqual(t, one, 0)
		require.GreaterOrEqual(t, zero, 0)
		counts[one], counts[zero] = counts[zero], counts[one]
		sent[tail].chunkTokenCounts = counts
		// The counts are inside the preimage, so the lie is what this key signed.
		// An untouched signature over the true counts is the other subtest.
		sent[tail].sig = signFrameCounts(t, key, frames, tail, counts)

		_, check := verifyFrames(t, sent, func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.Greater(t, check.Signed, uint64(0))
		require.True(t, check.TokenCountMismatch)
	})
}

// signFrameCounts re-signs one frame's window with counts, leaving earlier
// signatures and the cumulative token_count as they were.
func signFrameCounts(t *testing.T, key *signing.Secp256k1Signer, frames []scheduleFrame, at int, counts []uint64) []byte {
	t.Helper()
	full := inflateSent(t, sentOnly(frames[:at+1]))
	var events [][]byte
	for rest := []byte(full); len(rest) > 0; {
		i := indexSSEEventEnd(rest)
		require.Greater(t, i, 0)
		events = append(events, append([]byte(nil), rest[:i]...))
		rest = rest[i:]
	}
	prev := types.ChatFrameSeed("escrow-1", 1, testPromptHash)
	eventIdx := 0
	var preimage []byte
	for i, frame := range frames[:at+1] {
		if len(frame.sig) == 0 {
			continue
		}
		window := frame.chunkTokenCounts
		if i == at {
			window = counts
		}
		group := make([][]byte, len(window))
		for j := range window {
			group[j] = types.ChatFrameEventHash(events[eventIdx])
			eventIdx++
		}
		contentHash := types.ChatFrameCombine(prev, group)
		var err error
		preimage, err = chatFramePreimage("escrow-1", 1, contentHash, frame.tokens, window)
		require.NoError(t, err)
		prev = contentHash
	}
	fullSig, err := key.Sign(preimage)
	require.NoError(t, err)
	compact, err := signing.CompactSignature(fullSig)
	require.NoError(t, err)
	return compact
}

// Test flow: a host that fills Join before 15s flushes on Join; the
// max-hold timer must not force an extra wait or an extra flush, and the
// stream keeps one timer however many chunks it sends.
func TestChatFrameSink_FullJoinFlushesBeforeMaxHold(t *testing.T) {
	hold := hookChunkHold(t)

	key, frames := driveTokens(t, &host.ChatFrameSchedule{Join: 2, SignEvery: 61}, 5, true)
	chunks := contentChunks(t, frames)
	require.GreaterOrEqual(t, len(chunks), 3)
	require.Equal(t, 1, hold.arms, "one hold timer per stream")
	full := inflateSent(t, sentOnly(frames))
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.Contains(t, full, contentMarker("t5"))
}

// Test flow: the timer armed for a chunk that already left on Join fires
// while a younger chunk is open. It must re-arm for the young chunk's own
// deadline instead of flushing it early, then flush it once that passes.
func TestChatFrameSink_StaleHoldDoesNotFlushAYoungerChunk(t *testing.T) {
	hold := hookChunkHold(t)
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 2, SignEvery: 61}, key, &frames)

	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.NoError(t, relaySSELines(contentEvent("t2"), sink)) // t1 leaves; t2 opens a chunk
	hold.advance(10 * time.Second)
	require.NoError(t, relaySSELines(contentEvent("t3"), sink))
	require.NoError(t, relaySSELines(contentEvent("t4"), sink)) // t2,t3 leave on Join; t4 opens
	before := len(contentChunks(t, frames))

	hold.advance(5 * time.Second) // the t2 chunk's 15s are up, t4's are not
	hold.fire()
	require.Len(t, contentChunks(t, frames), before, "a stale firing must not flush the younger chunk")

	hold.advance(10 * time.Second)
	hold.fire()
	chunks := contentChunks(t, frames)
	require.Len(t, chunks, before+1)
	require.Contains(t, chunks[before].text, contentMarker("t4"))
	require.Equal(t, 1, hold.arms)

	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
}

// Test flow: the first content token waits for a second token, and also for
// the Join max-hold. With no second token it leaves on its own at 15s, and
// [DONE] signs it.
func TestChatFrameSink_FirstTokenFlushesAtMaxHold(t *testing.T) {
	hold := hookChunkHold(t)
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, key, &frames)

	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.Empty(t, contentChunks(t, frames), "the first token waits for a second token or the max-hold")
	require.NotNil(t, hold.fire)

	hold.advance(chatFrameChunkMaxHold)
	hold.fire()
	chunks := contentChunks(t, frames)
	require.Len(t, chunks, 1)
	require.Contains(t, chunks[0].text, contentMarker("t1"))
	require.NotContains(t, chunks[0].text, "[DONE]")

	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	chunks = contentChunks(t, frames)
	require.NotEmpty(t, chunks[len(chunks)-1].frame.sig)
	require.Equal(t, uint64(1), chunks[len(chunks)-1].frame.tokens)
	full := inflateSent(t, sentOnly(frames))
	require.Contains(t, full, contentMarker("t1"))
	require.Contains(t, full, "data: [DONE]")
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
}

// Test flow: [DONE] on a chunk that is still inside its 15s leaves immediately
// and is signed. The timer firing afterwards adds no frame.
func TestChatFrameSink_DoneFlushesBeforeMaxHold(t *testing.T) {
	hold := hookChunkHold(t)
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, key, &frames)

	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.NoError(t, relaySSELines(contentEvent("t2"), sink))
	require.NotNil(t, hold.fire)
	before := len(contentChunks(t, frames))

	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	chunks := contentChunks(t, frames)
	require.Len(t, chunks, before+1)
	require.Contains(t, chunks[before].text, contentMarker("t2"))
	require.Contains(t, chunks[before].text, "data: [DONE]")
	require.NotEmpty(t, chunks[before].frame.sig)
	require.NotEqual(t, "data: [DONE]\n\n", chunks[before].text)

	hold.advance(chatFrameChunkMaxHold)
	hold.fire()
	require.Len(t, contentChunks(t, frames), before+1, "a firing after [DONE] adds no frame")

	require.NoError(t, sink.Close())
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
}

// Test flow: a slow host sends one token per max-hold, five times. Each
// partial chunk leaves at 15s. SignEvery is 61, so one tail signature covers
// every token.
func TestChatFrameSink_RepeatedMaxHoldFlushesStillVerify(t *testing.T) {
	hold := hookChunkHold(t)
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, key, &frames)

	const rounds = 5
	for i := 1; i <= rounds; i++ {
		require.NoError(t, relaySSELines(contentEvent(fmt.Sprintf("t%d", i)), sink))
		hold.advance(chatFrameChunkMaxHold)
		hold.fire()
		chunks := contentChunks(t, frames)
		require.Len(t, chunks, i)
		require.Contains(t, chunks[i-1].text, contentMarker(fmt.Sprintf("t%d", i)))
		require.Empty(t, chunks[i-1].frame.sig, "SignEvery 61 does not sign a five-token prefix")
	}

	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	chunks := contentChunks(t, frames)
	require.NotEmpty(t, chunks[len(chunks)-1].frame.sig)
	require.Equal(t, uint64(rounds), chunks[len(chunks)-1].frame.tokens)
	require.Equal(t, 1, signedCount(sentOnly(frames)))

	full := inflateSent(t, sentOnly(frames))
	prev := 0
	for i := 1; i <= rounds; i++ {
		at := strings.Index(full, contentMarker(fmt.Sprintf("t%d", i)))
		require.GreaterOrEqual(t, at, prev, "token t%d", i)
		prev = at
	}
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(1), check.Signed)
}

// Test flow: SignEvery is reached inside an open Join chunk. That chunk
// leaves signed immediately, rather than sitting for the rest of the 15s.
// Values below the cadence floor are raised, so the window is 11 tokens.
func TestChatFrameSink_MaxHoldSignsWhenSignEveryIsDue(t *testing.T) {
	window := int(types.MinChatFrameSignEvery)
	require.Equal(t, window, chatFrameSignEvery(&host.ChatFrameSchedule{SignEvery: 2}))
	hold := hookChunkHold(t)
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 64, SignEvery: types.MinChatFrameSignEvery}, key, &frames)

	for i := 1; i <= window; i++ {
		require.NoError(t, relaySSELines(contentEvent(fmt.Sprintf("t%d", i)), sink))
	}
	chunks := contentChunks(t, frames)
	require.GreaterOrEqual(t, len(chunks), 2, "the first token leaves, then SignEvery flushes the open chunk")
	signed := chunks[len(chunks)-1]
	require.NotEmpty(t, signed.frame.sig)
	require.Equal(t, uint64(window), signed.frame.tokens)
	require.Contains(t, signed.text, contentMarker(fmt.Sprintf("t%d", window)))
	require.NotContains(t, signed.text, "[DONE]")

	before := len(chunks)
	hold.advance(chatFrameChunkMaxHold)
	if hold.fire != nil {
		hold.fire()
	}
	require.Len(t, contentChunks(t, frames), before, "the max-hold does not add a frame after SignEvery already flushed")

	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.GreaterOrEqual(t, check.Signed, uint64(1))
}

// Test flow: a keepalive written into an open content chunk is not a content
// token and does not start a new 15s. The chunk leaves on the original deadline.
func TestChatFrameSink_KeepaliveDoesNotMoveMaxHold(t *testing.T) {
	hold := hookChunkHold(t)
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, key, &frames)

	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.NoError(t, relaySSELines(contentEvent("t2"), sink))
	before := len(contentChunks(t, frames))
	require.NotNil(t, hold.fire)

	require.NoError(t, relaySSELines(": keep-alive\n\n", sink))
	require.Len(t, contentChunks(t, frames), before, "a keepalive does not flush the open chunk")

	hold.advance(chatFrameChunkMaxHold)
	hold.fire()
	chunks := contentChunks(t, frames)
	require.Len(t, chunks, before+1, "the chunk leaves on the deadline armed by the content token")
	require.Contains(t, chunks[before].text, contentMarker("t2"))

	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	chunks = contentChunks(t, frames)
	require.Equal(t, uint64(2), chunks[len(chunks)-1].frame.tokens, "the keepalive is not a content token")
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
}

// Test flow: the open chunk's bytes have already left as a spill, so pending
// is 0 when the max-hold fires. That fire still counts the chunk. The next
// tokens join under Join instead of starting the first-token lookahead again.
func TestChatFrameSink_MaxHoldAfterSpillDoesNotRestartTheFirstChunk(t *testing.T) {
	hold := hookChunkHold(t)
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 64, SignEvery: 61}, key, &frames)

	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.Equal(t, 1, sink.openTokens)
	require.Greater(t, sink.pending, 0)
	require.NoError(t, sink.flushGzip(false))
	require.Zero(t, sink.pending)
	require.Equal(t, 1, sink.openTokens)
	require.Zero(t, sink.chunksSent)

	hold.advance(chatFrameChunkMaxHold)
	hold.fire()
	require.Equal(t, 1, sink.chunksSent, "a hold fire with nothing pending still counts the chunk")
	require.Zero(t, sink.openTokens)

	before := len(contentChunks(t, frames))
	require.NoError(t, relaySSELines(contentEvent("t2"), sink))
	require.NoError(t, relaySSELines(contentEvent("t3"), sink))
	require.Len(t, contentChunks(t, frames), before, "t2 and t3 stay in the Join chunk")
	// A restarted lookahead would have sent t2 when t3 arrived.
	require.NotContains(t, inflateSent(t, sentOnly(frames)), contentMarker("t2"))

	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	full := inflateSent(t, sentOnly(frames))
	require.Contains(t, full, contentMarker("t1"))
	require.Contains(t, full, contentMarker("t2"))
	require.Contains(t, full, contentMarker("t3"))
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
}

// Test flow:
//  1. Write the first content token, then the second.
//  2. Assert the first token stays unsent until the second arrives, and the first chunk holds only the first token.
func TestChatFrameSink_FirstTokenWaitsForTheSecond(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, key, &frames)
	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.Empty(t, frames, "the first content token stays unsent")
	require.NoError(t, relaySSELines(contentEvent("t2"), sink))
	chunks := contentChunks(t, frames)
	require.Len(t, chunks, 1)
	require.Contains(t, chunks[0].text, contentMarker("t1"))
	require.NotContains(t, chunks[0].text, contentMarker("t2"))
	require.NoError(t, sink.Close())
}

// Test flow:
//  1. Drive six content tokens and [DONE] with Join 5.
//  2. Assert [DONE] shares the open chunk with the later tokens and that chunk is signed.
func TestChatFrameSink_DoneJoinsTheOpenMessage(t *testing.T) {
	_, frames := driveTokens(t, &host.ChatFrameSchedule{Join: 5, SignEvery: 13}, 6, true)
	chunks := contentChunks(t, frames)
	require.Len(t, chunks, 2)
	var doneFrames int
	for _, c := range chunks {
		if !strings.Contains(c.text, "[DONE]") {
			continue
		}
		doneFrames++
		require.Contains(t, c.text, contentMarker("t2"))
		require.Contains(t, c.text, contentMarker("t6"))
		require.NotEqual(t, "data: [DONE]\n\n", c.text, "no frame is only [DONE]")
		require.NotEmpty(t, c.frame.sig)
	}
	require.Equal(t, 1, doneFrames)
}

// Test flow:
//  1. Close a signed stream that never wrote a content token.
//  2. Assert no content chunk left and nothing was signed.
func TestChatFrameSink_DoneWithoutContentSendsNothing(t *testing.T) {
	_, frames := driveTokens(t, &host.ChatFrameSchedule{Join: 5, SignEvery: 13}, 0, true)
	require.Empty(t, contentChunks(t, frames))
	require.Zero(t, signedCount(sentOnly(frames)))
}

// The executor writes a role line, an error, and [DONE] as separate flushes.
// The error flush seals its chunk, so [DONE] arrives against an empty buffer.
// It is forwarded only because that event is in the stream.
// Test flow:
//  1. Forward a role line, an error, and [DONE], once as one write and once as separate flushes.
//  2. Assert [DONE] still leaves after the error chunk, and the served hash matches the processor.
func TestChatFrameSink_DoneAfterAFlushedErrorIsForwarded(t *testing.T) {
	for _, separate := range []bool{true, false} {
		name := "one write"
		if separate {
			name = "separate flushes"
		}
		t.Run(name, func(t *testing.T) {
			processor, lines := errorMissForwardedLines(t, true)
			key, frames := driveForwardedLines(t, lines, separate)
			assertErrorThenDone(t, key, frames)
			assertServedHash(t, processor, frames)
		})
	}
}

// An interrupted refusal ends on the error. Close must not add [DONE].
// Test flow:
//  1. Forward a role line and an error, then stop without [DONE], once as one write and once as separate flushes.
//  2. Assert the error text is on the wire, [DONE] is absent, and the served hash matches.
func TestChatFrameSink_InterruptedErrorDoesNotInventDone(t *testing.T) {
	for _, separate := range []bool{true, false} {
		name := "one write"
		if separate {
			name = "separate flushes"
		}
		t.Run(name, func(t *testing.T) {
			processor, lines := errorMissForwardedLines(t, false)
			_, frames := driveForwardedLines(t, lines, separate)
			text := inflateSent(t, sentOnly(frames))
			require.Contains(t, text, "engine core refused after the role chunk")
			require.NotContains(t, text, "[DONE]")
			assertServedHash(t, processor, frames)
		})
	}
}

// Test flow:
//  1. Send a pre-content error after the receipt, and a flat error object, each as one write and as separate flushes.
//  2. Assert the error chunk is signed, a following [DONE] is forwarded, and the verifier accepts the stream.
func TestChatFrameSink_PreContentErrorIsSignedAndFlatErrorIsTerminal(t *testing.T) {
	schedule := &host.ChatFrameSchedule{Join: 5, SignEvery: 13}

	t.Run("pre-content error after receipt", func(t *testing.T) {
		for _, separate := range []bool{true, false} {
			name := "single write"
			if separate {
				name = "separate flushes"
			}
			t.Run(name, func(t *testing.T) {
				processor := completionapi.NewExecutorResponseProcessor("devshard-escrow-1-1", false)
				processor.SetLogprobsOptimization(nil, true)
				errLine, err := processor.ProcessStreamedResponse(`data: {"error":{"code":400,"message":"context length exceeded","type":"invalid_request_error"}}`)
				require.NoError(t, err)
				doneLine, err := processor.ProcessStreamedResponse("data: [DONE]")
				require.NoError(t, err)

				key := testutil.MustGenerateKey(t)
				var frames []scheduleFrame
				sink := newScheduleSink(schedule, key, &frames)
				require.NoError(t, relaySSELines("data: {\"devshard_receipt\":{}}\n\n", sink))
				require.NoError(t, sink.FlushNow())
				if separate {
					require.NoError(t, relaySSELines(errLine+"\n\n", sink))
					require.NoError(t, relaySSELines(doneLine+"\n\n", sink))
				} else {
					_, err := sink.Write([]byte(errLine + "\n\n" + doneLine + "\n\n"))
					require.NoError(t, err)
					require.NoError(t, sink.FlushErr())
				}
				require.NoError(t, sink.Close())

				inflated := inflateSent(t, sentOnly(frames))
				require.Contains(t, inflated, "context length exceeded")
				require.Contains(t, inflated, "data: [DONE]")

				chunks := contentChunks(t, frames)
				var errChunk *textChunk
				for i := range chunks {
					if strings.Contains(chunks[i].text, "context length exceeded") {
						errChunk = &chunks[i]
						break
					}
				}
				require.NotNil(t, errChunk, "error chunk must be emitted")
				require.NotEmpty(t, errChunk.frame.sig, "error chunk must be signed")
				require.Zero(t, errChunk.frame.tokens, "error chunk token_count must be 0")
				requireContentHash(t, key, 0, frames, errChunk.end, errChunk.frame.sig)

				v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
				gz, err := gzip.NewReader(&frameFeed{frames: sentOnly(frames), verifier: v})
				require.NoError(t, err)
				cr := &countingReader{r: gz, frames: v}
				var forwarded bytes.Buffer
				res, err := (&HTTPClient{}).parseSSEResponse(context.Background(), 1, cr, &forwarded, nil)
				require.NoError(t, err)
				require.NoError(t, gz.Close())
				v.Close()

				check := v.Check()
				require.Empty(t, check.Invalid)
				require.GreaterOrEqual(t, check.Signed, uint64(2))
				require.False(t, check.DoneWithoutFinish)
				require.False(t, check.TokenCountMismatch)
				require.Zero(t, check.ContentTokens)

				served, err := processor.GetServedHash()
				require.NoError(t, err)
				require.Contains(t, res.ReceivedResponseHashes, served)

				hasher := completionapi.NewReceivedResponseHasher()
				for _, line := range strings.Split(forwarded.String(), "\n") {
					hasher.Add(line)
				}
				require.Contains(t, hasher.Sums(), served)
			})
		}
	})

	t.Run("flat vLLM error is terminal", func(t *testing.T) {
		flatErr := `data: {"object":"error","message":"boom","type":"BadRequestError","code":400}` + "\n\n"
		sc := scanSSE([]byte(flatErr))
		require.Equal(t, sseTerminal, sc.kind)
		require.True(t, sc.failed)
		require.False(t, sc.done)
		require.True(t, sseEventTerminal([]byte(flatErr)))
		require.True(t, sseEventCarriesOutput([]byte(flatErr)))

		for _, separate := range []bool{true, false} {
			name := "single write"
			if separate {
				name = "separate flushes"
			}
			t.Run(name, func(t *testing.T) {
				key := testutil.MustGenerateKey(t)
				var frames []scheduleFrame
				sink := newScheduleSink(schedule, key, &frames)
				if separate {
					require.NoError(t, relaySSELines(flatErr, sink))
					// Error must be flushed and signed immediately, before [DONE] arrives.
					chunks := contentChunks(t, frames)
					require.Len(t, chunks, 1)
					require.Contains(t, chunks[0].text, "boom")
					require.NotEmpty(t, chunks[0].frame.sig)
					require.Zero(t, chunks[0].frame.tokens)
					require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
				} else {
					_, err := sink.Write([]byte(flatErr + "data: [DONE]\n\n"))
					require.NoError(t, err)
					require.NoError(t, sink.FlushErr())
				}
				require.NoError(t, sink.Close())

				inflated := inflateSent(t, sentOnly(frames))
				require.Contains(t, inflated, `"object":"error"`)
				require.Contains(t, inflated, "boom")
				require.Contains(t, inflated, "data: [DONE]")

				chunks := contentChunks(t, frames)
				require.GreaterOrEqual(t, len(chunks), 2)
				require.Contains(t, chunks[0].text, "boom")
				require.NotEmpty(t, chunks[0].frame.sig)
				require.Zero(t, chunks[0].frame.tokens)
				require.Equal(t, "data: [DONE]\n\n", chunks[1].text)
				require.NotEmpty(t, chunks[1].frame.sig)
				require.Zero(t, chunks[1].frame.tokens)

				_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
				require.Empty(t, check.Invalid)
				require.GreaterOrEqual(t, check.Signed, uint64(2))
				require.False(t, check.DoneWithoutFinish)
				require.False(t, check.TokenCountMismatch)
				require.Zero(t, check.ContentTokens)
			})
		}
	})
}

// One flush may carry the answer and [DONE] together. Each finished event is
// scheduled on its own, so [DONE] joins the answer instead of discarding it.
// Test flow:
//  1. Write a non-streaming body and a streaming body that each end in [DONE] in one flush.
//  2. Assert the answer and [DONE] share one signed chunk and the token count matches the content.
func TestChatFrameSink_OneFlushWithDoneKeepsTheAnswer(t *testing.T) {
	t.Run("non-streaming body", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, key, &frames)
		body := "data: {\"choices\":[{\"message\":{\"content\":\"Hi\"}}]}\n\ndata: [DONE]\n\n"
		_, err := sink.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())

		chunks := contentChunks(t, frames)
		require.Len(t, chunks, 1)
		require.Contains(t, chunks[0].text, contentMarker("Hi"))
		require.Contains(t, chunks[0].text, "data: [DONE]")
		require.NotEqual(t, "data: [DONE]\n\n", chunks[0].text)
		require.NotEmpty(t, chunks[0].frame.sig)
		require.Equal(t, uint64(1), chunks[0].frame.tokens)
		requireContentHash(t, key, 1, frames, chunks[0].end, chunks[0].frame.sig)

		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(1), check.Signed)
		require.Equal(t, []uint64{1}, check.TokenCounts)
		require.False(t, check.TokenCountMismatch)
	})

	t.Run("replay matches per-event flushes", func(t *testing.T) {
		schedule := &host.ChatFrameSchedule{Join: 5, SignEvery: 13}
		_, perEvent := driveTokens(t, schedule, 6, true)
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		var body strings.Builder
		for i := 1; i <= 6; i++ {
			body.WriteString(contentEvent(fmt.Sprintf("t%d", i)))
		}
		body.WriteString("data: [DONE]\n\n")
		_, err := sink.Write([]byte(body.String()))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())

		want := contentChunks(t, perEvent)
		got := contentChunks(t, frames)
		require.Len(t, got, len(want))
		for i := range want {
			require.Equal(t, want[i].text, got[i].text, "chunk %d", i)
			require.Equal(t, len(want[i].frame.sig) > 0, len(got[i].frame.sig) > 0, "chunk %d signed", i)
			require.Equal(t, want[i].frame.tokens, got[i].frame.tokens, "chunk %d token_count", i)
		}
		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(6), check.ContentTokens)
	})

	t.Run("done alone", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, key, &frames)
		_, err := sink.Write([]byte("data: [DONE]\n\n"))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())
		require.Empty(t, frames)
	})
}

// Test flow:
//  1. Write a finished content event larger than 16 KiB, then the next token, then a spill of an unfinished large event.
//  2. Assert the finished event waits for the next token, and a spill does not drop the later schedule.
func TestChatFrameSink_LargeEventIsScheduled(t *testing.T) {
	const padN = 20 << 10
	schedule := &host.ChatFrameSchedule{Join: 5, SignEvery: 1}

	t.Run("finished event waits for the next token", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		pad := strings.Repeat("q", padN)
		_, err := sink.Write([]byte(contentEvent(pad)))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.Empty(t, frames, "a finished event larger than 16 KiB waits for the next token")

		require.NoError(t, relaySSELines(contentEvent("next"), sink))
		chunks := contentChunks(t, frames)
		// SignEvery below 11 leaves the first chunk unsigned. The tail signs both tokens.
		require.Len(t, chunks, 1)
		require.Contains(t, chunks[0].text, pad)
		require.NotContains(t, chunks[0].text, contentMarker("next"))
		require.Empty(t, chunks[0].frame.sig)

		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())
		chunks = contentChunks(t, frames)
		require.Len(t, chunks, 2)
		require.Contains(t, chunks[1].text, contentMarker("next"))
		require.NotEmpty(t, chunks[1].frame.sig)
		require.Equal(t, uint64(2), chunks[1].frame.tokens)
		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, []uint64{2}, check.TokenCounts)
		require.Equal(t, uint64(2), check.ContentTokens)
		require.Equal(t, 1, strings.Count(inflateSent(t, sentOnly(frames)), pad))
	})

	t.Run("non-streaming body", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		pad := strings.Repeat("y", padN)
		body := fmt.Sprintf("data: {\"choices\":[{\"message\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", pad)
		require.Greater(t, len(body), chatGzipCoalesceMax)
		_, err := sink.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())

		chunks := contentChunks(t, frames)
		require.Len(t, chunks, 1)
		require.Contains(t, chunks[0].text, pad)
		require.Contains(t, chunks[0].text, "data: [DONE]")
		require.NotEmpty(t, chunks[0].frame.sig)
		require.Equal(t, uint64(1), chunks[0].frame.tokens)
		require.Equal(t, 1, signedCount(sentOnly(frames)))

		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, []uint64{1}, check.TokenCounts)
		require.Equal(t, uint64(1), check.ContentTokens)
	})

	t.Run("unfinished tail still leaves", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		pad := strings.Repeat("z", padN)
		head := `data: {"choices":[{"delta":{"content":"` + pad
		require.NotContains(t, head, "\n\n")
		require.GreaterOrEqual(t, len(head), chatGzipCoalesceMax)
		_, err := sink.Write([]byte(head))
		require.NoError(t, err)
		require.Len(t, frames, 1, "a line with no blank line still leaves at 16 KiB")
		require.Empty(t, frames[0].sig)
		require.Zero(t, frames[0].tokens)

		_, err = sink.Write([]byte("\"}}]}\n\n"))
		require.NoError(t, err)
		require.Len(t, frames, 1, "the token is held until the chunk closes")

		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())
		require.Equal(t, 1, signedCount(sentOnly(frames)))
		var signed scheduleFrame
		for _, f := range frames {
			if len(f.sig) > 0 {
				signed = f
			}
		}
		require.Equal(t, uint64(1), signed.tokens)
		require.Equal(t, 1, strings.Count(inflateSent(t, sentOnly(frames)), pad))

		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, []uint64{1}, check.TokenCounts)
		require.Equal(t, uint64(1), check.ContentTokens)
	})
}

// Test flow:
//  1. After one short token, write a content line past the scan cap, then its blank line, then a later token and [DONE].
//  2. Assert the oversized line is classified, its body is dropped, and the later count still verifies.
func TestChatFrameSink_LargeLineKeepsTheCount(t *testing.T) {
	pad := strings.Repeat("q", maxChatFrameEventScan)
	schedule := &host.ChatFrameSchedule{Join: 5, SignEvery: 1}
	line := `data: {"choices":[{"delta":{"content":"` + pad + `"}}]}` + "\n"
	require.Greater(t, len(line), maxChatFrameEventScan)

	stream := func(t *testing.T, sink *ChatFrameSink) {
		t.Helper()
		require.NoError(t, relaySSELines(contentEvent("Hi"), sink))
		_, err := sink.Write([]byte(line))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.Less(t, len(sink.event), 8, "the line is classified and its body dropped before the blank line")
		_, err = sink.Write([]byte("\n"))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, relaySSELines(contentEvent("after"), sink))
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())
	}

	t.Run("content line", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		stream(t, sink)

		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(3), check.ContentTokens)
		require.Equal(t, []uint64{3}, check.TokenCounts)
		require.Equal(t, 1, strings.Count(inflateSent(t, sentOnly(frames)), pad))
	})

	t.Run("split across writes", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		require.NoError(t, relaySSELines(contentEvent("Hi"), sink))
		head, tail := line[:len(line)-1], line[len(line)-1:]
		require.Greater(t, len(head), maxChatFrameEventScan)
		require.NotContains(t, head, "\n")
		_, err := sink.Write([]byte(head))
		require.NoError(t, err)
		require.Greater(t, len(sink.event), maxChatFrameEventScan, "a line with no newline is still buffered")
		_, err = sink.Write([]byte(tail))
		require.NoError(t, err)
		require.Less(t, len(sink.event), 8, "the class is kept once the line ends")
		_, err = sink.Write([]byte("\n"))
		require.NoError(t, err)
		require.NoError(t, relaySSELines(contentEvent("after"), sink))
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())

		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(3), check.ContentTokens)
	})

	t.Run("finish line is not a token", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		finish := `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":2,"extra":"` + pad + `"}}` + "\n"
		require.Greater(t, len(finish), maxChatFrameEventScan)
		require.NoError(t, relaySSELines(contentEvent("Hi"), sink))
		_, err := sink.Write([]byte(finish))
		require.NoError(t, err)
		require.Less(t, len(sink.event), 8)
		_, err = sink.Write([]byte("\n"))
		require.NoError(t, err)
		require.NoError(t, relaySSELines(contentEvent("after"), sink))
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())

		text, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.Equal(t, uint64(2), check.ContentTokens)
		require.Contains(t, text, `"finish_reason":"stop"`)
		require.Contains(t, text, contentMarker("after"))
	})

	t.Run("lied count still mismatches", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		events := []string{contentEvent("Hi"), line + "\n", contentEvent("after"), "data: [DONE]\n\n"}
		var body strings.Builder
		signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
		for _, ev := range events {
			body.WriteString(ev)
			signer.add([]byte(ev))
			signer.endEvent(0) // lie: claim no content tokens
		}
		sig, n, counts, err := signer.sign(0)
		require.NoError(t, err)

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
		v.Frame(sig, n, 0, testChunkTime, counts)
		v.Write([]byte(body.String()))
		noteFinishedEvents(v, []byte(body.String()))
		v.Close()
		check := v.Check()
		require.Empty(t, check.Invalid)
		require.True(t, check.TokenCountMismatch)
		require.Equal(t, uint64(3), check.ContentTokens)
		require.Equal(t, uint64(0), check.TokenCount)
	})
}

// Test flow:
//  1. Write role-only and empty-content events, then [DONE], once through the sink and once through the executor processor.
//  2. Assert those events stay on the wire, the signed token count stays 0, and the stream verifies.
func TestChatFrameSink_EmptyContentStaysOnTheWireWithoutCounting(t *testing.T) {
	empty := []string{
		`data: {"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":""}}]}` + "\n\n",
		`data: {"choices":[{"message":{"role":"assistant","content":""}}]}` + "\n\n",
		"data: [DONE]\n\n",
	}
	schedule := &host.ChatFrameSchedule{Join: 5, SignEvery: 13}

	assertEmptyStream := func(t *testing.T, frames []scheduleFrame, key *signing.Secp256k1Signer) {
		t.Helper()
		text := inflateSent(t, sentOnly(frames))
		require.Contains(t, text, `"role":"assistant"`)
		require.Contains(t, text, `"content":""`)
		require.Contains(t, text, "data: [DONE]")
		chunks := contentChunks(t, frames)
		require.NotEmpty(t, chunks)
		require.Equal(t, uint64(0), chunks[len(chunks)-1].frame.tokens)
		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(0), check.ContentTokens)
	}

	t.Run("each event flushed", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		for _, ev := range empty {
			require.NoError(t, relaySSELines(ev, sink))
		}
		require.NoError(t, sink.Close())
		assertEmptyStream(t, frames, key)
	})

	t.Run("one flush", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		_, err := sink.Write([]byte(strings.Join(empty, "")))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())
		assertEmptyStream(t, frames, key)
	})
}

// Test flow:
//  1. Write two content tokens and a finish_reason event, then [DONE], and also a finish_reason with no content.
//  2. Assert finish_reason waits for [DONE] on the open chunk, and a finish with no content sends nothing.
func TestChatFrameSink_FinishReasonJoinsDone(t *testing.T) {
	finish := `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":2}}` + "\n\n"
	schedule := &host.ChatFrameSchedule{Join: 5, SignEvery: 13}

	t.Run("joins the open chunk", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		require.NoError(t, relaySSELines(contentEvent("t1"), sink))
		require.NoError(t, relaySSELines(contentEvent("t2"), sink))
		require.NoError(t, relaySSELines(finish, sink))
		require.Len(t, contentChunks(t, frames), 1)
		require.NotContains(t, inflateSent(t, sentOnly(frames)), "finish_reason")

		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())

		chunks := contentChunks(t, frames)
		require.Len(t, chunks, 2)
		require.Contains(t, chunks[0].text, contentMarker("t1"))
		require.Empty(t, chunks[0].frame.sig)
		require.Contains(t, chunks[1].text, contentMarker("t2"))
		require.Contains(t, chunks[1].text, `"finish_reason":"stop"`)
		require.Contains(t, chunks[1].text, `"completion_tokens":2`)
		require.Contains(t, chunks[1].text, "data: [DONE]")
		require.NotEmpty(t, chunks[1].frame.sig)
		require.Equal(t, uint64(2), chunks[1].frame.tokens)

		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.Equal(t, uint64(2), check.ContentTokens)
	})

	t.Run("one flush", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		body := contentEvent("t1") + contentEvent("t2") + finish + "data: [DONE]\n\n"
		_, err := sink.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())

		chunks := contentChunks(t, frames)
		require.Len(t, chunks, 2)
		require.Contains(t, chunks[1].text, contentMarker("t2"))
		require.Contains(t, chunks[1].text, `"finish_reason":"stop"`)
		require.Contains(t, chunks[1].text, "data: [DONE]")
		require.Equal(t, uint64(2), chunks[1].frame.tokens)
	})

	t.Run("required without content", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		require.NoError(t, relaySSELines(finish, sink))
		require.Empty(t, frames)
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())

		chunks := contentChunks(t, frames)
		require.Len(t, chunks, 1)
		require.Contains(t, chunks[0].text, `"finish_reason":"stop"`)
		require.Contains(t, chunks[0].text, "data: [DONE]")
		require.NotEmpty(t, chunks[0].frame.sig)
		require.Equal(t, uint64(0), chunks[0].frame.tokens)
		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.Equal(t, uint64(0), check.ContentTokens)
	})

	t.Run("content token keeps its own finish reason", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		event := `data: {"choices":[{"delta":{"content":"Hi"},"finish_reason":"stop"}]}` + "\n\n"
		require.NoError(t, relaySSELines(event, sink))
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())

		chunks := contentChunks(t, frames)
		require.Len(t, chunks, 1)
		require.Contains(t, chunks[0].text, contentMarker("Hi"))
		require.Contains(t, chunks[0].text, `"finish_reason":"stop"`)
		require.Contains(t, chunks[0].text, "data: [DONE]")
		require.Equal(t, uint64(1), chunks[0].frame.tokens)
	})
}

// Test flow:
//  1. Forward content, finish_reason, an empty delta, and [DONE], once as one write and once as separate flushes.
//  2. Assert arrival order is kept and the served hash matches the processor.
func TestChatFrameSink_FinishReasonPreservesOrderAndServedHash(t *testing.T) {
	t.Run("preserves arrival order and served hash across empty delta after finish_reason", func(t *testing.T) {
		for _, separate := range []bool{true, false} {
			name := "single write"
			if separate {
				name = "separate flushes"
			}
			t.Run(name, func(t *testing.T) {
				processor := completionapi.NewExecutorResponseProcessor("devshard-escrow-1-1", false)
				processor.SetLogprobsOptimization(nil, true)
				raw := []string{
					`data: {"id":"seed","object":"chat.completion.chunk","created":1,"model":"stub-model","choices":[{"index":0,"delta":{"content":"Hi"},"logprobs":null}]}`,
					`data: {"id":"seed","object":"chat.completion.chunk","created":1,"model":"stub-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
					`data: {"id":"seed","object":"chat.completion.chunk","created":1,"model":"stub-model","choices":[{"index":0,"delta":{},"logprobs":null}]}`,
					"data: [DONE]",
				}
				lines := make([]string, 0, len(raw))
				for _, line := range raw {
					forwarded, err := processor.ProcessStreamedResponse(line)
					require.NoError(t, err)
					lines = append(lines, forwarded)
				}

				key, frames := driveForwardedLines(t, lines, separate)

				v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
				gz, err := gzip.NewReader(&frameFeed{frames: sentOnly(frames), verifier: v})
				require.NoError(t, err)
				cr := &countingReader{r: gz, frames: v}
				var forwarded bytes.Buffer
				res, err := (&HTTPClient{}).parseSSEResponse(context.Background(), 1, cr, &forwarded, nil)
				require.NoError(t, err)
				require.NoError(t, gz.Close())
				v.Close()

				check := v.Check()
				require.Empty(t, check.Invalid)
				require.Equal(t, uint64(1), check.TokenCount)
				require.Equal(t, uint64(1), check.ContentTokens)
				require.False(t, check.TokenCountMismatch)
				require.False(t, check.DoneWithoutFinish)

				served, err := processor.GetServedHash()
				require.NoError(t, err)
				require.Contains(t, res.ReceivedResponseHashes, served)

				hasher := completionapi.NewReceivedResponseHasher()
				for _, line := range strings.Split(forwarded.String(), "\n") {
					hasher.Add(line)
				}
				require.Contains(t, hasher.Sums(), served)
			})
		}
	})

	t.Run("finish_reason precedes devshard_meta when stream closes without done", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, key, &frames)
		finish := `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":1}}` + "\n\n"
		require.NoError(t, relaySSELines(contentEvent("Hi"), sink))
		require.NoError(t, relaySSELines(finish, sink))
		require.NoError(t, writeSSEEvent(sink, map[string]DevshardMetaEvent{"devshard_meta": {}}))
		require.NoError(t, sink.Close())

		inflated := inflateSent(t, sentOnly(frames))
		finishIdx := strings.Index(inflated, "finish_reason")
		metaIdx := strings.Index(inflated, "devshard_meta")
		require.NotEqual(t, -1, finishIdx)
		require.NotEqual(t, -1, metaIdx)
		require.Less(t, finishIdx, metaIdx, "finish_reason must appear before devshard_meta")

		got, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Equal(t, inflated, got)
		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(1), check.Signed)
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
	})
}

// Test flow:
//  1. Verify streams that end in [DONE] with a finish_reason, without one, and with an error object instead.
//  2. Assert only [DONE] with no finish_reason and no error sets DoneWithoutFinish.
func TestChatFrameVerifier_DoneWithoutFinishReason(t *testing.T) {
	schedule := &host.ChatFrameSchedule{Join: 5, SignEvery: 13}
	finish := `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":2}}` + "\n\n"

	check := func(t *testing.T, body string) (string, host.ChatFrameCheck) {
		t.Helper()
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(schedule, key, &frames)
		_, err := sink.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())
		if len(frames) == 0 {
			return "", host.ChatFrameCheck{}
		}
		return verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	}

	t.Run("content then done", func(t *testing.T) {
		text, got := check(t, contentEvent("Hi")+"data: [DONE]\n\n")
		require.NotContains(t, text, `"finish_reason":"stop"`)
		require.Contains(t, text, "data: [DONE]")
		require.True(t, got.DoneWithoutFinish)
		require.Empty(t, got.Invalid)
	})

	t.Run("finish reason null", func(t *testing.T) {
		body := `data: {"choices":[{"delta":{"content":"Hi"},"finish_reason":null}]}` + "\n\n" + "data: [DONE]\n\n"
		_, got := check(t, body)
		require.True(t, got.DoneWithoutFinish)
	})

	t.Run("finish event joins done", func(t *testing.T) {
		text, got := check(t, contentEvent("Hi")+finish+"data: [DONE]\n\n")
		require.Contains(t, text, `"finish_reason":"stop"`)
		require.Contains(t, text, "data: [DONE]")
		require.False(t, got.DoneWithoutFinish)
		require.Equal(t, uint64(1), got.ContentTokens)
	})

	t.Run("reason rides on the content token", func(t *testing.T) {
		body := `data: {"choices":[{"delta":{"content":"Hi"},"finish_reason":"length"}]}` + "\n\n" + "data: [DONE]\n\n"
		text, got := check(t, body)
		require.Contains(t, text, `"finish_reason":"length"`)
		require.False(t, got.DoneWithoutFinish)
		require.Equal(t, uint64(1), got.ContentTokens)
	})

	t.Run("error is its own close", func(t *testing.T) {
		body := contentEvent("Hi") + `data: {"error":{"message":"boom"}}` + "\n\n" + "data: [DONE]\n\n"
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(string) bool { return true })
		v.Write([]byte(body))
		noteFinishedEvents(v, []byte(body))
		v.Close()
		require.False(t, v.Check().DoneWithoutFinish)
	})

	t.Run("no done", func(t *testing.T) {
		_, got := check(t, contentEvent("Hi")+contentEvent("there"))
		require.False(t, got.DoneWithoutFinish)
	})
}

// Test flow:
//  1. Drive five content tokens, then the same tokens with role-only and empty-content events between them.
//  2. Assert the empty events stay on the wire and the chunk cuts and signatures match the plain stream.
func TestChatFrameSink_EmptyEventsDoNotAdvanceJoinOrSign(t *testing.T) {
	schedule := &host.ChatFrameSchedule{Join: 2, SignEvery: 3}
	_, plain := driveTokens(t, schedule, 5, true)
	noisyKey := testutil.MustGenerateKey(t)
	var noisy []scheduleFrame
	sink := newScheduleSink(schedule, noisyKey, &noisy)
	noise := []string{
		"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"\"}}]}\n\n",
	}
	for _, ev := range noise {
		require.NoError(t, relaySSELines(ev, sink))
	}
	for i := 1; i <= 5; i++ {
		for _, ev := range noise {
			require.NoError(t, relaySSELines(ev, sink))
		}
		require.NoError(t, relaySSELines(contentEvent(fmt.Sprintf("t%d", i)), sink))
		for _, ev := range noise {
			require.NoError(t, relaySSELines(ev, sink))
		}
	}
	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())

	plainChunks := contentChunks(t, plain)
	noisyChunks := contentChunks(t, noisy)
	require.Len(t, noisyChunks, len(plainChunks))
	noisyText := inflateSent(t, sentOnly(noisy))
	require.Contains(t, noisyText, `"role":"assistant"`)
	require.Contains(t, noisyText, `"content":""`)
	for i := 1; i <= 5; i++ {
		require.Contains(t, noisyText, contentMarker(fmt.Sprintf("t%d", i)))
	}
	for i := range plainChunks {
		require.Equal(t, len(plainChunks[i].frame.sig) > 0, len(noisyChunks[i].frame.sig) > 0, "chunk %d", i)
		require.Equal(t, plainChunks[i].frame.tokens, noisyChunks[i].frame.tokens, "chunk %d", i)
	}
	require.Equal(t, uint64(5), noisyChunks[len(noisyChunks)-1].frame.tokens)
	_, check := verifyFrames(t, sentOnly(noisy), func(addr string) bool { return addr == noisyKey.Address() })
	require.Empty(t, check.Invalid)
	require.False(t, check.TokenCountMismatch)
	require.Equal(t, uint64(5), check.ContentTokens)
}

// Test flow:
//  1. Write two content tokens and an error event, then close.
//  2. Assert the error joins the open chunk, that chunk is signed, and no frame follows.
func TestChatFrameSink_ErrorSignsTheOpenMessage(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, key, &frames)
	require.NoError(t, relaySSELines(contentEvent("t1"), sink))
	require.NoError(t, relaySSELines(contentEvent("t2"), sink))
	require.NoError(t, relaySSELines("data: {\"error\":{\"message\":\"boom\"}}\n\n", sink))
	require.NoError(t, sink.Close())

	chunks := contentChunks(t, frames)
	require.Len(t, chunks, 2, "no frame follows the error")
	require.Empty(t, chunks[0].frame.sig)
	require.Contains(t, chunks[0].text, contentMarker("t1"))
	require.NotEmpty(t, chunks[1].frame.sig)
	require.Contains(t, chunks[1].text, contentMarker("t2"))
	require.Contains(t, chunks[1].text, "boom")
	require.Equal(t, uint64(2), chunks[1].frame.tokens)
	prefix := inflateSent(t, sentOnly(frames)[:chunks[1].end+1])
	require.Contains(t, prefix, contentMarker("t1"))
	require.Contains(t, prefix, contentMarker("t2"))
	require.Contains(t, prefix, "boom")
	requireContentHash(t, key, chunks[1].frame.tokens, frames, chunks[1].end, chunks[1].frame.sig)

	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(1), check.Signed)
}

// Test flow:
//  1. Write three events on a sink that has no signer.
//  2. Assert one unsigned frame leaves per event.
func TestChatFrameSink_UnsignedUntilSignFrames(t *testing.T) {
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	for i := 1; i <= 3; i++ {
		require.NoError(t, relaySSELines(vllmTokenEvent(i, "x"), sink))
	}
	require.Len(t, frames, 3, "with no signer the sink keeps one frame per event")
	require.Zero(t, signedCount(frames))
	require.NoError(t, sink.Close())
}

// Test flow:
//  1. Write a receipt, then call SignFrames, then write a content token and close.
//  2. Assert the stream stays unsigned, because a signature must cover the stream from its first byte.
func TestChatFrameSink_SignFramesAfterAWriteIsIgnored(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	require.NoError(t, relaySSELines("data: {\"devshard_receipt\":{}}\n\n", sink))
	sink.SignFrames(nil, NewChatFrameSigner(signer, "escrow-1", 1, testPromptHash))
	require.NoError(t, relaySSELines(vllmTokenEvent(1, "Hi"), sink))
	require.NoError(t, sink.Close())
	require.Zero(t, signedCount(frames), "a signature must cover the stream from its first byte")
}

// Test flow:
//  1. Sign a one-token stream with Join 1, then close.
//  2. Assert the tail signs the token and [DONE] once, and the empty trailer is not signed again.
func TestChatFrameSink_CloseDoesNotSignTheSamePrefixTwice(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	sink.SignFrames(&host.ChatFrameSchedule{Join: 1}, NewChatFrameSigner(signer, "escrow-1", 1, testPromptHash))
	require.NoError(t, relaySSELines(vllmTokenEvent(1, "Hi"), sink))
	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	require.Equal(t, 1, signedCount(frames), "the tail signature covers the token and [DONE]")
	require.Empty(t, frames[len(frames)-1].sig, "the trailer adds no bytes, so it is not signed again")
	var signedAt uint64
	for _, f := range frames {
		if len(f.sig) > 0 {
			require.Zero(t, signedAt, "the prefix is signed once")
			signedAt = f.streamBytes
		}
	}

	_, check := verifyFrames(t, frames, func(addr string) bool { return addr == signer.Address() })
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(1), check.Signed)
}

type countingSigner struct {
	signing.Signer
	signCalls int
}

func (s *countingSigner) Sign(msg []byte) ([]byte, error) {
	s.signCalls++
	return s.Signer.Sign(msg)
}

// Test flow:
//  1. Fail the send on FlushNow, then Close, and also Close twice after a successful stream.
//  2. Assert Close returns the send error without signing again, and a second Close is a no-op.
func TestChatFrameSink_CloseShortCircuitsAfterSendErrAndIsIdempotent(t *testing.T) {
	t.Run("close short-circuits after FlushNow send error", func(t *testing.T) {
		key := &countingSigner{Signer: testutil.MustGenerateKey(t)}
		sendErr := errors.New("peer stream broken")
		sendCalls := 0
		sink := NewSignedChatFrameSink(func(_, _ []byte, _, _ uint64, _ int64, _ []uint64) error {
			sendCalls++
			return sendErr
		})
		sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

		require.NoError(t, relaySSELines("data: {\"devshard_receipt\":{}}\n\n", sink))
		require.ErrorIs(t, sink.FlushNow(), sendErr)
		require.Equal(t, 1, sendCalls)
		signCallsBeforeClose := key.signCalls
		require.Equal(t, 1, signCallsBeforeClose)

		require.ErrorIs(t, sink.Close(), sendErr)
		require.ErrorIs(t, sink.Close(), sendErr)
		require.Equal(t, 1, sendCalls, "Close must not invoke send after sendErr")
		require.Equal(t, signCallsBeforeClose, key.signCalls, "Close must not invoke signer.Sign after sendErr")
		require.Nil(t, sink.gzipEmitter)
		require.Nil(t, sink.event)
		require.Zero(t, sink.pending)
		require.False(t, sink.signNext)

		n, err := sink.Write([]byte(contentEvent("late")))
		require.Zero(t, n)
		require.ErrorIs(t, err, sendErr)
		require.Nil(t, sink.event)
		require.ErrorIs(t, sink.FlushErr(), sendErr)
		require.ErrorIs(t, sink.FlushNow(), sendErr)
		require.Equal(t, 1, sendCalls)
		require.Equal(t, signCallsBeforeClose, key.signCalls)
	})

	t.Run("close does not sign pending events after unsigned frame send error", func(t *testing.T) {
		key := &countingSigner{Signer: testutil.MustGenerateKey(t)}
		sendErr := errors.New("peer stream broken")
		sendCalls := 0
		sink := NewSignedChatFrameSink(func(_, _ []byte, _, _ uint64, _ int64, _ []uint64) error {
			sendCalls++
			return sendErr
		})
		sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

		require.NoError(t, relaySSELines(contentEvent("t1"), sink))
		require.Zero(t, sendCalls)
		require.Zero(t, key.signCalls)

		_, err := sink.Write([]byte(contentEvent("t2")))
		require.ErrorIs(t, err, sendErr)
		require.Equal(t, 1, sendCalls)
		require.Zero(t, key.signCalls)

		require.ErrorIs(t, sink.Close(), sendErr)
		require.ErrorIs(t, sink.Close(), sendErr)
		require.Equal(t, 1, sendCalls, "Close must not send after sendErr")
		require.Zero(t, key.signCalls, "Close must not sign pending events after sendErr")
	})

	t.Run("clean close is idempotent and rejects later writes", func(t *testing.T) {
		key := &countingSigner{Signer: testutil.MustGenerateKey(t)}
		var frames []sentFrame
		sink := newRecordingSink(&frames)
		sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

		require.NoError(t, relaySSELines(contentEvent("t1"), sink))
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())
		framesAfterClose := len(frames)
		signsAfterClose := key.signCalls
		require.GreaterOrEqual(t, framesAfterClose, 1)
		require.Equal(t, 1, signsAfterClose)
		require.Nil(t, sink.gzipEmitter)

		require.NoError(t, sink.Close())
		require.Equal(t, framesAfterClose, len(frames), "second Close must not send again")
		require.Equal(t, signsAfterClose, key.signCalls, "second Close must not sign again")

		n, err := sink.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"late\"}}]}\n\n"))
		require.Zero(t, n)
		require.ErrorIs(t, err, io.ErrClosedPipe)
		require.Empty(t, sink.event, "Write after Close must not buffer into s.event")

		n, err = sink.Write([]byte("data: partial"))
		require.Zero(t, n)
		require.ErrorIs(t, err, io.ErrClosedPipe)
		require.Empty(t, sink.event, "partial Write after Close must not buffer into s.event")

		require.ErrorIs(t, sink.FlushErr(), io.ErrClosedPipe)
		require.ErrorIs(t, sink.FlushNow(), io.ErrClosedPipe)
		require.Equal(t, framesAfterClose, len(frames))
		require.Equal(t, signsAfterClose, key.signCalls)
	})

	t.Run("honest >16 KiB unfinished spill with early close verifies cleanly", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []sentFrame
		sink := newRecordingSink(&frames)
		sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 1}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

		head := `data: {"choices":[{"delta":{"content":"` + strings.Repeat("z", 20<<10)
		require.Greater(t, len(head), chatGzipCoalesceMax)
		require.NotContains(t, head, "\n\n")
		_, err := sink.Write([]byte(head))
		require.NoError(t, err)
		require.Len(t, frames, 1, "unfinished tail exceeding 16 KiB spills unsigned")
		require.Empty(t, frames[0].sig)

		tail := "partial-tail"
		_, err = sink.Write([]byte(tail))
		require.NoError(t, err)
		require.NoError(t, sink.Close())
		require.Zero(t, signedCount(frames), "unfinished spilled event must not be signed on Close")

		got, check := verifyFrames(t, frames, func(addr string) bool { return addr == key.Address() })
		require.Equal(t, head+tail, got)
		require.Empty(t, check.Invalid)
		require.Zero(t, check.Signed)
		require.Zero(t, check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
	})
}

// Test flow:
//  1. Sign a stream, rebuild ChatFrameEvidence from the signed cleartext, and verify it with the public key.
//  2. Assert the evidence verifies without the gzip chunk, and a changed token count fails.
func TestChatFrameEvidence_VerifiesWithoutTheChunk(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	var frames []scheduleFrame
	sink := NewSignedChatFrameSink(func(chunk, sig []byte, n, tokenCount uint64, timestampUnixMs int64, chunkTokenCounts []uint64) error {
		frames = append(frames, scheduleFrame{
			sentFrame: sentFrame{
				chunk:            append([]byte(nil), chunk...),
				sig:              append([]byte(nil), sig...),
				streamBytes:      n,
				tokenCount:       tokenCount,
				chunkTokenCounts: append([]uint64(nil), chunkTokenCounts...),
				timestamp:        timestampUnixMs,
			},
			tokens: tokenCount,
		})
		return nil
	})
	sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, signer)

	var plain strings.Builder
	write := func(event string) {
		plain.WriteString(event)
		require.NoError(t, relaySSELines(event, sink))
	}
	for i := 1; i <= 4; i++ {
		write(contentEvent(fmt.Sprintf("t%d", i)))
	}
	write("data: [DONE]\n\n")
	require.NoError(t, sink.Close())

	var signed *scheduleFrame
	for i := range frames {
		if len(frames[i].sig) == 0 {
			continue
		}
		require.Nil(t, signed, "the tail is the only signature")
		signed = &frames[i]
	}
	require.NotNil(t, signed)
	require.Equal(t, uint64(4), signed.tokenCount)
	// Four content events + [DONE]: counts are 1,1,1,1,0 when Join groups wire
	// frames but attestation is per finished event.
	require.Equal(t, []uint64{1, 1, 1, 1, 0}, signed.chunkTokenCounts)

	full := inflateSent(t, sentOnly(frames))
	var hashes [][]byte
	for rest := []byte(full); len(rest) > 0; {
		i := indexSSEEventEnd(rest)
		require.Greater(t, i, 0)
		hashes = append(hashes, types.ChatFrameEventHash(rest[:i]))
		rest = rest[i:]
	}
	contentHash := types.ChatFrameCombine(types.ChatFrameSeed("escrow-1", 1, testPromptHash), hashes)
	signed.chunk = []byte("not the gzip chunk")

	evidence := NewChatFrameEvidence("escrow-1", 1, contentHash, signed.tokenCount, signed.chunkTokenCounts, signed.sig)
	got, err := evidence.Preimage()
	require.NoError(t, err)
	require.Equal(t, signer.signedPreimage, got)
	require.True(t, evidence.Verify(key.PublicKeyBytes()))

	other := evidence
	other.InferenceID++
	otherPreimage, err := other.Preimage()
	require.NoError(t, err)
	require.NotEqual(t, got, otherPreimage)
	require.False(t, other.Verify(key.PublicKeyBytes()))
}

// Test flow:
//  1. Verify an honest four-token stream, then bump the signed token count on a copy.
//  2. Assert the honest stream records count 4, and the bumped count fails verification.
func TestChatFrameVerifier_TokenCountIsCovered(t *testing.T) {
	key, frames := driveTokens(t, &host.ChatFrameSchedule{Join: 5, SignEvery: 13}, 4, true)
	sent := sentOnly(frames)
	_, check := verifyFrames(t, sent, func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.Equal(t, []uint64{4}, check.TokenCounts)

	bumped := append([]sentFrame(nil), sent...)
	found := false
	for i := range bumped {
		if len(bumped[i].sig) == 0 {
			continue
		}
		bumped[i].tokenCount++
		found = true
		break
	}
	require.True(t, found)
	_, check = verifyFrames(t, bumped, func(addr string) bool { return addr == key.Address() })
	require.NotEmpty(t, check.Invalid)
}

// Test flow:
//  1. Sign two content events with claimed counts 4 and 5, then feed the real events to the verifier.
//  2. Assert TokenCountMismatch is set.
func TestChatFrameVerifier_DetectsAWrongTokenCount(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	events := []string{contentEvent("t1"), contentEvent("t2")}
	var body strings.Builder
	lied := []uint64{4, 5}
	for i, ev := range events {
		body.WriteString(ev)
		signer.add([]byte(ev))
		signer.endEvent(lied[i])
	}
	sig, n, counts, err := signer.sign(9)
	require.NoError(t, err)
	require.Equal(t, lied, counts)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig, n, 9, testChunkTime, counts)
	v.Write([]byte(body.String()))
	require.Zero(t, v.Check().ContentTokens, "Write advances the cursor and leaves events uncounted")
	require.False(t, v.Check().TokenCountMismatch)
	noteFinishedEvents(v, []byte(body.String()))
	v.Close()
	check := v.Check()
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(1), check.Signed)
	require.True(t, check.TokenCountMismatch)
	require.Equal(t, uint64(9), check.TokenCount)
	require.Equal(t, uint64(2), check.ContentTokens)
}

// Test flow:
//  1. Sign and verify a stream whose data line is not JSON, followed by [DONE].
//  2. Assert the non-JSON event counts as 0 and the stream verifies.
func TestChatFrameVerifier_NonJSONIsNotAContentToken(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	events := []string{"data: not json\n\n", "data: [DONE]\n\n"}
	body := strings.Join(events, "")
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	for _, ev := range events {
		signer.add([]byte(ev))
		signer.endEvent(0)
	}
	sig, n, counts, err := signer.sign(0)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig, n, 0, testChunkTime, counts)
	cr := &countingReader{r: strings.NewReader(body), frames: v}
	_, err = (&HTTPClient{}).parseSSEResponse(context.Background(), 0, cr, io.Discard, nil)
	require.NoError(t, err)
	v.Close()
	check := v.Check()
	require.Empty(t, check.Invalid)
	require.False(t, check.TokenCountMismatch)
	require.Equal(t, uint64(0), check.TokenCount)
	require.Equal(t, uint64(0), check.ContentTokens)
}

// Test flow:
//  1. Drive four content tokens and verify the signed stream.
//  2. Assert TokenCount and ContentTokens are both 4 and TokenCountMismatch is clear.
func TestChatFrameVerifier_TokenCountMatchesThePrefix(t *testing.T) {
	key, frames := driveTokens(t, &host.ChatFrameSchedule{Join: 5, SignEvery: 13}, 4, true)
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.False(t, check.TokenCountMismatch)
	require.Equal(t, []uint64{4}, check.TokenCounts)
	require.Equal(t, uint64(4), check.TokenCount)
	require.Equal(t, uint64(4), check.ContentTokens)
}

// Test flow:
//  1. Verify a signed stream after changing one frame timestamp.
//  2. Assert the verifier still accepts the signatures.
func TestChatFrameVerifier_TimestampIsTransportOnly(t *testing.T) {
	key, frames := driveTokens(t, &host.ChatFrameSchedule{Join: 5, SignEvery: 13}, 4, true)
	sent := sentOnly(frames)
	var flipped bool
	for i := range sent {
		if sent[i].streamBytes == 0 {
			continue
		}
		sent[i].timestamp++
		flipped = true
		break
	}
	require.True(t, flipped)
	_, check := verifyFrames(t, sent, func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid, "event attestation does not bind frame timestamps")
}

// Test flow:
//  1. Replay a signed stream and append the last signature again at the same stream bytes.
//  2. Assert the verifier reports the second signature is behind the stream.
func TestChatFrameVerifier_RejectsTheSamePrefixSignedTwice(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	_, frames := executorStream(t, nil, signer, 6)
	dup := frames[len(frames)-1]
	frames = append(frames, sentFrame{sig: dup.sig, streamBytes: dup.streamBytes})
	_, check := verifyFrames(t, frames, func(addr string) bool { return addr == signer.Address() })
	require.Contains(t, check.Invalid, "behind the stream")
}

// Test flow:
//  1. Hand the verifier signatures one byte short, one byte long, and 1 MiB long, each far ahead of the stream.
//  2. Assert each size fails immediately and nothing is queued.
func TestChatFrameVerifier_RejectsAWrongSizeSignatureBeforeQueueingIt(t *testing.T) {
	for _, size := range []int{signing.CompactSignatureSize - 1, signing.CompactSignatureSize + 1, 1 << 20} {
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, nil)
		// Far ahead of the stream, so a queued signature would wait.
		v.Frame(make([]byte, size), 1<<30, 1, testChunkTime, []uint64{1})
		require.Contains(t, v.Check().Invalid, "signature is", "size %d", size)
		require.Empty(t, v.pending, "size %d", size)
	}
}

// highSCompact flips S to N-S on a compact R||S signature. Raw Ecrecover still
// finds keys; RecoverCompactPubKeys and VerifyCompact reject high-S.
func highSCompact(t *testing.T, sig []byte) []byte {
	t.Helper()
	require.Len(t, sig, signing.CompactSignatureSize)
	n := crypto.S256().Params().N
	s := new(big.Int).SetBytes(sig[32:64])
	out := append([]byte(nil), sig...)
	new(big.Int).Sub(n, s).FillBytes(out[32:64])
	return out
}

// Test flow:
//  1. Sign two content events, flip S to N-S, and feed that first signature to the verifier.
//  2. Assert raw recovery still finds keys and the verifier rejects the high-S signature.
func TestChatFrameVerifier_RejectsHighSFirstSignature(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	events := []string{contentEvent("t1"), contentEvent("t2")}
	body := strings.Join(events, "")
	for _, ev := range events {
		signer.add([]byte(ev))
		signer.endEvent(1)
	}
	sig, n, counts, err := signer.sign(2)
	require.NoError(t, err)
	high := highSCompact(t, sig)

	// Confirm raw Ecrecover still recovers keys for high-S while
	// RecoverCompactPubKeys rejects it directly.
	hash := sha256.Sum256(signer.signedPreimage)
	withID := make([]byte, 65)
	copy(withID, high)
	rawRecovered := 0
	for id := byte(0); id < 2; id++ {
		withID[64] = id
		if pub, err := crypto.Ecrecover(hash[:], withID); err == nil {
			rawRecovered++
			require.False(t, signing.VerifyCompact(pub, signer.signedPreimage, high))
		}
	}
	require.Positive(t, rawRecovered, "raw ecrecover accepts high-S")
	require.Empty(t, signing.RecoverCompactPubKeys(signer.signedPreimage, high), "RecoverCompactPubKeys rejects high-S")
	require.False(t, NewChatFrameEvidence("escrow-1", 1, append([]byte(nil), signer.prev...), 2, counts, high).Verify(key.PublicKeyBytes()),
		"evidence uses VerifyCompact")

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(high, n, 2, testChunkTime, counts)
	v.Write([]byte(body))
	noteFinishedEvents(v, []byte(body))
	v.Close()
	check := v.Check()
	require.Contains(t, check.Invalid, "no key recovers")
	require.Zero(t, check.Signed)
}

// Test flow:
//  1. Verify a stream signed by an impostor against the executor address.
//  2. Assert the check says the signer is not the executor and Signed stays 0.
func TestChatFrameVerifier_RejectsAnotherSigner(t *testing.T) {
	executor := testutil.MustGenerateKey(t)
	impostor := testutil.MustGenerateKey(t)
	_, frames := executorStream(t, nil, impostor, 6)
	_, check := verifyFrames(t, frames, func(addr string) bool { return addr == executor.Address() })
	require.Contains(t, check.Invalid, "not the executor")
	require.Zero(t, check.Signed)
}

// Test flow:
//  1. Verify a stream signed by the warm key when both the cold and warm addresses are allowed.
//  2. Assert the stream verifies and the content token count is 6.
func TestChatFrameVerifier_AcceptsAWarmKey(t *testing.T) {
	cold := testutil.MustGenerateKey(t)
	warm := testutil.MustGenerateKey(t)
	_, frames := executorStream(t, nil, warm, 6)
	allowed := func(addr string) bool { return addr == cold.Address() || addr == warm.Address() }
	_, check := verifyFrames(t, frames, allowed)
	require.Empty(t, check.Invalid)
	require.NotZero(t, check.Signed)
	require.False(t, check.TokenCountMismatch)
	require.Equal(t, uint64(6), check.ContentTokens)
}

// Test flow:
//  1. Sign 23 tokens, change tok12 in the body, and verify the original signatures against the changed bytes.
//  2. Assert the verifier reports the signature does not match the stream.
func TestChatFrameVerifier_DetectsChangedBytes(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	body, frames := executorStream(t, &host.ChatFrameSchedule{SignEvery: 11}, signer, 23)

	// tok12 sits in the second signed window. The signature at token 11 is untouched.
	tampered := strings.Replace(body, "tok12", "tok99", 1)
	require.NotEqual(t, body, tampered)
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == signer.Address() })
	for _, f := range frames {
		if len(f.sig) > 0 {
			v.Frame(f.sig, f.streamBytes, f.tokenCount, f.timestamp, f.chunkTokenCounts)
		}
	}
	v.Write([]byte(tampered))
	noteFinishedEvents(v, []byte(tampered))
	v.Close()
	check := v.Check()
	require.Contains(t, check.Invalid, "does not match the stream")
	require.NotZero(t, check.Signed, "signatures over the untouched prefix still verify")
}

// Test flow:
//  1. Verify a signed stream after moving the last signature 10 bytes past the body.
//  2. Assert the verifier reports the stream ended before the bytes the signature covers.
func TestChatFrameVerifier_ReportsASignatureBeyondTheStream(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	_, frames := executorStream(t, nil, signer, 6)
	last := &frames[len(frames)-1]
	last.streamBytes += 10
	_, check := verifyFrames(t, frames, func(addr string) bool { return addr == signer.Address() })
	require.Contains(t, check.Invalid, "before the")
}

// Test flow:
//  1. Verify a stream signed for one prompt hash with a verifier seeded from a different prompt hash.
//  2. Assert the check is invalid.
func TestChatFrameVerifier_BindsThePrompt(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	_, frames := executorStream(t, nil, signer, 3)
	v := NewChatFrameVerifier("escrow-1", 1, bytes.Repeat([]byte{8}, 32), func(addr string) bool { return addr == signer.Address() })
	r := &frameFeed{frames: frames, verifier: v}
	gz, err := gzip.NewReader(r)
	require.NoError(t, err)
	data, err := io.ReadAll(gz)
	require.NoError(t, err)
	v.Write(data)
	noteFinishedEvents(v, data)
	v.Close()
	require.NotEmpty(t, v.Check().Invalid, "a signature for one prompt does not verify under another")
}

// Test flow:
//  1. Classify role-only, content, reasoning, tool calls, error, [DONE], receipt, non-JSON, and keepalive events.
//  2. Assert only events that carry model output, an error, or [DONE] count as output.
func TestSSEEventCarriesOutput(t *testing.T) {
	cases := map[string]bool{
		"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n": false,
		"data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n":                      true,
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hm\"}}]}\n\n":            true,
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0}]}}]}\n\n":          true,
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[]}}]}\n\n":                       false,
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[null]}}]}\n\n":                   false,
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{}]}}]}\n\n":                     false,
		"data: {\"error\":{\"message\":\"boom\"}}\n\n":                                    true,
		"data: [DONE]\n\n":                    true,
		"data: {\"devshard_receipt\":{}}\n\n": false,
		"data: not json\n\n":                  false,
		": keep-alive\n\n":                    false,
	}
	for event, want := range cases {
		require.Equal(t, want, sseEventCarriesOutput([]byte(event)), event)
	}
	require.False(t, sseEventContentToken([]byte("data: not json\n\n")))
	require.False(t, sseEventTerminal([]byte("data: not json\n\n")))
	require.True(t, sseEventTerminal([]byte("data: [DONE]\n\n")))
	require.False(t, sseEventContentToken([]byte("data: [DONE]\n\n")))
	require.True(t, sseEventTerminal([]byte("data: {\"error\":{\"message\":\"boom\"}}\n\n")))
	require.False(t, sseEventContentToken([]byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n")))
	finish := []byte(`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":2}}` + "\n\n")
	require.Equal(t, sseFinish, classifySSE(finish))
	require.False(t, sseEventContentToken(finish))
	require.False(t, sseEventTerminal(finish))
}

// Test flow:
//  1. Classify tool_calls arrays, finish_reason, error objects, and mixed content lines.
//  2. Assert empty or non-array tool_calls stay ignore, and content, finish, and error take their kinds.
func TestScanSSE_ClassifierEdgeCases(t *testing.T) {
	t.Run("tool_calls strict JSON array", func(t *testing.T) {
		cases := []struct {
			name        string
			event       string
			wantKind    sseKind
			wantContent int
		}{
			{
				name:        "whitespace-padded empty array",
				event:       `data: {"choices":[{"delta":{"tool_calls":[ ]}}]}` + "\n\n",
				wantKind:    sseIgnore,
				wantContent: 0,
			},
			{
				name:        "boolean false",
				event:       `data: {"choices":[{"delta":{"tool_calls":false}}]}` + "\n\n",
				wantKind:    sseIgnore,
				wantContent: 0,
			},
			{
				name:        "empty string",
				event:       `data: {"choices":[{"delta":{"tool_calls":""}}]}` + "\n\n",
				wantKind:    sseIgnore,
				wantContent: 0,
			},
			{
				name:        "empty object",
				event:       `data: {"choices":[{"delta":{"tool_calls":{}}}]}` + "\n\n",
				wantKind:    sseIgnore,
				wantContent: 0,
			},
			{
				name:        "message whitespace-padded empty array",
				event:       `data: {"choices":[{"message":{"tool_calls":[ ]}}]}` + "\n\n",
				wantKind:    sseIgnore,
				wantContent: 0,
			},
			{
				name:        "null element is not content",
				event:       `data: {"choices":[{"delta":{"tool_calls":[null]}}]}` + "\n\n",
				wantKind:    sseIgnore,
				wantContent: 0,
			},
			{
				name:        "empty object element is not content",
				event:       `data: {"choices":[{"delta":{"tool_calls":[{}]}}]}` + "\n\n",
				wantKind:    sseIgnore,
				wantContent: 0,
			},
			{
				name:        "non-empty array is content",
				event:       `data: {"choices":[{"delta":{"tool_calls":[{"id":"1"}]}}]}` + "\n\n",
				wantKind:    sseContent,
				wantContent: 1,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.event)
				sc := scanSSE(raw)
				require.Equal(t, tc.wantKind, sc.kind)
				require.Equal(t, tc.wantContent, ContentTokens(raw))
			})
		}
	})

	t.Run("multi-choice finish_reason after content choice", func(t *testing.T) {
		ev := []byte(`data: {"choices":[{"delta":{"content":"a"}},{"delta":{},"finish_reason":"stop"}]}` + "\n\n")
		sc := scanSSE(ev)
		require.Equal(t, sseContent, sc.kind)
		require.True(t, sc.finish)
		require.Equal(t, 1, ContentTokens(ev))

		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, key, &frames)
		body := string(ev) + "data: [DONE]\n\n"
		_, err := sink.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())
		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.Equal(t, uint64(1), check.ContentTokens)
	})

	t.Run("falsy error values are not terminal", func(t *testing.T) {
		falsyCases := []struct {
			name     string
			event    string
			wantKind sseKind
		}{
			{
				name:     "empty string error",
				event:    `data: {"error": ""}` + "\n\n",
				wantKind: sseProtocol,
			},
			{
				name:     "boolean false error",
				event:    `data: {"error": false}` + "\n\n",
				wantKind: sseProtocol,
			},
			{
				name:     "null error",
				event:    `data: {"error": null}` + "\n\n",
				wantKind: sseProtocol,
			},
			{
				name:     "false error alongside content",
				event:    `data: {"error": false, "choices":[{"delta":{"content":"ok"}}]}` + "\n\n",
				wantKind: sseContent,
			},
		}
		for _, tc := range falsyCases {
			t.Run(tc.name, func(t *testing.T) {
				sc := scanSSE([]byte(tc.event))
				require.False(t, sc.failed)
				require.NotEqual(t, sseTerminal, sc.kind)
				require.Equal(t, tc.wantKind, sc.kind)
			})
		}

		truthyCases := []string{
			`data: {"error":{"message":"boom"}}` + "\n\n",
			`data: {"error":"boom"}` + "\n\n",
			`data: {"object":"error","message":"boom"}` + "\n\n",
		}
		for _, ev := range truthyCases {
			sc := scanSSE([]byte(ev))
			require.True(t, sc.failed, ev)
			require.Equal(t, sseTerminal, sc.kind, ev)
		}
	})

	t.Run("non-finite JSON numbers in logprobs", func(t *testing.T) {
		cases := []struct {
			name        string
			event       string
			wantKind    sseKind
			wantFinish  bool
			wantContent int
		}{
			{
				name:        "finish event with NaN logprob",
				event:       `data: {"choices":[{"delta":{},"finish_reason":"stop","logprobs":{"content":[{"logprob":NaN}]}}]}` + "\n\n",
				wantKind:    sseFinish,
				wantFinish:  true,
				wantContent: 0,
			},
			{
				name:        "empty delta with -Infinity logprob",
				event:       `data: {"choices":[{"delta":{},"logprobs":{"content":[{"logprob":-Infinity}]}}]}` + "\n\n",
				wantKind:    sseIgnore,
				wantFinish:  false,
				wantContent: 0,
			},
			{
				name:        "usage event with Infinity",
				event:       `data: {"usage":{"completion_tokens":3},"extra":Infinity}` + "\n\n",
				wantKind:    sseFinish,
				wantFinish:  false,
				wantContent: 0,
			},
			{
				name:        "escaped quotes and string NaN alongside bareword NaN",
				event:       `data: {"choices":[{"delta":{"content":"say \"NaN\" or -Infinity"},"finish_reason":"stop","logprobs":{"content":[{"logprob":NaN}]}}]}` + "\n\n",
				wantKind:    sseContent,
				wantFinish:  true,
				wantContent: 1,
			},
			{
				name:        "escaped trailing backslash before bareword NaN",
				event:       `data: {"choices":[{"delta":{},"finish_reason":"stop","note":"trailing \\","logprobs":{"content":[{"logprob":NaN}]}}]}` + "\n\n",
				wantKind:    sseFinish,
				wantFinish:  true,
				wantContent: 0,
			},
			{
				name:        "non-JSON mentioning NaN is not a content token",
				event:       "data: not json NaN\n\n",
				wantKind:    sseIgnore,
				wantFinish:  false,
				wantContent: 0,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.event)
				sc := scanSSE(raw)
				require.Equal(t, tc.wantKind, sc.kind)
				require.Equal(t, tc.wantFinish, sc.finish)
				require.Equal(t, tc.wantContent, ContentTokens(raw))
			})
		}

		// End-to-end sink + verifier must recognize finish_reason and 0 content tokens when logprobs carries NaN.
		key := testutil.MustGenerateKey(t)
		var frames []scheduleFrame
		sink := newScheduleSink(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, key, &frames)
		body := `data: {"choices":[{"delta":{},"finish_reason":"stop","logprobs":{"content":[{"logprob":NaN}]}}]}` + "\n\n" + "data: [DONE]\n\n"
		_, err := sink.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())
		_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.Zero(t, check.ContentTokens)
	})
}

// A compact signature recovers to two keys. Asking about the wrong one would
// send the gateway to the chain about an address nobody holds, and the
// gateway caches every answer.
// Test flow:
//  1. Verify twenty signed streams and record every address the authorization hook is asked about.
//  2. Assert each stream asks once, about the key that signed.
func TestChatFrameVerifier_AsksOnlyAboutTheSigner(t *testing.T) {
	for i := 0; i < 20; i++ {
		signer := testutil.MustGenerateKey(t)
		_, frames := executorStream(t, nil, signer, 6)
		var asked []string
		_, check := verifyFrames(t, frames, func(addr string) bool {
			asked = append(asked, addr)
			return addr == signer.Address()
		})
		require.Empty(t, check.Invalid)
		require.Equal(t, []string{signer.Address()}, asked, "one question, about the key that signed")
	}
}

// Test flow:
//  1. Feed a signed stream through Write and NoteEvent, then Close.
//  2. Assert authorization is not asked while tokens flow, and Close asks once.
func TestChatFrameVerifier_DoesNotAskWhileTheStreamIsRead(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	_, frames := executorStream(t, nil, signer, 6)
	asked := 0
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(string) bool { asked++; return true })
	r := &frameFeed{frames: frames, verifier: v}
	gz, err := gzip.NewReader(r)
	require.NoError(t, err)
	data, err := io.ReadAll(gz)
	require.NoError(t, err)
	v.Write(data)
	noteFinishedEvents(v, data)
	require.Zero(t, asked, "no authorization while tokens flow")
	v.Close()
	require.Equal(t, 1, asked)
	require.NotZero(t, v.Check().Signed)
}

// A host that predates signed frames sends none. That is not a failure, and
// the gateway asks no one about it.
// Test flow:
//  1. Send a receipt, one token, and [DONE] with no signer, then verify the frames.
//  2. Assert the check is valid, Signed is 0, and authorization is never asked.
func TestChatFrameVerifier_UnsignedStreamIsNotAFailure(t *testing.T) {
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	require.NoError(t, relaySSELines("data: {\"devshard_receipt\":{}}\n\n", sink))
	require.NoError(t, relaySSELines(vllmTokenEvent(1, "Hi"), sink))
	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())
	_, check := verifyFrames(t, frames, func(string) bool {
		t.Fatal("an unsigned stream has no signer to ask about")
		return false
	})
	require.Empty(t, check.Invalid)
	require.Zero(t, check.Signed)
	require.Equal(t, uint64(len(frames)), check.Frames)
}

// Test flow:
//  1. Sign only the receipt, then note a content event and [DONE] with no later signature.
//  2. Assert the signed prefix verifies and the unsigned finished tail is incomplete coverage.
func TestChatFrameVerifier_IncompleteCoverageAfterEarlySignature(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	receipt := []byte("data: {\"devshard_receipt\":{}}\n\n")
	signer.add(receipt)
	signer.endEvent(0)
	sig, at, counts, err := signer.sign(0)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig, at, 0, testChunkTime, counts)
	v.Write(receipt)
	v.NoteEvent(receipt)
	answer := []byte(contentEvent("Hi"))
	done := []byte("data: [DONE]\n\n")
	v.Write(answer)
	v.NoteEvent(answer)
	v.Write(done)
	v.NoteEvent(done)
	v.Close()
	check := v.Check()
	require.Contains(t, check.Invalid, "unsigned events after last signature")
	require.Equal(t, uint64(1), check.Signed, "the receipt signature still verified")
}

// Test flow:
//  1. Sign the receipt, then note more keepalive events than the event window holds, with no later signature.
//  2. Assert the overflowed unsigned tail is incomplete coverage.
func TestChatFrameVerifier_IncompleteCoverageAfterOverflow(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	receipt := []byte("data: {\"devshard_receipt\":{}}\n\n")
	signer.add(receipt)
	signer.endEvent(0)
	sig, at, counts, err := signer.sign(0)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig, at, 0, testChunkTime, counts)
	v.Write(receipt)
	v.NoteEvent(receipt)
	keepalive := []byte(": keep-alive\n\n")
	for i := 0; i < maxEventsPerSignature+1; i++ {
		v.Write(keepalive)
		v.NoteEvent(keepalive)
	}
	v.Close()
	check := v.Check()
	require.Contains(t, check.Invalid, "unsigned events after last signature")
	require.Contains(t, check.Invalid, "overflowed")
	require.Equal(t, uint64(1), check.Signed)
}

// Test flow:
//  1. Drive four content tokens and [DONE] and verify the signed stream.
//  2. Assert the check is valid and at least one signature verified.
func TestChatFrameVerifier_HonestTailSignedIsComplete(t *testing.T) {
	key, frames := driveTokens(t, &host.ChatFrameSchedule{Join: 5, SignEvery: 13}, 4, true)
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.NotZero(t, check.Signed)
}

// Test flow:
//  1. Sign the receipt, then present that signature with a cursor that reaches into the next content event.
//  2. Assert the verifier rejects a cursor past the signed event prefix.
func TestChatFrameVerifier_SignatureCursorMustEndAtEventPrefix(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	receipt := []byte("data: {\"devshard_receipt\":{}}\n\n")
	answer := []byte(contentEvent("Hi"))
	signer.add(receipt)
	signer.endEvent(0)
	sig, _, counts, err := signer.sign(0)
	require.NoError(t, err)

	inflated := uint64(len(receipt) + len(answer))
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Write(receipt)
	v.NoteEvent(receipt)
	v.Write(answer)
	v.NoteEvent(answer)
	v.Frame(sig, inflated, 0, testChunkTime, counts)
	v.Close()
	require.Contains(t, v.Check().Invalid, "past event")
}

type scheduleFrame struct {
	sentFrame
	tokens uint64
}

type textChunk struct {
	text  string
	frame scheduleFrame
	end   int
}

func newScheduleSink(schedule *host.ChatFrameSchedule, key signing.Signer, frames *[]scheduleFrame) *ChatFrameSink {
	cs := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	sink := NewSignedChatFrameSink(func(chunk, sig []byte, n, tokenCount uint64, timestampUnixMs int64, chunkTokenCounts []uint64) error {
		*frames = append(*frames, scheduleFrame{
			sentFrame: sentFrame{
				chunk:            append([]byte(nil), chunk...),
				sig:              append([]byte(nil), sig...),
				streamBytes:      n,
				tokenCount:       tokenCount,
				chunkTokenCounts: append([]uint64(nil), chunkTokenCounts...),
				timestamp:        timestampUnixMs,
			},
			tokens: tokenCount,
		})
		return nil
	})
	sink.SignFrames(schedule, cs)
	return sink
}

// Test flow:
//  1. Count five content events, the same body plus a finish event, and one unfinished content line.
//  2. Assert the finished content events count, finish does not add a token, and an unfinished line counts 0.
func TestContentTokens_CountsEventsInOneFrame(t *testing.T) {
	body := contentEvent("a") + contentEvent("b") + contentEvent("c") + contentEvent("d") + contentEvent("e")
	require.Equal(t, 5, ContentTokens([]byte(body)))
	finish := `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":5}}` + "\n\n"
	require.Equal(t, 5, ContentTokens([]byte(body+finish)))
	require.Equal(t, 0, ContentTokens([]byte(`data: {"choices":[{"delta":{"content":"a"}}]}`+"\n")))
}

// Test flow:
//  1. Sign six content events with per-event counts whose sum is 6 and whose middle counts are wrong.
//  2. Assert TokenCountMismatch names the first lying event even though the sum matches.
func TestChatFrameVerifier_DetectsPerEventCountLieWithMatchingSum(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	// Six content events. Claim c with sum 6 but middle events wrong.
	events := []string{
		contentEvent("a"), contentEvent("b"), contentEvent("c"),
		contentEvent("d"), contentEvent("e"), contentEvent("f"),
	}
	lied := []uint64{1, 1, 0, 2, 1, 1} // sum 6; events 3–4 wrong vs actual 1,1
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	var stream bytes.Buffer
	for i, ev := range events {
		stream.WriteString(ev)
		signer.add([]byte(ev))
		signer.endEvent(lied[i])
	}
	sig, streamBytes, counts, err := signer.sign(6)
	require.NoError(t, err)
	require.Equal(t, lied, counts)
	require.Equal(t, uint64(stream.Len()), streamBytes)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig, streamBytes, 6, testChunkTime, counts)
	v.Write(stream.Bytes())
	noteFinishedEvents(v, stream.Bytes())
	v.Close()
	check := v.Check()
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(1), check.Signed)
	require.False(t, check.TokenCountMismatch && check.TokenCount != 6, "cumulative N matches")
	require.True(t, check.TokenCountMismatch, "per-event recount must disagree")
	require.Equal(t, uint64(6), check.ContentTokens)
}

// Test flow:
//  1. Open the middle event of a three-event window whose claimed count is 0.
//  2. Assert the open rebuilds the content hash and reports a count mismatch.
func TestChatFrameEventCountEvidence_OpensOneMismatchedEvent(t *testing.T) {
	seed := types.ChatFrameSeed("escrow-1", 7, testPromptHash)
	events := [][]byte{
		[]byte(contentEvent("a")),
		[]byte(contentEvent("b")),
		[]byte(contentEvent("c")),
	}
	hashes := make([][]byte, len(events))
	for i, ev := range events {
		hashes[i] = types.ChatFrameEventHash(ev)
	}
	claimed := []uint64{1, 0, 1} // middle event is content but claimed 0
	ev := ChatFrameEventCountEvidence{
		PrevContentHash:  seed,
		EventHashes:      hashes,
		OpenIndex:        1,
		OpenEvent:        events[1],
		ClaimedCounts:    claimed,
		WindowTokenCount: 2,
	}
	require.NoError(t, ev.Validate())
	contentHash, err := ev.ContentHash()
	require.NoError(t, err)
	require.Equal(t, types.ChatFrameCombine(seed, hashes), contentHash)
	require.True(t, ev.CountMismatch(), "event 2 is a content token, claim is 0")

	honest := ev
	honest.ClaimedCounts = []uint64{1, 1, 1}
	honest.WindowTokenCount = 3
	require.False(t, honest.CountMismatch())

	tampered := ev
	tampered.OpenEvent = []byte(contentEvent("x"))
	got, err := tampered.ContentHash()
	require.NoError(t, err)
	require.NotEqual(t, contentHash, got)
}

// Test flow:
//  1. Validate a legal one-event open, then opens with two events, a bad index, and a count list of the wrong length.
//  2. Assert the legal open passes and each malformed open fails without becoming a count strike.
func TestChatFrameEventCountEvidence_ValidateRejectsMalformedOpens(t *testing.T) {
	seed := types.ChatFrameSeed("escrow-1", 7, testPromptHash)
	ev := []byte(contentEvent("a"))
	h := types.ChatFrameEventHash(ev)
	base := ChatFrameEventCountEvidence{
		PrevContentHash:  seed,
		EventHashes:      [][]byte{h},
		OpenIndex:        0,
		OpenEvent:        ev,
		ClaimedCounts:    []uint64{1},
		WindowTokenCount: 1,
	}
	require.NoError(t, base.Validate())

	multi := base
	multi.OpenEvent = append(append([]byte(nil), ev...), ev...)
	require.ErrorContains(t, multi.Validate(), "exactly one finished")
	require.False(t, multi.CountMismatch(), "malformed open is not a count strike")

	liedShape := base
	liedShape.ClaimedCounts = []uint64{2}
	liedShape.WindowTokenCount = 2
	require.ErrorContains(t, liedShape.Validate(), "want 0 or 1")

	shortPrev := base
	shortPrev.PrevContentHash = []byte{1, 2, 3}
	require.ErrorContains(t, shortPrev.Validate(), "prev content hash")
}

// Test flow:
//  1. Open the first of two events after shortening the sibling hash.
//  2. Assert Validate rejects the short sibling hash.
func TestChatFrameEventCountEvidence_RejectsShortSiblingHash(t *testing.T) {
	seed := types.ChatFrameSeed("escrow-1", 7, testPromptHash)
	events := [][]byte{
		[]byte(contentEvent("a")),
		[]byte(contentEvent("b")),
	}
	hashes := [][]byte{
		types.ChatFrameEventHash(events[0]),
		types.ChatFrameEventHash(events[1]),
	}
	ev := ChatFrameEventCountEvidence{
		PrevContentHash:  seed,
		EventHashes:      hashes,
		OpenIndex:        0,
		OpenEvent:        events[0],
		ClaimedCounts:    []uint64{1, 1},
		WindowTokenCount: 2,
	}
	require.NoError(t, ev.Validate())

	short := ev
	short.EventHashes = [][]byte{hashes[0], hashes[1][:16]}
	require.ErrorContains(t, short.Validate(), "event hash[1] is 16 bytes, want 32")
	require.False(t, short.CountMismatch())
}

// Test flow:
//  1. Validate legal cleartext, a per-event count of 2, a short content hash, and counts that sum above token_count.
//  2. Assert only the legal cleartext passes.
func TestChatFrameEvidence_ValidateRejectsIllegalCleartext(t *testing.T) {
	hash := make([]byte, 32)
	ok := NewChatFrameEvidence("e", 1, hash, 1, []uint64{1}, make([]byte, 64))
	require.NoError(t, ok.Validate())

	badC := NewChatFrameEvidence("e", 1, hash, 5, []uint64{2}, make([]byte, 64))
	require.ErrorContains(t, badC.Validate(), "want 0 or 1")

	short := NewChatFrameEvidence("e", 1, []byte{1}, 1, []uint64{1}, make([]byte, 64))
	require.ErrorContains(t, short.Validate(), "content hash")

	sumHigh := NewChatFrameEvidence("e", 1, hash, 0, []uint64{1}, make([]byte, 64))
	require.ErrorContains(t, sumHigh.Validate(), "above token_count")
}

// Test flow:
//  1. End two content events with count 1 each, then sign a window of 5.
//  2. Assert the signer rejects counts that do not sum to the window.
func TestChatFrameSigner_RejectsEventCountsThatMissTheWindow(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	a, b := contentEvent("a"), contentEvent("b")
	signer.add([]byte(a))
	signer.endEvent(1)
	signer.add([]byte(b))
	signer.endEvent(1)
	_, _, _, err := signer.sign(5)
	require.ErrorContains(t, err, "not window")
}

// Test flow:
//  1. Present event counts that overflow uint64 to the verifier, the evidence helpers, and the signer.
//  2. Assert each path rejects the overflow.
func TestChatFrame_RejectsSumUint64Overflow(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	events := [][]byte{
		[]byte(contentEvent("a")),
		[]byte(contentEvent("b")),
	}
	body := append(append([]byte(nil), events[0]...), events[1]...)
	seed := types.ChatFrameSeed("escrow-1", 1, testPromptHash)
	hashes := [][]byte{
		types.ChatFrameEventHash(events[0]),
		types.ChatFrameEventHash(events[1]),
	}
	overflowCounts := []uint64{1 << 63, (1 << 63) + 5}

	t.Run("verifier rejects overflowing event counts", func(t *testing.T) {
		contentHash := types.ChatFrameCombine(seed, hashes)
		preimage, err := chatFramePreimage("escrow-1", 1, contentHash, 5, overflowCounts)
		require.NoError(t, err)
		full, err := key.Sign(preimage)
		require.NoError(t, err)
		sig, err := signing.CompactSignature(full)
		require.NoError(t, err)

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
		v.Frame(sig, uint64(len(body)), 5, testChunkTime, overflowCounts)
		v.Write(body)
		v.NoteEvent(events[0])
		v.NoteEvent(events[1])
		v.Close()

		check := v.Check()
		require.NotEmpty(t, check.Invalid)
		require.Zero(t, check.Signed)
	})

	t.Run("evidence ContentHash rejects overflowing claimed counts", func(t *testing.T) {
		ev := ChatFrameEventCountEvidence{
			PrevContentHash:  seed,
			EventHashes:      hashes,
			OpenIndex:        0,
			OpenEvent:        events[0],
			ClaimedCounts:    overflowCounts,
			WindowTokenCount: 5,
		}
		_, err := ev.ContentHash()
		require.Error(t, err)
	})

	t.Run("signer rejects overflowing event counts", func(t *testing.T) {
		signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
		signer.add(events[0])
		signer.endEvent(overflowCounts[0])
		signer.add(events[1])
		signer.endEvent(overflowCounts[1])
		_, _, _, err := signer.sign(5)
		require.Error(t, err)
	})
}

// Test flow:
//  1. Sign and verify events whose data prefix has no space, then a missing-space [DONE] with no finish, and events that smuggle a second payload in the envelope.
//  2. Assert the missing-space content lines are content tokens, the claimed count matches, the client receives those events, and missing-space [DONE] is terminal.
//  3. Assert envelope smuggling is still not a content token.
func TestChatFrameVerifier_AcceptsDataMissingSpaceAndRejectsEnvelopeSmuggling(t *testing.T) {
	t.Run("missing space after data prefix", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		events := []string{
			`data:{"choices":[{"delta":{"content":"hidden1"}}]}` + "\n\n",
			`data:{"choices":[{"delta":{"content":"hidden2"}}]}` + "\n\n",
			"data: [DONE]\n\n",
		}
		claimedCounts := []uint64{1, 1, 0}
		signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
		var body strings.Builder
		for i, ev := range events {
			body.WriteString(ev)
			signer.add([]byte(ev))
			signer.endEvent(claimedCounts[i])
		}
		sig, n, counts, err := signer.sign(2)
		require.NoError(t, err)

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
		v.Frame(sig, n, 2, testChunkTime, counts)
		cr := &countingReader{r: strings.NewReader(body.String()), frames: v}
		var forwarded bytes.Buffer
		_, err = (&HTTPClient{}).parseSSEResponse(context.Background(), 1, cr, &forwarded, nil)
		require.NoError(t, err)
		v.Close()

		require.Contains(t, forwarded.String(), `data:{"choices":[{"delta":{"content":"hidden1"}}]}`)
		require.Contains(t, forwarded.String(), `data:{"choices":[{"delta":{"content":"hidden2"}}]}`)
		require.Contains(t, forwarded.String(), "data: [DONE]")
		check := v.Check()
		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(1), check.Signed)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(2), check.TokenCount)
		require.Equal(t, uint64(2), check.ContentTokens)
		require.Equal(t, 2, ContentTokens([]byte(body.String())))

		rawDoneNoSpace := []byte("data:[DONE]\n\n")
		vDone := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(string) bool { return true })
		vDone.Write(rawDoneNoSpace)
		vDone.NoteEvent(rawDoneNoSpace)
		vDone.Close()
		require.True(t, vDone.Check().DoneWithoutFinish)
		require.Equal(t, sseTerminal, classifySSE(rawDoneNoSpace))
	})

	t.Run("missing space done stops later content", func(t *testing.T) {
		body := `data:{"choices":[{"delta":{"content":"hi"}}]}` + "\n\n" +
			"data:[DONE]\n\n" +
			`data:{"choices":[{"delta":{"content":"late"}}]}` + "\n\n"
		var forwarded bytes.Buffer
		_, err := (&HTTPClient{}).parseSSEResponse(context.Background(), 1, strings.NewReader(body), &forwarded, nil)
		require.NoError(t, err)
		require.Contains(t, forwarded.String(), `data:{"choices":[{"delta":{"content":"hi"}}]}`)
		require.Contains(t, forwarded.String(), "data:[DONE]")
		require.NotContains(t, forwarded.String(), "late")
	})

	t.Run("protocol envelope smuggling", func(t *testing.T) {
		cases := []struct {
			name          string
			events        []string
			claimedCounts []uint64
			claimedTotal  uint64
			wantForwarded string
		}{
			{
				name: "receipt meta and unicode-escaped meta",
				events: []string{
					`data: {"devshard_receipt":{},"choices":[{"delta":{"content":"smuggled"}}]}` + "\n\n",
					`data: {"devshard_meta":{"mempool":[]},"choices":[{"delta":{"content":"smuggled"}}]}` + "\n\n",
					`data: {"\u0064evshard_meta":{"mempool":[]},"choices":[{"delta":{"content":"smuggled"}}]}` + "\n\n",
				},
				claimedCounts: []uint64{1, 1, 1},
				claimedTotal:  3,
				wantForwarded: "",
			},
			{
				name: "devshard_meta before DONE",
				events: []string{
					`data: {"devshard_meta":{"mempool":[]},"choices":[{"delta":{"content":"smuggled"}}]}` + "\n\n",
					"data: [DONE]\n\n",
				},
				claimedCounts: []uint64{1, 0},
				claimedTotal:  1,
				wantForwarded: "data: [DONE]\n\n",
			},
			{
				name: "devshard_receipt alone",
				events: []string{
					`data: {"devshard_receipt":{},"choices":[{"delta":{"content":"smuggled"}}]}` + "\n\n",
				},
				claimedCounts: []uint64{1},
				claimedTotal:  1,
				wantForwarded: "",
			},
			{
				name: "devshard_meta with malformed choices",
				events: []string{
					`data: {"devshard_meta":{"mempool":[]},"choices":"not-an-array"}` + "\n\n",
					"data: [DONE]\n\n",
				},
				claimedCounts: []uint64{1, 0},
				claimedTotal:  1,
				wantForwarded: "data: [DONE]\n\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				key := testutil.MustGenerateKey(t)
				signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
				var body strings.Builder
				for i, ev := range tc.events {
					body.WriteString(ev)
					signer.add([]byte(ev))
					signer.endEvent(tc.claimedCounts[i])
				}
				sig, n, counts, err := signer.sign(tc.claimedTotal)
				require.NoError(t, err)

				v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
				v.Frame(sig, n, tc.claimedTotal, testChunkTime, counts)
				cr := &countingReader{r: strings.NewReader(body.String()), frames: v}
				var forwarded bytes.Buffer
				_, err = (&HTTPClient{}).parseSSEResponse(context.Background(), 1, cr, &forwarded, nil)
				require.NoError(t, err)
				v.Close()

				require.Equal(t, tc.wantForwarded, forwarded.String())
				check := v.Check()
				require.Empty(t, check.Invalid)
				require.Equal(t, uint64(1), check.Signed)
				require.True(t, check.TokenCountMismatch)
				require.Equal(t, tc.claimedTotal, check.TokenCount)
				require.Zero(t, check.ContentTokens)
				require.Zero(t, ContentTokens([]byte(body.String())))
			})
		}

		// Protocol envelopes must not classify smuggled error/object/usage/finish_reason fields.
		smuggledAll := []byte(`data: {"devshard_meta":{},"error":{"message":"smuggled"},"object":"error","usage":{"completion_tokens":1},"choices":[{"finish_reason":"stop","delta":{"content":"smuggled"}}]}` + "\n\n")
		sc := scanSSE(smuggledAll)
		require.Equal(t, sseClass{kind: sseProtocol}, sc)
		require.Zero(t, ContentTokens(smuggledAll))

		escapedReceipt := []byte(`data: {"\u0064evshard_receipt":{},"choices":[{"delta":{"content":"smuggled"}}]}` + "\n\n")
		require.Equal(t, sseClass{kind: sseProtocol}, scanSSE(escapedReceipt))
		require.Zero(t, ContentTokens(escapedReceipt))

		// Mentioning devshard_meta inside content text is normal content, not a protocol envelope.
		normalMention := []byte(`data: {"choices":[{"delta":{"content":"devshard_meta"}}]}` + "\n\n")
		require.Equal(t, sseContent, classifySSE(normalMention))
		require.Equal(t, 1, ContentTokens(normalMention))
	})
}

func contentEvent(token string) string {
	return fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", token)
}

func contentMarker(token string) string {
	return fmt.Sprintf("\"content\":%q", token)
}

func driveTokens(t *testing.T, schedule *host.ChatFrameSchedule, n int, done bool) (*signing.Secp256k1Signer, []scheduleFrame) {
	t.Helper()
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(schedule, key, &frames)
	for i := 1; i <= n; i++ {
		require.NoError(t, relaySSELines(contentEvent(fmt.Sprintf("t%d", i)), sink))
	}
	if done {
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	}
	require.NoError(t, sink.Close())
	return key, frames
}

func errorMissForwardedLines(t *testing.T, done bool) (*completionapi.ExecutorResponseProcessor, []string) {
	t.Helper()
	processor := completionapi.NewExecutorResponseProcessor("devshard-escrow-1-1", false)
	processor.SetLogprobsOptimization(nil, true)
	raw := []string{
		`data: {"id":"seed","object":"chat.completion.chunk","created":1,"model":"stub-model","prompt_token_ids":[11,22],"choices":[{"index":0,"delta":{"role":"assistant"},"logprobs":null}],"usage":{"prompt_tokens":80,"completion_tokens":0}}`,
		`data: {"error":{"code":500,"message":"engine core refused after the role chunk","type":"InternalServerError"},"id":"seed"}`,
	}
	if done {
		raw = append(raw, "data: [DONE]")
	}
	lines := make([]string, 0, len(raw))
	for _, event := range raw {
		forwarded, err := processor.ProcessStreamedResponse(event)
		require.NoError(t, err)
		lines = append(lines, forwarded)
	}
	return processor, lines
}

// A normal vLLM stream starts with a role-only delta and no usage. That line
// is not a content token, but ProcessStreamedResponse still hashes it into
// the served envelope; the signed sink must forward it or the gateway's
// received hash never binds.
// Test flow:
//  1. Forward a role line, content, finish_reason, and [DONE], once as one write and once as separate flushes.
//  2. Assert the role line stays on the wire, the served hash matches, and the stream verifies.
func TestChatFrameSink_RoleOnlyBindsTheServedHash(t *testing.T) {
	for _, separate := range []bool{true, false} {
		name := "one write"
		if separate {
			name = "separate flushes"
		}
		t.Run(name, func(t *testing.T) {
			processor, lines := successfulRoleForwardedLines(t)
			key, frames := driveForwardedLines(t, lines, separate)
			text := inflateSent(t, sentOnly(frames))
			require.Contains(t, text, `"role":"assistant"`)
			require.Contains(t, text, contentMarker("Hi"))
			require.Contains(t, text, `"finish_reason":"stop"`)
			require.Contains(t, text, "data: [DONE]")
			assertServedHash(t, processor, frames)
			_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
			require.Empty(t, check.Invalid)
			require.False(t, check.TokenCountMismatch)
			require.Equal(t, uint64(1), check.ContentTokens)
			require.False(t, check.DoneWithoutFinish)
		})
	}
}

func successfulRoleForwardedLines(t *testing.T) (*completionapi.ExecutorResponseProcessor, []string) {
	t.Helper()
	processor := completionapi.NewExecutorResponseProcessor("devshard-escrow-1-1", false)
	processor.SetLogprobsOptimization(nil, true)
	raw := []string{
		// Pure role-only: no usage. classifySSE ignores it as a token.
		`data: {"id":"seed","object":"chat.completion.chunk","created":1,"model":"stub-model","choices":[{"index":0,"delta":{"role":"assistant"},"logprobs":null}]}`,
		`data: {"id":"seed","object":"chat.completion.chunk","created":1,"model":"stub-model","choices":[{"index":0,"delta":{"content":"Hi"},"logprobs":null}]}`,
		`data: {"id":"seed","object":"chat.completion.chunk","created":1,"model":"stub-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":1}}`,
		"data: [DONE]",
	}
	lines := make([]string, 0, len(raw))
	for _, event := range raw {
		forwarded, err := processor.ProcessStreamedResponse(event)
		require.NoError(t, err)
		lines = append(lines, forwarded)
	}
	return processor, lines
}

func driveForwardedLines(t *testing.T, lines []string, separate bool) (*signing.Secp256k1Signer, []scheduleFrame) {
	t.Helper()
	key := testutil.MustGenerateKey(t)
	var frames []scheduleFrame
	sink := newScheduleSink(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, key, &frames)
	if separate {
		for _, line := range lines {
			require.NoError(t, relaySSELines(line+"\n\n", sink))
		}
	} else {
		var body strings.Builder
		for _, line := range lines {
			body.WriteString(line)
			body.WriteString("\n\n")
		}
		_, err := sink.Write([]byte(body.String()))
		require.NoError(t, err)
	}
	require.NoError(t, sink.Close())
	return key, frames
}

func assertErrorThenDone(t *testing.T, key *signing.Secp256k1Signer, frames []scheduleFrame) {
	t.Helper()
	chunks := contentChunks(t, frames)
	require.GreaterOrEqual(t, len(chunks), 2)
	require.Contains(t, chunks[0].text, "engine core refused after the role chunk")
	require.NotContains(t, chunks[0].text, "[DONE]")
	require.NotEmpty(t, chunks[0].frame.sig)
	require.Zero(t, chunks[0].frame.tokens)
	require.Equal(t, "data: [DONE]\n\n", chunks[1].text)
	require.NotEmpty(t, chunks[1].frame.sig)
	require.Zero(t, chunks[1].frame.tokens)
	if len(frames) > chunks[1].end+1 {
		last := frames[len(frames)-1]
		require.Empty(t, last.sig)
		require.Equal(t, chunks[1].frame.streamBytes, last.streamBytes)
	}
	_, check := verifyFrames(t, sentOnly(frames), func(addr string) bool { return addr == key.Address() })
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(2), check.Signed)
	require.False(t, check.DoneWithoutFinish)
}

func assertServedHash(t *testing.T, processor *completionapi.ExecutorResponseProcessor, frames []scheduleFrame) {
	t.Helper()
	served, err := processor.GetServedHash()
	require.NoError(t, err)
	payload, err := streamevidence.Payload(streamevidence.DataLines([]byte(inflateSent(t, sentOnly(frames)))))
	require.NoError(t, err)
	sum := sha256.Sum256(payload)
	require.Equal(t, served[:], sum[:], "the gateway payload must match the served hash")
}

func sentOnly(frames []scheduleFrame) []sentFrame {
	out := make([]sentFrame, len(frames))
	for i, f := range frames {
		out[i] = f.sentFrame
	}
	return out
}

func inflateSent(t *testing.T, frames []sentFrame) string {
	t.Helper()
	if len(frames) == 0 {
		return ""
	}
	var raw bytes.Buffer
	for _, f := range frames {
		raw.Write(f.chunk)
	}
	zr, err := gzip.NewReader(&raw)
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		require.NoError(t, err)
	}
	return string(out)
}

func contentChunks(t *testing.T, frames []scheduleFrame) []textChunk {
	t.Helper()
	var out []textChunk
	prev := ""
	sent := sentOnly(frames)
	for i := range frames {
		cur := inflateSent(t, sent[:i+1])
		if cur == prev {
			continue
		}
		require.True(t, strings.HasPrefix(cur, prev), "chunk %d", i)
		out = append(out, textChunk{text: cur[len(prev):], frame: frames[i], end: i})
		prev = cur
	}
	return out
}

func requireContentHash(t *testing.T, key *signing.Secp256k1Signer, tokenCount uint64, frames []scheduleFrame, end int, sig []byte) {
	t.Helper()
	full := inflateSent(t, sentOnly(frames[:end+1]))
	var events [][]byte
	for rest := []byte(full); len(rest) > 0; {
		i := indexSSEEventEnd(rest)
		require.Greater(t, i, 0)
		events = append(events, append([]byte(nil), rest[:i]...))
		rest = rest[i:]
	}
	prev := types.ChatFrameSeed("escrow-1", 1, testPromptHash)
	eventIdx := 0
	var lastPreimage []byte
	for _, frame := range frames[:end+1] {
		if len(frame.sig) == 0 {
			continue
		}
		n := len(frame.chunkTokenCounts)
		require.Greater(t, n, 0)
		require.GreaterOrEqual(t, len(events), eventIdx+n)
		group := make([][]byte, n)
		for i := 0; i < n; i++ {
			group[i] = types.ChatFrameEventHash(events[eventIdx+i])
		}
		eventIdx += n
		contentHash := types.ChatFrameCombine(prev, group)
		preimage, err := chatFramePreimage("escrow-1", 1, contentHash, frame.tokens, frame.chunkTokenCounts)
		require.NoError(t, err)
		require.True(t, signing.VerifyCompact(key.PublicKeyBytes(), preimage, frame.sig),
			"signature at token_count=%d", frame.tokens)
		prev = contentHash
		lastPreimage = preimage
	}
	require.Equal(t, len(events), eventIdx, "signed windows cover every finished event in the prefix")
	require.True(t, signing.VerifyCompact(key.PublicKeyBytes(), lastPreimage, sig))
	require.Equal(t, tokenCount, frames[end].tokens)
}

// Test flow:
//  1. Close a verified stream through CloseWithContext with both a single-address hook and a multi-candidate hook.
//  2. Assert the multi-candidate hook runs once, receives the caller context, and Signed is counted.
func TestChatFrameVerifier_CloseWithContextCallsAuthorizedAnyOnce(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	ev := contentEvent("hi")
	signer.add([]byte(ev))
	signer.endEvent(1)
	sig, n, counts, err := signer.sign(1)
	require.NoError(t, err)

	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "marker")

	singleCalls := 0
	anyCalls := 0
	var gotAddrs []string
	var gotCtx context.Context

	rpcClient := &RPCClient{HTTPClient: &HTTPClient{escrowID: "escrow-1"}}
	v, err := rpcClient.chatFrameVerifier(host.HostRequest{
		Nonce:      1,
		Payload:    &host.InferencePayload{},
		PromptHash: testPromptHash,
		FrameSignerAllowed: func(string) bool {
			singleCalls++
			return false
		},
		FrameSignerAllowedAny: func(callCtx context.Context, addrs []string) bool {
			anyCalls++
			gotCtx = callCtx
			gotAddrs = append([]string(nil), addrs...)
			for _, addr := range addrs {
				if addr == key.Address() {
					return true
				}
			}
			return false
		},
	})
	require.NoError(t, err)
	require.NotNil(t, v)
	v.Frame(sig, n, 1, testChunkTime, counts)
	v.Write([]byte(ev))
	v.NoteEvent([]byte(ev))
	v.CloseWithContext(ctx)

	check := v.Check()
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(1), check.Signed)
	require.Equal(t, 1, anyCalls, "authorizedAny must be called once with all recovered candidates")
	require.Zero(t, singleCalls, "single-address callback must not be called when authorizedAny is set")
	require.Len(t, gotAddrs, 2, "single signature recovers two candidates")
	require.Contains(t, gotAddrs, key.Address())
	require.Equal(t, "marker", gotCtx.Value(ctxKey{}))

	// chatFrameVerifier also succeeds when only FrameSignerAllowedAny is set.
	vOnlyAny, err := rpcClient.chatFrameVerifier(host.HostRequest{
		Nonce:                 1,
		Payload:               &host.InferencePayload{},
		PromptHash:            testPromptHash,
		FrameSignerAllowedAny: func(context.Context, []string) bool { return true },
	})
	require.NoError(t, err)
	require.NotNil(t, vOnlyAny)
}

// Test flow:
//  1. Verify a signed window that ends on a stray blank line, and abort a stream before the unread signatures arrive.
//  2. Assert the exact window settles, and an early abort keeps signatures already covered by noted bytes.
func TestChatFrameVerifier_ExactWindowSettlementAndEarlyAbort(t *testing.T) {
	t.Run("stray blank line at signed event 1 boundary", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []sentFrame
		sink := newRecordingSink(&frames)
		sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

		ev1 := contentEvent("a")
		ev2 := contentEvent("b")
		done := "data: [DONE]\n\n"

		// Flush event 1 with a trailing stray "\n" so Frame 1's streamBytes
		// advances 1 byte past event 1; parseSSEResponse holds the lone "\n"
		// until event 2 finishes, so NoteEvent classifies event 2 before
		// Frame 1's cursor is reached.
		_, err := sink.Write([]byte(ev1 + "\n"))
		require.NoError(t, err)
		require.NoError(t, sink.FlushNow())
		require.Len(t, frames, 1)
		require.Equal(t, uint64(len(ev1)+1), frames[0].streamBytes)
		require.Equal(t, uint64(1), frames[0].tokenCount)
		require.Equal(t, []uint64{1}, frames[0].chunkTokenCounts)

		_, err = sink.Write([]byte(ev2 + done))
		require.NoError(t, err)
		require.NoError(t, sink.Close())

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
		gz, err := gzip.NewReader(&frameFeed{frames: frames, verifier: v})
		require.NoError(t, err)
		cr := &countingReader{r: gz, frames: v}
		_, err = (&HTTPClient{}).parseSSEResponse(context.Background(), 1, cr, io.Discard, nil)
		require.NoError(t, err)
		require.NoError(t, gz.Close())
		v.CloseWithContext(context.Background())

		check := v.Check()
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(2), check.Signed)
		require.Equal(t, []uint64{1, 2}, check.TokenCounts)
		require.Equal(t, uint64(2), check.TokenCount)
		require.Equal(t, uint64(2), check.ContentTokens)
	})

	t.Run("trailing stray blank line at normal EOF", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []sentFrame
		sink := newRecordingSink(&frames)
		sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

		_, err := sink.Write([]byte("data: {\"devshard_receipt\":{}}\n\n"))
		require.NoError(t, err)
		require.NoError(t, sink.FlushNow())
		_, err = sink.Write([]byte(contentEvent("a") + "\n"))
		require.NoError(t, err)
		require.NoError(t, sink.Close())

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
		gz, err := gzip.NewReader(&frameFeed{frames: frames, verifier: v})
		require.NoError(t, err)
		cr := &countingReader{r: gz, frames: v}
		_, err = (&HTTPClient{}).parseSSEResponse(context.Background(), 1, cr, io.Discard, nil)
		require.NoError(t, err)
		require.NoError(t, gz.Close())
		v.CloseWithContext(context.Background())

		check := v.Check()
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(2), check.Signed)
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
	})

	buildMultiSigFrames := func(t *testing.T, key signing.Signer) []sentFrame {
		t.Helper()
		var frames []sentFrame
		sink := newRecordingSink(&frames)
		sink.SignFrames(&host.ChatFrameSchedule{Join: 2, SignEvery: 4}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))
		require.NoError(t, relaySSELines("data: {\"devshard_receipt\":{}}\n\n", sink))
		require.NoError(t, sink.FlushNow())
		for i := 1; i <= 20; i++ {
			require.NoError(t, relaySSELines(vllmTokenEvent(i, fmt.Sprintf(" tok%d", i)), sink))
		}
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())
		require.GreaterOrEqual(t, signedCount(frames), 3)
		return frames
	}

	runChatStream := func(t *testing.T, frames []sentFrame, cfg ClientConfig, v *ChatFrameVerifier) (*host.HostResponse, error) {
		t.Helper()
		srv := startScriptChatServer(t, func(ctx context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error {
			for _, f := range frames {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := stream.Send(&rpcpb.ChatFrame{
					Chunk:            f.chunk,
					Sig:              f.sig,
					StreamBytes:      f.streamBytes,
					TokenCount:       f.tokenCount,
					TimestampUnixMs:  f.timestamp,
					EventTokenCounts: f.chunkTokenCounts,
				}); err != nil {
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
		defer func() { require.NoError(t, cs.Close()) }()

		rpc := &RPCClient{HTTPClient: &HTTPClient{escrowID: "escrow-1", config: cfg}}
		return rpc.parseChatStream(ctx, 1, cs, io.Discard, nil, v, nil)
	}

	t.Run("early abort with unread bufio.Reader bytes", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		frames := buildMultiSigFrames(t, key)

		cfg := DefaultClientConfig()
		// Past the signature at token 11, short of the tail.
		cfg.MaxSSEStreamBytes = 2800
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })

		res, err := runChatStream(t, frames, cfg, v)
		require.ErrorIs(t, err, ErrSSEStreamTooLarge)
		require.NotNil(t, res)
		require.Greater(t, v.streamBytes, uint64(2800), "bufio.Reader must read ahead past the abort point")

		check := res.ChatFrames
		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Positive(t, check.Signed, "signatures verified before abort must still be authorized")
		require.Equal(t, check.TokenCount, check.ContentTokens)
		require.Positive(t, check.ContentTokens)
	})

	t.Run("early abort still rejects unauthorized signer", func(t *testing.T) {
		impostor := testutil.MustGenerateKey(t)
		expected := testutil.MustGenerateKey(t)
		frames := buildMultiSigFrames(t, impostor)

		cfg := DefaultClientConfig()
		cfg.MaxSSEStreamBytes = 1200
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == expected.Address() })

		res, err := runChatStream(t, frames, cfg, v)
		require.ErrorIs(t, err, ErrSSEStreamTooLarge)
		require.NotNil(t, res)
		require.Contains(t, res.ChatFrames.Invalid, "not the executor")
		require.Zero(t, res.ChatFrames.Signed)
	})

	t.Run("normal EOF still fails signature beyond stream", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		frames := buildMultiSigFrames(t, key)
		for i := len(frames) - 1; i >= 0; i-- {
			if len(frames[i].sig) > 0 {
				frames[i].streamBytes += 10
				break
			}
		}

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
		res, err := runChatStream(t, frames, DefaultClientConfig(), v)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Contains(t, res.ChatFrames.Invalid, "before the")
	})
}

// Test flow:
//  1. Sign a three-event window whose second count is 0, and a later window with the same lie.
//  2. Assert TokenCountEvent names the lying event in that window.
func TestChatFrameVerifier_ReportsMismatchedEventIndex(t *testing.T) {
	t.Run("design doc 3-event window with event 2 lie", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		events := []string{contentEvent("a"), contentEvent("b"), contentEvent("c")}
		claimed := []uint64{1, 0, 1}
		signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
		var stream bytes.Buffer
		for i, ev := range events {
			stream.WriteString(ev)
			signer.add([]byte(ev))
			signer.endEvent(claimed[i])
		}
		sig, streamBytes, counts, err := signer.sign(2)
		require.NoError(t, err)
		require.Equal(t, claimed, counts)

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
		v.Frame(sig, streamBytes, 2, testChunkTime, counts)
		v.Write(stream.Bytes())
		noteFinishedEvents(v, stream.Bytes())
		v.Close()

		check := v.Check()
		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(1), check.Signed)
		require.True(t, check.TokenCountMismatch)
		require.Equal(t, uint64(2), check.TokenCount)
		require.Equal(t, uint64(3), check.ContentTokens)
		require.Equal(t, 2, check.TokenCountEvent)
		require.Equal(t, uint64(0), check.TokenCountEventClaimed)
		require.Equal(t, uint64(1), check.TokenCountEventActual)
	})

	t.Run("matching-sum per-event lie reports first mismatched event", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		roleOnly := `data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n"
		events := []string{contentEvent("a"), contentEvent("b"), roleOnly}
		claimed := []uint64{1, 0, 1}
		signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
		var stream bytes.Buffer
		for i, ev := range events {
			stream.WriteString(ev)
			signer.add([]byte(ev))
			signer.endEvent(claimed[i])
		}
		sig, streamBytes, counts, err := signer.sign(2)
		require.NoError(t, err)

		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
		v.Frame(sig, streamBytes, 2, testChunkTime, counts)
		v.Write(stream.Bytes())
		noteFinishedEvents(v, stream.Bytes())
		v.Close()

		check := v.Check()
		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(1), check.Signed)
		require.True(t, check.TokenCountMismatch)
		require.Equal(t, uint64(2), check.TokenCount)
		require.Equal(t, uint64(2), check.ContentTokens)
		require.Equal(t, 2, check.TokenCountEvent)
		require.Equal(t, uint64(0), check.TokenCountEventClaimed)
		require.Equal(t, uint64(1), check.TokenCountEventActual)
	})

	t.Run("cumulative-only mismatch leaves TokenCountEvent zero", func(t *testing.T) {
		v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, nil)
		v.settledActualTokens = 6
		v.noteVerifiedCount(9, []uint64{1, 1}, []uint64{1, 1})

		check := v.Check()
		require.True(t, check.TokenCountMismatch)
		require.Equal(t, uint64(9), check.TokenCount)
		require.Equal(t, uint64(8), check.ContentTokens)
		require.Zero(t, check.TokenCountEvent)
		require.Zero(t, check.TokenCountEventClaimed)
		require.Zero(t, check.TokenCountEventActual)
	})
}

// Test flow:
//  1. Write 16,385 keepalive comments, one content token, and [DONE] on a signed sink.
//  2. Assert frames leave before [DONE], and the open event window never exceeds the verifier ceiling.
//  3. Replay the frames and assert the verifier accepts the stream.
func TestChatFrameSink_NonContentFlushesBeforeEventWindow(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 61}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))

	for i := 0; i < maxEventsPerSignature+1; i++ {
		require.NoError(t, relaySSELines(": keepalive\n\n", sink))
		require.LessOrEqual(t, len(sink.signer.group), maxEventsPerSignature)
	}
	require.NoError(t, relaySSELines(contentEvent("x"), sink))
	require.LessOrEqual(t, len(sink.signer.group), maxEventsPerSignature)
	beforeDone := len(frames)
	require.Greater(t, beforeDone, 0)
	signed := 0
	for _, frame := range frames[:beforeDone] {
		if len(frame.sig) > 0 {
			signed++
		}
	}
	require.Greater(t, signed, 0)
	require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
	require.NoError(t, sink.Close())

	srv := startScriptChatServer(t, func(_ context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error {
		for _, frame := range frames {
			if err := stream.Send(&rpcpb.ChatFrame{
				Chunk:            frame.chunk,
				Sig:              frame.sig,
				StreamBytes:      frame.streamBytes,
				TokenCount:       frame.tokenCount,
				TimestampUnixMs:  frame.timestamp,
				EventTokenCounts: frame.chunkTokenCounts,
			}); err != nil {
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
	defer func() { require.NoError(t, cs.Close()) }()

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
		return addr == key.Address()
	})
	rpc := &RPCClient{HTTPClient: &HTTPClient{config: DefaultClientConfig()}}
	_, err = rpc.parseChatStream(ctx, 1, cs, io.Discard, nil, v, nil)
	require.NoError(t, err)
	require.Empty(t, v.Check().Invalid)
}

// replaySignedChatFrames feeds sink frames through the gateway read path.
func replaySignedChatFrames(t *testing.T, frames []sentFrame, allow func(string) bool) host.ChatFrameCheck {
	t.Helper()
	srv := startScriptChatServer(t, func(_ context.Context, stream *connect.ServerStream[rpcpb.ChatFrame]) error {
		for _, frame := range frames {
			if err := stream.Send(&rpcpb.ChatFrame{
				Chunk:            frame.chunk,
				Sig:              frame.sig,
				StreamBytes:      frame.streamBytes,
				TokenCount:       frame.tokenCount,
				TimestampUnixMs:  frame.timestamp,
				EventTokenCounts: frame.chunkTokenCounts,
			}); err != nil {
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
	defer func() { require.NoError(t, cs.Close()) }()
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, allow)
	rpc := &RPCClient{HTTPClient: &HTTPClient{config: DefaultClientConfig()}}
	_, err = rpc.parseChatStream(ctx, 1, cs, io.Discard, nil, v, nil)
	require.NoError(t, err)
	return v.Check()
}

// Test flow:
//  1. Sign one 1.5 MiB answer and [DONE]. Frame records the signature before that chunk is decompressed.
//  2. Sign one content token, then enough empty deltas to pass 16,384 events, then a second token and [DONE].
//  3. Replay both through parseChatStream and assert the verifier accepts them.
func TestChatFrameSink_LargeFrameStillVerifies(t *testing.T) {
	t.Run("non-streaming answer", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []sentFrame
		sink := newRecordingSink(&frames)
		sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 61}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))
		pad := strings.Repeat("y", 3<<19)
		body := fmt.Sprintf("data: {\"choices\":[{\"message\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", pad)
		_, err := sink.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, sink.FlushErr())
		require.NoError(t, sink.Close())

		var cursor uint64
		for _, frame := range frames {
			if len(frame.sig) > 0 && frame.streamBytes > cursor {
				cursor = frame.streamBytes
			}
		}
		require.Greater(t, cursor, uint64(maxChatFrameNewlineFreeScan))

		check := replaySignedChatFrames(t, frames, func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.NotZero(t, check.Signed)
		require.Equal(t, uint64(1), check.ContentTokens)
	})

	t.Run("empty deltas behind a held token", func(t *testing.T) {
		key := testutil.MustGenerateKey(t)
		var frames []sentFrame
		sink := newRecordingSink(&frames)
		sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 61}, NewChatFrameSigner(key, "escrow-1", 1, testPromptHash))
		require.NoError(t, relaySSELines(vllmTokenEvent(1, "a"), sink))
		empty := strings.Replace(vllmTokenEvent(2, "b"), `"content":"b"`, `"content":""`, 1)
		for range maxEventsPerSignature {
			require.NoError(t, relaySSELines(empty, sink))
		}
		require.NoError(t, relaySSELines(vllmTokenEvent(3, "c"), sink))
		require.NoError(t, relaySSELines("data: [DONE]\n\n", sink))
		require.NoError(t, sink.Close())

		var cursor uint64
		for _, frame := range frames {
			if len(frame.sig) > 0 && frame.streamBytes > cursor {
				cursor = frame.streamBytes
			}
		}
		require.Greater(t, cursor, uint64(maxChatFrameNewlineFreeScan))

		check := replaySignedChatFrames(t, frames, func(addr string) bool { return addr == key.Address() })
		require.Empty(t, check.Invalid)
		require.NotZero(t, check.Signed)
		require.Equal(t, uint64(2), check.ContentTokens)
	})
}
