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

func TestRevealedChunkCap_ClampsLikeTheSigner(t *testing.T) {
	cases := []struct {
		join uint32
		want int
	}{
		{join: 0, want: int(DefaultChatFrameJoin) * ChatGzipCoalesceMax},
		{join: 2, want: 2 * ChatGzipCoalesceMax},
		{join: DefaultChatFrameJoin, want: int(DefaultChatFrameJoin) * ChatGzipCoalesceMax},
		{join: 10, want: 10 * ChatGzipCoalesceMax},
		{join: MaxChatFrameJoin, want: int(MaxChatFrameJoin) * ChatGzipCoalesceMax},
		{join: 80, want: int(MaxChatFrameJoin) * ChatGzipCoalesceMax},
	}
	for _, tc := range cases {
		if got := ClampedChatFrameJoin(tc.join); int(got)*ChatGzipCoalesceMax != tc.want {
			t.Fatalf("join %d clamps to %d, cap want %d", tc.join, got, tc.want)
		}
		if got := RevealedChunkCap(tc.join); got != tc.want {
			t.Fatalf("RevealedChunkCap(%d) = %d, want %d", tc.join, got, tc.want)
		}
	}
	if RevealedChunkCap(80) != RevealedChunkCap(MaxChatFrameJoin) {
		t.Fatal("a join above 64 must use the signer maximum, not the default")
	}
}
