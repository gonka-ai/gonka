package transport

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
)

// Test flow:
//  1. Queue a signature and event counts, then overwrite the caller's buffers before verify.
//  2. Assert the verifier still accepts the copied signature and counts.
func TestChatFrameVerifier_FrameCopiesSigBuffer(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	ev := []byte(vllmTokenEvent(1, "hello"))

	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add(ev)
	signer.endEvent(1)
	sig, streamBytes, counts, err := signer.sign(1)
	require.NoError(t, err)
	require.Len(t, sig, signing.CompactSignatureSize)

	mutableSig := append([]byte(nil), sig...)
	mutableCounts := append([]uint64(nil), counts...)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
		return addr == key.Address()
	})
	v.Frame(mutableSig, streamBytes, 1, testChunkTime, mutableCounts)

	// Mutate caller-owned buffers before Write/NoteEvent/Close verify the pending sig.
	for i := range mutableSig {
		mutableSig[i] = 0xAA
	}
	for i := range mutableCounts {
		mutableCounts[i] = 99
	}

	v.Write(ev)
	v.NoteEvent(ev)
	v.Close()

	check := v.Check()
	require.Empty(t, check.Invalid)
	require.Equal(t, uint64(1), check.Signed)
	require.False(t, check.TokenCountMismatch)
	require.Equal(t, uint64(1), check.ContentTokens)
}

// Test flow:
//  1. Compress two streams through pooled gzip writers, including a double Close.
//  2. Assert each stream inflates to its own bytes and a write after Close fails.
func TestChatGzipEmitter_PooledWriterIsolation(t *testing.T) {
	runStream := func(t *testing.T, parts []string) string {
		t.Helper()
		var chunks [][]byte
		e := NewChatGzipEmitter(func(chunk []byte) error {
			chunks = append(chunks, append([]byte(nil), chunk...))
			return nil
		})
		for _, p := range parts {
			_, err := e.Write([]byte(p))
			require.NoError(t, err)
			require.NoError(t, e.Flush())
		}
		require.NoError(t, e.Close())
		// Double close must be a safe no-op and never double-pool.
		require.NoError(t, e.Close())
		_, err := e.Write([]byte("after-close"))
		require.ErrorIs(t, err, io.ErrClosedPipe)
		require.ErrorIs(t, e.Flush(), io.ErrClosedPipe)
		return gzipConcat(t, chunks)
	}

	// Stream 1: normal multi-flush stream.
	parts1 := []string{
		vllmTokenEvent(1, "alpha"),
		vllmTokenEvent(2, "beta"),
		"data: [DONE]\n\n",
	}
	want1 := parts1[0] + parts1[1] + parts1[2]
	require.Equal(t, want1, runStream(t, parts1))

	// Unwritten Close(): emits nothing and cleanly returns writer to pool.
	unwrittenEmits := 0
	eEmpty := NewChatGzipEmitter(func([]byte) error {
		unwrittenEmits++
		return errors.New("must not emit")
	})
	require.NoError(t, eEmpty.Close())
	require.NoError(t, eEmpty.Close())
	require.Zero(t, unwrittenEmits)

	// Error path: send fails during Flush and Close without poisoning pool.
	sendBoom := errors.New("stream send failed")
	eErr := NewChatGzipEmitter(func([]byte) error {
		return sendBoom
	})
	_, err := eErr.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"err-stream\"}}]}\n\n"))
	require.NoError(t, err)
	require.ErrorIs(t, eErr.Flush(), sendBoom)
	require.ErrorIs(t, eErr.Close(), sendBoom)
	require.NoError(t, eErr.Close())

	// Stream 2: distinct payload must decompress cleanly with zero contamination.
	parts2 := []string{
		vllmTokenEvent(100, "gamma"),
		vllmTokenEvent(101, "delta-unique-payload"),
		"data: [DONE]\n\n",
	}
	want2 := parts2[0] + parts2[1] + parts2[2]
	got2 := runStream(t, parts2)
	require.Equal(t, want2, got2)
	require.NotContains(t, got2, "alpha")
	require.NotContains(t, got2, "err-stream")

	t.Run("concurrent_pool_isolation", func(t *testing.T) {
		const workers = 8
		const iters = 20
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func(worker int) {
				defer wg.Done()
				for i := 0; i < iters; i++ {
					switch i % 4 {
					case 0:
						e := NewChatGzipEmitter(func([]byte) error { return nil })
						_ = e.Close()
						_ = e.Close()
					case 1:
						e := NewChatGzipEmitter(func([]byte) error { return sendBoom })
						_, _ = e.Write([]byte(fmt.Sprintf("err-w%d-i%d\n", worker, i)))
						_ = e.Flush()
						_ = e.Close()
					default:
						var chunks [][]byte
						e := NewChatGzipEmitter(func(chunk []byte) error {
							chunks = append(chunks, append([]byte(nil), chunk...))
							return nil
						})
						var want bytes.Buffer
						for k := 0; k < 3; k++ {
							line := vllmTokenEvent(worker*1000+i*10+k, fmt.Sprintf("w%d-i%d-k%d", worker, i, k))
							want.WriteString(line)
							_, werr := e.Write([]byte(line))
							require.NoError(t, werr)
							require.NoError(t, e.Flush())
						}
						require.NoError(t, e.Close())
						require.Equal(t, want.String(), gzipConcat(t, chunks))
					}
				}
			}(w)
		}
		wg.Wait()
	})
}

func sampleLogprobsSSEEvent() []byte {
	return []byte(`data: {"id":"chatcmpl-00000042","object":"chat.completion.chunk","created":1730000000,"model":"Qwen/Qwen3-235B-A22B-Instruct-2507-FP8","choices":[{"index":0,"delta":{"content":" optimization"},"logprobs":{"content":[{"token":" optimization","logprob":-0.123456,"bytes":[32,111,112,116,105,109,105,122,97,116,105,111,110],"top_logprobs":[{"token":" optimization","logprob":-0.123456,"bytes":[32,111,112,116,105,109,105,122,97,116,105,111,110]},{"token":" performance","logprob":-2.345678,"bytes":[32,112,101,114,102,111,114,109,97,110,99,101]},{"token":" throughput","logprob":-3.456789,"bytes":[32,116,104,114,111,117,103,104,112,117,116]},{"token":" efficiency","logprob":-4.56789,"bytes":[32,101,102,102,105,99,105,101,110,99,121]},{"token":" tuning","logprob":-5.678901,"bytes":[32,116,117,110,105,110,103]}]}]},"finish_reason":null}]}` + "\n\n")
}

func BenchmarkScanSSE_LogprobsEvent(b *testing.B) {
	ev := sampleLogprobsSSEEvent()
	b.ReportAllocs()
	b.ResetTimer()
	var sink sseClass
	for i := 0; i < b.N; i++ {
		sink = scanSSE(ev)
	}
	_ = sink
}
