package types

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"io"
)

// ChatFrameSeed is the digest that starts an event-hash chain. It binds the
// escrow, the inference, and the prompt. The first signature's content hash
// is ChatFrameCombine of this seed and the event hashes it covers.
func ChatFrameSeed(escrowID string, inferenceID uint64, promptHash []byte) []byte {
	h := sha256.New()
	var buf [sha256.Size]byte
	lenBuf := buf[:8:8]
	writeChatFramePrefixedString(h, lenBuf, DomainChatFrame)
	writeChatFramePrefixedString(h, lenBuf, escrowID)
	binary.BigEndian.PutUint64(lenBuf, inferenceID)
	h.Write(lenBuf)
	writeChatFramePrefixed(h, lenBuf, promptHash)
	return h.Sum(buf[:0])
}

// ChatFrameEventHash is the digest of one finished SSE event (bytes through
// its terminating blank line). Gzip frames are transport only; spills of an
// unfinished event do not get their own hash — the full event is hashed once
// when it completes.
func ChatFrameEventHash(event []byte) []byte {
	sum := sha256.Sum256(event)
	return sum[:]
}

// ChatFrameChunkHash is retained for tests and older call sites that still
// name a closed byte range. New attestation uses ChatFrameEventHash.
func ChatFrameChunkHash(chunk []byte, timestampUnixMs int64) []byte {
	h := sha256.New()
	var buf [sha256.Size]byte
	lenBuf := buf[:8:8]
	h.Write(chunk)
	binary.BigEndian.PutUint64(lenBuf, uint64(timestampUnixMs))
	h.Write(lenBuf)
	return h.Sum(buf[:0])
}

// ChatFrameCombine binds a signature to every finished SSE event since the
// previous signature. prev is the previous content hash, or ChatFrameSeed for
// the first signature. Each later signature chains to that content hash, so
// the newest signature still covers the whole prefix. A proof opens one event
// and carries the other events as these 32-byte hashes.
func ChatFrameCombine(prev []byte, eventHashes [][]byte) []byte {
	h := sha256.New()
	var buf [sha256.Size]byte
	lenBuf := buf[:8:8]
	writeChatFramePrefixed(h, lenBuf, prev)
	for _, eventHash := range eventHashes {
		writeChatFramePrefixed(h, lenBuf, eventHash)
	}
	return h.Sum(buf[:0])
}

func writeChatFramePrefixed(h hash.Hash, lenBuf, b []byte) {
	binary.BigEndian.PutUint64(lenBuf, uint64(len(b)))
	h.Write(lenBuf)
	h.Write(b)
}

func writeChatFramePrefixedString(h hash.Hash, lenBuf []byte, s string) {
	binary.BigEndian.PutUint64(lenBuf, uint64(len(s)))
	h.Write(lenBuf)
	_, _ = io.WriteString(h, s)
}
