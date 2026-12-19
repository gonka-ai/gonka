package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"
)

func TestChatFrameCombine_DoesNotCollideWithSeed(t *testing.T) {
	// Former Seed↔Combine collision: inferenceID == 8+len(promptHash) with a
	// 32-byte prompt, and Combine fed DomainChatFrame as prev plus crafted
	// siblings. Domain tags make digests differ; non-32B prev is rejected.
	prompt := make([]byte, sha256.Size)
	prompt[0] = 0xab
	const escrow = "escrow-collide"
	seed := ChatFrameSeed(escrow, 40, prompt)

	sibling := make([]byte, 8+sha256.Size)
	binary.BigEndian.PutUint64(sibling[:8], uint64(sha256.Size))
	copy(sibling[8:], prompt)
	legacy := ChatFrameCombine([]byte(DomainChatFrame), [][]byte{[]byte(escrow), sibling})
	if legacy != nil {
		t.Fatal("Combine must reject a non-32-byte prev")
	}
	if bytes.Equal(seed, legacy) {
		t.Fatal("Seed must not equal a rejected Combine digest")
	}

	// Even with a 32-byte prev, Combine's domain differs from Seed's.
	prev32 := make([]byte, sha256.Size)
	copy(prev32, []byte(DomainChatFrame))
	combined := ChatFrameCombine(prev32, [][]byte{make([]byte, sha256.Size)})
	if combined == nil {
		t.Fatal("Combine with 32-byte digests must succeed")
	}
	if bytes.Equal(seed, combined) {
		t.Fatal("Seed and Combine digests must differ under domain tags")
	}
}

func TestChatFrameEventHash_DiffersFromRawSHA256(t *testing.T) {
	event := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
	raw := sha256.Sum256(event)
	got := ChatFrameEventHash(event)
	if bytes.Equal(got, raw[:]) {
		t.Fatal("EventHash must not equal untagged SHA-256(event)")
	}
	if len(got) != sha256.Size {
		t.Fatalf("EventHash len = %d, want %d", len(got), sha256.Size)
	}
}

func TestChatFrameEventHasher_MatchesEventHash(t *testing.T) {
	events := [][]byte{
		[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"),
		bytes.Repeat([]byte("x"), 70000),
		[]byte(": keep-alive\n\n"),
	}
	h := NewChatFrameEventHasher()
	for _, event := range events {
		for rest := event; len(rest) > 0; {
			n := min(len(rest), 13)
			h.Write(rest[:n])
			rest = rest[n:]
		}
		if !bytes.Equal(h.Sum(), ChatFrameEventHash(event)) {
			t.Fatalf("streamed hash of a %d-byte event differs from ChatFrameEventHash", len(event))
		}
	}
}

func TestChatFrameCombine_RejectsNon32ByteDigests(t *testing.T) {
	ok := make([]byte, sha256.Size)
	if ChatFrameCombine(ok[:31], [][]byte{ok}) != nil {
		t.Fatal("short prev must be rejected")
	}
	if ChatFrameCombine(ok, [][]byte{ok[:16]}) != nil {
		t.Fatal("short event hash must be rejected")
	}
	if ChatFrameCombine(ok, [][]byte{ok, append([]byte(nil), ok...), make([]byte, 33)}) != nil {
		t.Fatal("long event hash must be rejected")
	}
}

func TestChatFrameCombine_OpensOneEvent(t *testing.T) {
	seed := ChatFrameSeed("escrow-1", 7, []byte("prompt"))
	events := [][]byte{
		[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"),
		[]byte("data: {\"choices\":[{\"delta\":{}}]}\n\n"),
		[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"c\"}}]}\n\n"),
	}
	hashes := make([][]byte, len(events))
	for i, event := range events {
		hashes[i] = ChatFrameEventHash(event)
	}
	full := ChatFrameCombine(seed, hashes)

	opened := [][]byte{
		hashes[0],
		ChatFrameEventHash(events[1]),
		hashes[2],
	}
	if !bytes.Equal(full, ChatFrameCombine(seed, opened)) {
		t.Fatal("opening the middle event from its bytes must reach the signed hash")
	}
	opened[1][0] ^= 0xff
	if bytes.Equal(full, ChatFrameCombine(seed, opened)) {
		t.Fatal("a different middle event must not reach the signed hash")
	}
	if bytes.Equal(hashes[1], ChatFrameEventHash(events[0])) {
		t.Fatal("different event bytes must change the event hash")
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
