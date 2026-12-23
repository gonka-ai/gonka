package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"
)

// Test flow:
//  1. Build a seed for inference id 40 and a 32-byte prompt.
//  2. Ask Combine to use the seed's domain tag as a prev that is not 32 bytes, with sibling bytes that used to collide with that seed.
//  3. Assert Combine rejects the short prev.
//  4. Combine a 32-byte prev under the Combine domain and assert the digest differs from the seed.
func TestChatFrameCombine_DoesNotCollideWithSeed(t *testing.T) {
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

// Test flow:
//  1. Hash one content event with ChatFrameEventHash and with raw SHA-256.
//  2. Assert the two digests differ and the event hash is 32 bytes.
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

// Test flow:
//  1. Write a short content event, a 70,000-byte event, and a keepalive event into ChatFrameEventHasher in 13-byte pieces.
//  2. Assert each streamed digest equals ChatFrameEventHash of the same bytes.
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

// Test flow:
//  1. Ask Combine to fold a prev shorter than 32 bytes, an event hash shorter than 32 bytes, and an event hash longer than 32 bytes.
//  2. Assert each call returns no digest.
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
