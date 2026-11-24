package types

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
)

// ChatFrameSeed is the digest that starts a chunk-hash chain. It binds the
// escrow, the inference, and the prompt. The first signature's content hash
// is ChatFrameCombine of this seed and the chunk hashes it covers.
func ChatFrameSeed(escrowID string, inferenceID uint64, promptHash []byte) []byte {
	h := sha256.New()
	writeChatFramePrefixed(h, []byte(DomainChatFrame))
	writeChatFramePrefixed(h, []byte(escrowID))
	h.Write(binary.BigEndian.AppendUint64(nil, inferenceID))
	writeChatFramePrefixed(h, promptHash)
	return h.Sum(nil)
}

// ChatFrameChunkHash is the digest of one uncompressed chunk closed at
// timestampUnixMs. The timestamp is appended as 8 big-endian bytes, so a
// signature over the chunk-hash chain covers when each chunk was closed.
func ChatFrameChunkHash(chunk []byte, timestampUnixMs int64) []byte {
	h := sha256.New()
	h.Write(chunk)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(timestampUnixMs)))
	return h.Sum(nil)
}

// ChatFrameCombine binds a signature to every chunk since the previous
// signature. prev is the previous content hash, or ChatFrameSeed for the
// first signature. Each chunk hash is ChatFrameChunkHash of that chunk and
// its timestamp. Each later signature chains to that content hash, so the
// newest signature still covers the whole prefix. A proof opens one chunk
// and carries the other chunks as these 32-byte hashes.
func ChatFrameCombine(prev []byte, chunkHashes [][]byte) []byte {
	h := sha256.New()
	writeChatFramePrefixed(h, prev)
	for _, chunkHash := range chunkHashes {
		writeChatFramePrefixed(h, chunkHash)
	}
	return h.Sum(nil)
}

// RevealedChunkCap is the most bytes an empty-chunk proof may open.
// One chunk is Join events, and one event spills at ChatGzipCoalesceMax.
// join 0 uses the default schedule. A larger join is capped at 64.
func RevealedChunkCap(join uint32) int {
	const maxJoin = 64
	if join == 0 || join > maxJoin {
		join = DefaultChatFrameJoin
	}
	return int(join) * ChatGzipCoalesceMax
}

func writeChatFramePrefixed(h hash.Hash, b []byte) {
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(b))))
	h.Write(b)
}
