package types

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
)

// ChatFrameSeed is the digest that starts an event-hash chain. It binds the
// escrow, the inference, and the prompt. The first signature's content hash
// is ChatFrameCombine of this seed and the event hashes it covers.
func ChatFrameSeed(escrowID string, inferenceID uint64, promptHash []byte) []byte {
	h := sha256.New()
	writeChatFramePrefixed(h, []byte(DomainChatFrame))
	writeChatFramePrefixed(h, []byte(escrowID))
	h.Write(binary.BigEndian.AppendUint64(nil, inferenceID))
	writeChatFramePrefixed(h, promptHash)
	return h.Sum(nil)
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
	h.Write(chunk)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(timestampUnixMs)))
	return h.Sum(nil)
}

// ChatFrameCombine binds a signature to every finished SSE event since the
// previous signature. prev is the previous content hash, or ChatFrameSeed for
// the first signature. Each later signature chains to that content hash, so
// the newest signature still covers the whole prefix. A proof opens one event
// and carries the other events as these 32-byte hashes.
func ChatFrameCombine(prev []byte, eventHashes [][]byte) []byte {
	h := sha256.New()
	writeChatFramePrefixed(h, prev)
	for _, eventHash := range eventHashes {
		writeChatFramePrefixed(h, eventHash)
	}
	return h.Sum(nil)
}

func writeChatFramePrefixed(h hash.Hash, b []byte) {
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(b))))
	h.Write(b)
}
