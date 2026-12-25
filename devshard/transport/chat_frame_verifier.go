package transport

import (
	"context"
	"time"

	"devshard/host"
	"devshard/signing"
	"devshard/types"
)

// ChatFrameVerifier checks the frame signatures the gateway receives on one chat stream.
type ChatFrameVerifier struct {
	escrowID              string
	inferenceID           uint64
	authorized            func(address string) bool
	authorizedAny         func(ctx context.Context, addresses []string) bool
	eventHasher           *types.ChatFrameEventHasher
	group                 [][]byte
	eventCounts           []uint64
	eventEnds             []uint64
	coverageIncomplete    bool
	prev                  []byte
	streamBytes           uint64
	candidates            [][]byte
	verified              uint64
	pending               []pendingFrameSignature
	lastSignedBytes       uint64
	check                 host.ChatFrameCheck
	closed                bool
	settledActualTokens   uint64
	sawFinishReason       bool
	sawError              bool
	notedBytes            uint64
	signedTokens          uint64
	eventWindowOverflowed bool
}

func chatFrameNow() int64 { return time.Now().UnixMilli() }

type pendingFrameSignature struct {
	frameIndex  uint64
	streamBytes uint64
	tokenCount  uint64
	eventCounts []uint64
	signature   []byte
}

const (
	maxPendingFrameSignatures              = 64
	chatFrameEventsPerSignToken            = 4
	maxEventsPerSignature                  = int(types.MaxChatFrameSignEvery) * chatFrameEventsPerSignToken
	chatFrameSignatureInitialSlack         = 4
	chatFrameSignatureMinBytesPerSignature = 512
	maxVerifiedChatFrameSignatures         = 4096
	maxChatFrameEventScan                  = 1 << 20
	maxContentTokensPerEvent               = 1
)

func (v *ChatFrameVerifier) pendingEventCounts() int {
	n := 0
	for i := range v.pending {
		n += len(v.pending[i].eventCounts)
	}
	return n
}

func (v *ChatFrameVerifier) checkSigBudget(frame, next, streamBytes uint64) bool {
	if next > maxVerifiedChatFrameSignatures {
		v.fail("frame %d: more than %d signatures on stream", frame, maxVerifiedChatFrameSignatures)
		return false
	}
	if next > chatFrameSignatureInitialSlack+streamBytes/chatFrameSignatureMinBytesPerSignature {
		v.fail("frame %d: signature cadence exceeds budget (%d signatures for %d bytes)", frame, next, streamBytes)
		return false
	}
	return true
}

// NewChatFrameVerifier starts the event-hash chain the executor keeps.
func NewChatFrameVerifier(escrowID string, inferenceID uint64, promptHash []byte, authorized func(string) bool) *ChatFrameVerifier {
	return &ChatFrameVerifier{
		escrowID:    escrowID,
		inferenceID: inferenceID,
		authorized:  authorized,
		eventHasher: types.NewChatFrameEventHasher(),
		prev:        types.ChatFrameSeed(escrowID, inferenceID, promptHash),
	}
}

// SetAuthorizedAny installs a multi-candidate authorization hook used once at close.
func (v *ChatFrameVerifier) SetAuthorizedAny(fn func(ctx context.Context, addresses []string) bool) {
	if v == nil {
		return
	}
	v.authorizedAny = fn
}

// Frame records one received frame and queues a non-empty signature.
func (v *ChatFrameVerifier) Frame(signature []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, eventTokenCounts []uint64) {
	v.check.Frames++
	if len(signature) != 0 && v.check.Invalid == "" {
		if len(signature) != signing.CompactSignatureSize {
			v.fail("frame %d: its signature is %d bytes, not %d", v.check.Frames, len(signature), signing.CompactSignatureSize)
			return
		}
		if streamBytes <= v.lastSignedBytes || streamBytes < v.streamBytes {
			v.fail("frame %d: its signature covers %d bytes, behind the stream", v.check.Frames, streamBytes)
			return
		}
		if len(eventTokenCounts) == 0 {
			v.fail("frame %d: it covers no event", v.check.Frames)
			return
		}
		if len(eventTokenCounts) > maxEventsPerSignature {
			v.fail("frame %d: its %d event counts exceed limit %d", v.check.Frames, len(eventTokenCounts), maxEventsPerSignature)
			return
		}
		if v.eventWindowOverflowed {
			v.fail("frame %d: more than %d events before signature", v.check.Frames, maxEventsPerSignature)
			return
		}
		if streamBytes > uint64(DefaultMaxSSEStreamBytes) {
			v.fail("frame %d: its signature covers %d bytes, past the stream limit", v.check.Frames, streamBytes)
			return
		}
		if v.pendingEventCounts()+len(eventTokenCounts) > maxEventsPerSignature {
			v.fail("frame %d: pending event counts exceed limit %d", v.check.Frames, maxEventsPerSignature)
			return
		}
		if !v.checkSigBudget(v.check.Frames, v.verified+uint64(len(v.pending))+1, streamBytes) {
			return
		}
		v.lastSignedBytes = streamBytes
		if len(v.pending) >= maxPendingFrameSignatures {
			v.fail("frame %d: more than %d signatures ahead of the stream", v.check.Frames, maxPendingFrameSignatures)
			return
		}
		v.pending = append(v.pending, pendingFrameSignature{
			frameIndex:  v.check.Frames,
			streamBytes: streamBytes,
			tokenCount:  tokenCount,
			eventCounts: copyUint64(eventTokenCounts),
			signature:   append([]byte(nil), signature...),
		})
		v.checkReached()
	}
}

// Write advances the uncompressed byte cursor.
func (v *ChatFrameVerifier) Write(p []byte) {
	if v == nil || len(p) == 0 || v.check.Invalid != "" {
		return
	}
	v.streamBytes += uint64(len(p))
	v.checkReached()
}

// NoteEvent classifies one finished SSE event and records its content count.
func (v *ChatFrameVerifier) NoteEvent(event []byte) {
	if v == nil || len(event) == 0 {
		return
	}
	v.notedBytes += uint64(len(event))
	class := scanSSE(event)
	if class.finish {
		v.sawFinishReason = true
	}
	if class.failed {
		v.sawError = true
	}
	var count uint64
	if class.kind == sseContent {
		count = maxContentTokensPerEvent
	}
	// [DONE] with no finish_reason is a bad close. An error object is its
	// own close, so that stream is not this fault.
	if class.done && !v.sawFinishReason && !v.sawError {
		v.check.DoneWithoutFinish = true
	}
	if v.check.Invalid != "" {
		return
	}
	if !v.eventWindowOverflowed {
		if len(v.group) >= maxEventsPerSignature {
			v.eventWindowOverflowed = true
			v.group = nil
			v.eventCounts = nil
			v.eventEnds = nil
			if len(v.pending) > 0 {
				v.fail("more than %d events before pending signature", maxEventsPerSignature)
				return
			}
		} else {
			v.eventHasher.Write(event)
			v.group = append(v.group, v.eventHasher.Sum())
			v.eventCounts = append(v.eventCounts, count)
			v.eventEnds = append(v.eventEnds, v.notedBytes)
		}
	}
	v.checkReached()
}

func (v *ChatFrameVerifier) noteVerifiedCount(claimed uint64, claimedEvents, actualEvents []uint64) {
	v.check.TokenCounts = append(v.check.TokenCounts, claimed)
	for _, c := range actualEvents {
		v.settledActualTokens += c
	}
	if v.check.TokenCountMismatch {
		return
	}
	v.check.TokenCount = claimed
	v.check.ContentTokens = v.settledActualTokens
	for i := 0; i < len(claimedEvents) && i < len(actualEvents); i++ {
		if claimedEvents[i] != actualEvents[i] {
			v.check.TokenCountMismatch = true
			v.check.TokenCountEvent = i + 1
			v.check.TokenCountEventClaimed = claimedEvents[i]
			v.check.TokenCountEventActual = actualEvents[i]
			return
		}
	}
	if claimed != v.settledActualTokens {
		v.check.TokenCountMismatch = true
	}
}

func (v *ChatFrameVerifier) discardConsumedEvents(n int) {
	if n <= 0 {
		return
	}
	if n >= len(v.group) {
		v.group = nil
		v.eventCounts = nil
		v.eventEnds = nil
		return
	}
	kept := copy(v.group, v.group[n:])
	clear(v.group[kept:])
	v.group = v.group[:kept]
	keptCounts := copy(v.eventCounts, v.eventCounts[n:])
	v.eventCounts = v.eventCounts[:keptCounts]
	keptEnds := copy(v.eventEnds, v.eventEnds[n:])
	v.eventEnds = v.eventEnds[:keptEnds]
}
