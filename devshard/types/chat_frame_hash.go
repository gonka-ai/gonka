package types

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"io"
)

// See README.md, "Chat-frame event chain".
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

var chatFrameEventPrefix = append(
	binary.BigEndian.AppendUint64(nil, uint64(len(DomainChatFrameEvent))),
	DomainChatFrameEvent...,
)

func ChatFrameEventHash(event []byte) []byte {
	h := sha256.New()
	h.Write(chatFrameEventPrefix)
	h.Write(event)
	return h.Sum(make([]byte, 0, sha256.Size))
}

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

func (e *ChatFrameEventHasher) Sum() []byte {
	out := e.h.Sum(make([]byte, 0, sha256.Size))
	e.h.Reset()
	e.h.Write(chatFrameEventPrefix)
	return out
}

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
