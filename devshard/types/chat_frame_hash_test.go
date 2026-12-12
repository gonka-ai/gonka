package types

import (
	"bytes"
	"testing"
)

func TestChatFrameCombine_OpensOneChunk(t *testing.T) {
	seed := ChatFrameSeed("escrow-1", 7, []byte("prompt"))
	chunks := [][]byte{
		[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"),
		[]byte("data: {\"choices\":[{\"delta\":{}}]}\n\n"),
		[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"c\"}}]}\n\n"),
	}
	const timestamp int64 = 1_700_000_000_000
	hashes := make([][]byte, len(chunks))
	for i, chunk := range chunks {
		hashes[i] = ChatFrameChunkHash(chunk, timestamp+int64(i))
	}
	full := ChatFrameCombine(seed, hashes)

	opened := [][]byte{
		hashes[0],
		ChatFrameChunkHash(chunks[1], timestamp+1),
		hashes[2],
	}
	if !bytes.Equal(full, ChatFrameCombine(seed, opened)) {
		t.Fatal("opening the middle chunk from its bytes must reach the signed hash")
	}
	opened[1][0] ^= 0xff
	if bytes.Equal(full, ChatFrameCombine(seed, opened)) {
		t.Fatal("a different middle chunk must not reach the signed hash")
	}
	if bytes.Equal(hashes[1], ChatFrameChunkHash(chunks[1], timestamp)) {
		t.Fatal("a different timestamp must change the chunk hash")
	}
}

func TestChatFrameCombine_LowAllocs(t *testing.T) {
	seed := ChatFrameSeed("escrow-1", 7, []byte("prompt"))
	hashes := make([][]byte, 4096)
	for i := range hashes {
		h := make([]byte, 32)
		h[0] = byte(i)
		h[1] = byte(i >> 8)
		hashes[i] = h
	}
	var out []byte
	allocs := testing.AllocsPerRun(20, func() {
		out = ChatFrameCombine(seed, hashes)
	})
	if len(out) != 32 {
		t.Fatalf("digest len = %d, want 32", len(out))
	}
	if allocs > 5 {
		t.Fatalf("ChatFrameCombine(4096) allocs/op = %.1f, want <= 5", allocs)
	}
}

func BenchmarkChatFrameCombine_4096(b *testing.B) {
	seed := ChatFrameSeed("escrow-1", 7, []byte("prompt"))
	hashes := make([][]byte, 4096)
	for i := range hashes {
		h := make([]byte, 32)
		h[0] = byte(i)
		h[1] = byte(i >> 8)
		hashes[i] = h
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink []byte
	for i := 0; i < b.N; i++ {
		sink = ChatFrameCombine(seed, hashes)
	}
	_ = sink
}
