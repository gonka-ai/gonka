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
