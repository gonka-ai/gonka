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

// chatFrameEventPrefix is BE64(len(DomainChatFrameEvent)) || DomainChatFrameEvent.
// The event follows unprefixed: it is the whole remainder of the preimage, so
// the encoding stays injective and an event can be hashed as it streams.
var chatFrameEventPrefix = append(
	binary.BigEndian.AppendUint64(nil, uint64(len(DomainChatFrameEvent))),
	DomainChatFrameEvent...,
)

// ChatFrameEventHash is the digest of one finished SSE event (bytes through
// its terminating blank line). Gzip frames are transport only; spills of an
// unfinished event do not get their own hash — the full event is hashed once
// when it completes. Domain-tagged so it cannot collide with Seed or Combine.
func ChatFrameEventHash(event []byte) []byte {
	h := sha256.New()
	h.Write(chatFrameEventPrefix)
	h.Write(event)
	return h.Sum(make([]byte, 0, sha256.Size))
}

// ChatFrameEventHasher computes ChatFrameEventHash over an event written in
// pieces, without holding the event. Sum readies it for the next event.
type ChatFrameEventHasher struct {
	h hash.Hash
}

func NewChatFrameEventHasher() *ChatFrameEventHasher {
	e := &ChatFrameEventHasher{h: sha256.New()}
	e.h.Write(chatFrameEventPrefix)
	return e
}

func (e *ChatFrameEventHasher) Write(p []byte) {
	e.h.Write(p)
}

// Sum returns the event's ChatFrameEventHash and starts the next event.
func (e *ChatFrameEventHasher) Sum() []byte {
	out := e.h.Sum(make([]byte, 0, sha256.Size))
	e.h.Reset()
	e.h.Write(chatFrameEventPrefix)
	return out
}

// ChatFrameCombine binds a signature to every finished SSE event since the
// previous signature. prev is the previous content hash, or ChatFrameSeed for
// the first signature. Each later signature chains to that content hash, so
// the newest signature still covers the whole prefix. A proof opens one event
// and carries the other events as these 32-byte hashes.
//
// prev and every event hash must be sha256.Size bytes; otherwise Combine
// returns nil (fail closed). The domain tag prevents collision with Seed.
func ChatFrameCombine(prev []byte, eventHashes [][]byte) []byte {
	if len(prev) != sha256.Size {
		return nil
	}
	for _, eventHash := range eventHashes {
		if len(eventHash) != sha256.Size {
			return nil
		}
	}
	h := sha256.New()
	var buf [sha256.Size]byte
	lenBuf := buf[:8:8]
	writeChatFramePrefixedString(h, lenBuf, DomainChatFrameCombine)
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
