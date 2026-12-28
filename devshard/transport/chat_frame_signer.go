package transport

import (
	"crypto/sha256"
	"fmt"
	"math/bits"

	"devshard/host"
	"devshard/signing"
	"devshard/types"
)

func chatFrameJoin(s *host.ChatFrameSchedule) int {
	join, _ := normalizedChatFrameSchedule(s)
	return int(join)
}

func chatFrameSignEvery(s *host.ChatFrameSchedule) int {
	_, signEvery := normalizedChatFrameSchedule(s)
	return int(signEvery)
}

func normalizedChatFrameSchedule(s *host.ChatFrameSchedule) (uint32, uint32) {
	if s == nil {
		return types.NormalizeChatFrameSchedule(types.ChatFrameUnset, types.ChatFrameUnset)
	}
	return types.NormalizeChatFrameSchedule(s.Join, s.SignEvery)
}

func chatFramePreimage(escrowID string, inferenceID uint64, contentHash []byte, tokenCount uint64, eventTokenCounts []uint64) ([]byte, error) {
	return types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId:         escrowID,
		InferenceId:      inferenceID,
		ContentHash:      contentHash,
		TokenCount:       tokenCount,
		EventTokenCounts: eventTokenCounts,
	})
}

func sumUint64Checked(values []uint64) (uint64, bool) {
	var n uint64
	for _, value := range values {
		var carry uint64
		n, carry = bits.Add64(n, value, 0)
		if carry != 0 {
			return 0, false
		}
	}
	return n, true
}

func copyUint64(values []uint64) []uint64 {
	if len(values) == 0 {
		return nil
	}
	return append([]uint64(nil), values...)
}

// ChatFrameSigner signs the finished SSE events of one chat stream.
type ChatFrameSigner struct {
	signer         signing.Signer
	escrowID       string
	inferenceID    uint64
	event          *types.ChatFrameEventHasher
	eventOpen      uint64
	group          [][]byte
	groupCounts    []uint64
	prev           []byte
	streamBytes    uint64
	signedTokens   uint64
	signedPreimage []byte
}

// NewChatFrameSigner starts the event-hash chain for one inference.
func NewChatFrameSigner(signer signing.Signer, escrowID string, inferenceID uint64, promptHash []byte) *ChatFrameSigner {
	return &ChatFrameSigner{
		signer:      signer,
		escrowID:    escrowID,
		inferenceID: inferenceID,
		event:       types.NewChatFrameEventHasher(),
		prev:        types.ChatFrameSeed(escrowID, inferenceID, promptHash),
	}
}

func (s *ChatFrameSigner) add(p []byte) {
	if len(p) == 0 {
		return
	}
	s.event.Write(p)
	s.eventOpen += uint64(len(p))
	s.streamBytes += uint64(len(p))
}

func (s *ChatFrameSigner) endEvent(contentTokens uint64) {
	if s == nil || s.eventOpen == 0 {
		return
	}
	s.group = append(s.group, s.event.Sum())
	s.groupCounts = append(s.groupCounts, contentTokens)
	s.eventOpen = 0
}

func (s *ChatFrameSigner) hasUnsignedEvents() bool {
	return len(s.group) > 0
}

func (s *ChatFrameSigner) sign(tokenCount uint64) ([]byte, uint64, []uint64, error) {
	if tokenCount < s.signedTokens {
		return nil, 0, nil, fmt.Errorf("sign chat frame: token count %d behind signed %d", tokenCount, s.signedTokens)
	}
	window := tokenCount - s.signedTokens
	if len(s.group) == 0 {
		return nil, 0, nil, fmt.Errorf("sign chat frame: no event")
	}
	sum, ok := sumUint64Checked(s.groupCounts)
	if !ok {
		return nil, 0, nil, fmt.Errorf("sign chat frame: event counts overflow uint64")
	}
	if sum != window {
		return nil, 0, nil, fmt.Errorf("sign chat frame: event counts sum to %d, not window %d", sum, window)
	}
	if len(s.groupCounts) != len(s.group) {
		return nil, 0, nil, fmt.Errorf("sign chat frame: %d event counts for %d events", len(s.groupCounts), len(s.group))
	}
	contentHash := types.ChatFrameCombine(s.prev, s.group)
	if contentHash == nil {
		return nil, 0, nil, fmt.Errorf("sign chat frame: content hash inputs are not %d-byte digests", sha256.Size)
	}
	counts := copyUint64(s.groupCounts)
	preimage, err := chatFramePreimage(s.escrowID, s.inferenceID, contentHash, tokenCount, counts)
	if err != nil {
		return nil, 0, nil, err
	}
	full, err := s.signer.Sign(preimage)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("sign chat frame: %w", err)
	}
	signature, err := signing.CompactSignature(full)
	if err != nil {
		return nil, 0, nil, err
	}
	s.prev = append([]byte(nil), contentHash...)
	s.group = nil
	s.groupCounts = nil
	s.signedTokens = tokenCount
	s.signedPreimage = preimage
	return signature, s.streamBytes, counts, nil
}
