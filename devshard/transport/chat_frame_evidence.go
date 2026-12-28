package transport

import (
	"crypto/sha256"
	"fmt"

	"devshard/logging"
	"devshard/signing"
	"devshard/types"
)

// ChatFrameEvidence is the cleartext a check needs for one signed chat frame.
type ChatFrameEvidence struct {
	EscrowID         string
	InferenceID      uint64
	ContentHash      []byte
	TokenCount       uint64
	EventTokenCounts []uint64
	Signature        []byte
}

// NewChatFrameEvidence copies the hash, per-event counts, and the signature.
func NewChatFrameEvidence(escrowID string, inferenceID uint64, contentHash []byte, tokenCount uint64, eventTokenCounts []uint64, signature []byte) ChatFrameEvidence {
	return ChatFrameEvidence{
		EscrowID:         escrowID,
		InferenceID:      inferenceID,
		ContentHash:      append([]byte(nil), contentHash...),
		TokenCount:       tokenCount,
		EventTokenCounts: copyUint64(eventTokenCounts),
		Signature:        append([]byte(nil), signature...),
	}
}

// Preimage returns the bytes the executor signs for these values.
func (e ChatFrameEvidence) Preimage() ([]byte, error) {
	return chatFramePreimage(e.EscrowID, e.InferenceID, e.ContentHash, e.TokenCount, e.EventTokenCounts)
}

// Validate reports whether the signed cleartext is a structurally legal attestation.
func (e ChatFrameEvidence) Validate() error {
	if len(e.ContentHash) != sha256.Size {
		return fmt.Errorf("content hash is %d bytes, want %d", len(e.ContentHash), sha256.Size)
	}
	n := len(e.EventTokenCounts)
	if n == 0 {
		return fmt.Errorf("event token counts are empty")
	}
	if n > maxEventsPerSignature {
		return fmt.Errorf("%d event token counts exceed limit %d", n, maxEventsPerSignature)
	}
	for i, count := range e.EventTokenCounts {
		if count > maxContentTokensPerEvent {
			return fmt.Errorf("event token count[%d] = %d, want 0 or 1", i, count)
		}
	}
	sum, ok := sumUint64Checked(e.EventTokenCounts)
	if !ok {
		return fmt.Errorf("event token counts overflow uint64")
	}
	if sum > e.TokenCount {
		return fmt.Errorf("event token counts sum to %d, above token_count %d", sum, e.TokenCount)
	}
	return nil
}

// Verify reports whether the public key signed Preimage.
func (e ChatFrameEvidence) Verify(pubkey []byte) bool {
	preimage, err := e.Preimage()
	if err != nil {
		return false
	}
	return signing.VerifyCompact(pubkey, preimage, e.Signature)
}

// ChatFrameEventCountEvidence opens one finished SSE event against a signed per-event count.
type ChatFrameEventCountEvidence struct {
	PrevContentHash  []byte
	EventHashes      [][]byte
	OpenIndex        int
	OpenEvent        []byte
	ClaimedCounts    []uint64
	WindowTokenCount uint64
}

// ChatFrameChunkCountEvidence is the earlier name of ChatFrameEventCountEvidence.
type ChatFrameChunkCountEvidence = ChatFrameEventCountEvidence

// Validate reports whether this open is a structurally legal single-event count proof.
func (e ChatFrameEventCountEvidence) Validate() error {
	n := len(e.EventHashes)
	if n == 0 {
		return fmt.Errorf("event hashes are empty")
	}
	if n > maxEventsPerSignature {
		return fmt.Errorf("%d event hashes exceed limit %d", n, maxEventsPerSignature)
	}
	if e.OpenIndex < 0 || e.OpenIndex >= n {
		return fmt.Errorf("open index %d out of range for %d event hashes", e.OpenIndex, n)
	}
	if len(e.ClaimedCounts) != n {
		return fmt.Errorf("%d claimed counts for %d event hashes", len(e.ClaimedCounts), n)
	}
	if len(e.PrevContentHash) != sha256.Size {
		return fmt.Errorf("prev content hash is %d bytes, want %d", len(e.PrevContentHash), sha256.Size)
	}
	for i, hash := range e.EventHashes {
		if i == e.OpenIndex {
			continue
		}
		if len(hash) != sha256.Size {
			return fmt.Errorf("event hash[%d] is %d bytes, want %d", i, len(hash), sha256.Size)
		}
	}
	for i, count := range e.ClaimedCounts {
		if count > maxContentTokensPerEvent {
			return fmt.Errorf("claimed count[%d] = %d, want 0 or 1", i, count)
		}
	}
	sum, ok := sumUint64Checked(e.ClaimedCounts)
	if !ok {
		return fmt.Errorf("claimed counts overflow uint64")
	}
	if sum != e.WindowTokenCount {
		return fmt.Errorf("claimed counts sum to %d, not window %d", sum, e.WindowTokenCount)
	}
	if len(e.OpenEvent) == 0 {
		return fmt.Errorf("open event is empty")
	}
	if end := indexSSEEventEnd(e.OpenEvent); end != len(e.OpenEvent) {
		return fmt.Errorf("open event is not exactly one finished SSE event")
	}
	return nil
}

// ContentHash rebuilds the signed content hash with the opened event in its slot.
func (e ChatFrameEventCountEvidence) ContentHash() ([]byte, error) {
	if err := e.Validate(); err != nil {
		warnInvalidChatFrameEvidence(err)
		return nil, err
	}
	hashes := make([][]byte, len(e.EventHashes))
	copy(hashes, e.EventHashes)
	hashes[e.OpenIndex] = types.ChatFrameEventHash(e.OpenEvent)
	sum := types.ChatFrameCombine(e.PrevContentHash, hashes)
	if sum == nil {
		return nil, fmt.Errorf("content hash inputs are not %d-byte digests", sha256.Size)
	}
	return sum, nil
}

// CountMismatch reports whether the opened event disagrees with its claimed count.
func (e ChatFrameEventCountEvidence) CountMismatch() bool {
	if err := e.Validate(); err != nil {
		warnInvalidChatFrameEvidence(err)
		return false
	}
	actual := uint64(0)
	if sseEventContentToken(e.OpenEvent) {
		actual = maxContentTokensPerEvent
	}
	return actual != e.ClaimedCounts[e.OpenIndex]
}

func warnInvalidChatFrameEvidence(err error) {
	logging.Warn("chat_frame_evidence_invalid", "subsystem", "transport", "error", err)
}
