package transport

import (
	"bytes"
	"crypto/sha256"
	"encoding"
	"fmt"
	"hash"

	"devshard/host"
	"devshard/types"
)

func (v *ChatFrameVerifier) retainSpan(p []byte) {
	if v.overflow != "" || len(p) == 0 {
		return
	}
	budget := v.spanBudget
	if budget <= 0 {
		budget = types.SpanEvidenceBudget(0, 0)
	}
	v.windowBytes += len(p)
	if v.windowBytes > budget {
		v.overflow = fmt.Sprintf("span evidence %d exceeds budget %d", v.windowBytes, budget)
		v.emitEvidence(true)
	}
}

func (v *ChatFrameVerifier) rollSpan(p pendingFrameSig, contentHash []byte) {
	if v.overflow != "" {
		v.window = nil
		v.windowTimes = nil
		v.chunkBuf = nil
		v.windowBytes = 0
		v.spanFault = ""
		v.spanContent = 0
		return
	}
	cur := &types.ChatFrameEvidence{
		EscrowId:    v.escrowID,
		InferenceId: v.inferenceID,
		ContentHash: append([]byte(nil), contentHash...),
		TokenCount:  p.tokens,
		Sig:         append([]byte(nil), p.sig...),
	}
	if len(v.window) == 1 && len(v.windowTimes) == 1 {
		cur.TimestampUnixMs = v.windowTimes[0]
	}
	var body []byte
	start := p.at
	for _, chunk := range v.window {
		body = append(body, chunk...)
		start -= uint64(len(chunk))
	}
	span := &types.ChatFrameSpanEvidence{
		Prev:        v.prevEvidence,
		SpanBytes:   body,
		ChunkHashes: copyHashes(v.group),
		Cur:         cur,
	}
	if len(v.window) == 1 {
		span.RevealedIndex = 0
		if len(v.windowTimes) == 1 {
			span.RevealedTimestampUnixMs = v.windowTimes[0]
		}
	}
	closed := closedChatSpan{at: p.at, start: start, span: span, chunks: v.window, times: append([]int64(nil), v.windowTimes...)}
	v.window = nil
	v.windowTimes = nil
	v.closedSpans = append(v.closedSpans, closed)
	v.tail = cur
	if v.spanFault != "" {
		v.revealChunk(&v.closedSpans[len(v.closedSpans)-1], 0)
		if len(span.GetSpanBytes()) > 0 && len(span.GetSpanBytes()) <= types.RevealedChunkCap(0) {
			v.addViolation(span)
		}
	}
	v.prevEvidence = cur
	v.windowBytes = 0
	v.spanFault = ""
	v.spanContent = 0
	v.noteTail()
}

func copyHashes(hashes [][]byte) [][]byte {
	out := make([][]byte, len(hashes))
	for i, hash := range hashes {
		out[i] = append([]byte(nil), hash...)
	}
	return out
}

// chunkBytes returns the chunk that contains eventStart. Write has already
// stored those bytes, either in the open chunk, the unsigned window, or the
// span that just rolled.
func (v *ChatFrameVerifier) chunkBytes(eventStart uint64) []byte {
	if v == nil {
		return nil
	}
	if v.chunkOpen > 0 {
		chunkStart := v.streamBytes - v.chunkOpen
		if eventStart >= chunkStart {
			return v.chunkBuf
		}
	}
	end := v.streamBytes - v.chunkOpen
	for i := len(v.window) - 1; i >= 0; i-- {
		n := uint64(len(v.window[i]))
		if end < n {
			return nil
		}
		start := end - n
		if eventStart >= start && eventStart < end {
			return v.window[i]
		}
		end = start
	}
	for i := len(v.closedSpans) - 1; i >= 0; i-- {
		closed := &v.closedSpans[i]
		if eventStart >= closed.at || eventStart < closed.start {
			continue
		}
		if len(closed.chunks) > 0 {
			off := closed.start
			for _, chunk := range closed.chunks {
				next := off + uint64(len(chunk))
				if eventStart >= off && eventStart < next {
					return chunk
				}
				off = next
			}
		}
		if closed.span != nil {
			return closed.span.GetSpanBytes()
		}
	}
	return nil
}

// revealChunk keeps the opened chunk and drops the other chunks' bytes.
// The signature still covers those chunks through chunk_hashes.
func (v *ChatFrameVerifier) revealChunk(closed *closedChatSpan, eventStart uint64) {
	if closed == nil || closed.span == nil || len(closed.chunks) == 0 {
		return
	}
	idx := 0
	if eventStart > 0 {
		off := closed.start
		for i, chunk := range closed.chunks {
			if eventStart >= off && eventStart < off+uint64(len(chunk)) {
				idx = i
				break
			}
			off += uint64(len(chunk))
		}
	} else if v.faultChunk >= 0 && v.faultChunk < len(closed.chunks) {
		idx = v.faultChunk
	}
	chunk := closed.chunks[idx]
	if len(chunk) > types.RevealedChunkCap(0) {
		closed.span.SpanBytes = nil
		closed.chunks = nil
		closed.times = nil
		return
	}
	closed.span.SpanBytes = append([]byte(nil), chunk...)
	closed.span.RevealedIndex = uint32(idx)
	if idx < len(closed.times) {
		closed.span.RevealedTimestampUnixMs = closed.times[idx]
	}
	closed.chunks = nil
	closed.times = nil
}

// noteSpanFault records an empty-chunk fault on the closed span that contains
// this event. n is the event length; notedBytes is its end. The fault stays
// set only when the event runs into the span that is still open, so the next
// roll records that span and no later one.
func (v *ChatFrameVerifier) noteSpanFault(n uint64) {
	if v == nil || v.spanFault == "" || n == 0 || v.notedBytes < n {
		return
	}
	eventStart := v.notedBytes - n
	eventEnd := v.notedBytes
	var start uint64
	for i := range v.closedSpans {
		end := v.closedSpans[i].at
		if eventStart < end && eventEnd > start {
			v.revealChunk(&v.closedSpans[i], eventStart)
			if len(v.closedSpans[i].span.GetSpanBytes()) > 0 {
				v.addViolation(v.closedSpans[i].span)
			}
		}
		start = end
	}
	if eventEnd <= start {
		v.spanFault = ""
	}
}

// dropSettledSpanBytes releases the body of a closed span once its token
// count has been checked and the span is not a violation. The tail and the
// violation list keep the bytes a challenge still needs.
func (v *ChatFrameVerifier) dropSettledSpanBytes() {
	if v == nil {
		return
	}
	keep := make(map[*types.ChatFrameSpanEvidence]struct{}, len(v.violations))
	for _, span := range v.violations {
		keep[span] = struct{}{}
	}
	held := make(map[uint64]struct{}, len(v.pendingCounts))
	for _, c := range v.pendingCounts {
		held[c.at] = struct{}{}
	}
	for i := range v.closedSpans {
		closed := &v.closedSpans[i]
		if closed.span == nil || closed.at > v.notedBytes {
			continue
		}
		if _, ok := keep[closed.span]; ok {
			continue
		}
		if _, ok := held[closed.at]; ok {
			continue
		}
		closed.span.SpanBytes = nil
		closed.span.PrevMidstate = nil
	}
}

func (v *ChatFrameVerifier) noteCountViolation(at uint64) {
	for i := range v.closedSpans {
		if v.closedSpans[i].at != at {
			continue
		}
		v.addViolation(v.closedSpans[i].span)
		return
	}
}

func (v *ChatFrameVerifier) addViolation(span *types.ChatFrameSpanEvidence) {
	if span == nil || span.GetCur() == nil {
		return
	}
	hash := span.GetCur().GetContentHash()
	for _, have := range v.violations {
		if have.GetCur() != nil && string(have.GetCur().GetContentHash()) == string(hash) {
			return
		}
	}
	v.violations = append(v.violations, span)
	v.emitEvidence(true)
}

// EvidenceSnapshot is the tail, the complete flag, and the violation spans.
func (v *ChatFrameVerifier) EvidenceSnapshot() host.ChatEvidenceSnapshot {
	if v == nil {
		return host.ChatEvidenceSnapshot{}
	}
	snap := host.ChatEvidenceSnapshot{
		Tail:       v.tail,
		Complete:   v.streamComplete(),
		Overflow:   v.overflow,
		Violations: append([]*types.ChatFrameSpanEvidence(nil), v.violations...),
		Prefix:     append([]byte(nil), v.prefix...),
	}
	if n := len(v.closedSpans); n > 0 {
		snap.LastSpan = v.closedSpans[n-1].span
	}
	return snap
}

func (v *ChatFrameVerifier) streamComplete() bool {
	return v.tail != nil && v.sawFinishReason && v.sawDone && !v.cut && v.overflow == "" && v.check.Invalid == "" && len(v.pending) == 0
}

// noteTail remembers the latest tail. The next frame and Close write it once.
func (v *ChatFrameVerifier) noteTail() {
	if v == nil {
		return
	}
	v.tailPending = true
}

// flushTail writes the coalesced tail. A repeat with the same tail hash and
// complete flag does not write.
func (v *ChatFrameVerifier) flushTail() {
	if v == nil || !v.tailPending {
		return
	}
	v.emitEvidence(false)
}

func (v *ChatFrameVerifier) emitEvidence(force bool) {
	if v == nil || v.evidenceSink == nil {
		return
	}
	snap := v.EvidenceSnapshot()
	hash := tailContentHash(snap.Tail)
	if !force && v.evidenceSent && snap.Complete == v.sentComplete && bytes.Equal(hash, v.sentTailHash) {
		v.tailPending = false
		return
	}
	v.evidenceSent = true
	v.sentComplete = snap.Complete
	v.sentTailHash = append(v.sentTailHash[:0], hash...)
	v.tailPending = false
	v.evidenceSink(snap)
}

func tailContentHash(tail *types.ChatFrameEvidence) []byte {
	if tail == nil {
		return nil
	}
	return tail.ContentHash
}

func hashMidstate(h hash.Hash) []byte {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return nil
	}
	raw, err := m.MarshalBinary()
	if err != nil {
		return nil
	}
	return raw
}

// MidstateSum restores a SHA-256 midstate and returns its digest.
func MidstateSum(raw []byte) ([]byte, error) {
	h := sha256.New()
	u, ok := h.(encoding.BinaryUnmarshaler)
	if !ok {
		return nil, fmt.Errorf("sha256 midstate is not restorable")
	}
	if err := u.UnmarshalBinary(raw); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// SpanChainHolds reports whether the opened chunk matches its hash and the
// chunk-hash chain reaches cur. A span with no prev starts from the stream seed.
func SpanChainHolds(span *types.ChatFrameSpanEvidence, promptHash []byte) error {
	if span == nil || span.GetCur() == nil {
		return fmt.Errorf("span has no cur")
	}
	hashes := span.GetChunkHashes()
	if len(hashes) == 0 {
		return fmt.Errorf("span has no chunk hashes")
	}
	idx := int(span.GetRevealedIndex())
	if idx < 0 || idx >= len(hashes) {
		return fmt.Errorf("span revealed chunk is outside the signature")
	}
	if len(span.GetSpanBytes()) > types.RevealedChunkCap(0) {
		return fmt.Errorf("span revealed chunk exceeds the chunk cap")
	}
	if !bytes.Equal(types.ChatFrameChunkHash(span.GetSpanBytes(), span.GetRevealedTimestampUnixMs()), hashes[idx]) {
		return fmt.Errorf("span bytes do not match the revealed chunk hash")
	}
	var prev []byte
	if earlier := span.GetPrev(); earlier != nil && len(earlier.GetContentHash()) > 0 {
		prev = earlier.GetContentHash()
	} else {
		prev = types.ChatFrameSeed(span.GetCur().GetEscrowId(), span.GetCur().GetInferenceId(), promptHash)
	}
	if !bytes.Equal(types.ChatFrameCombine(prev, hashes), span.GetCur().GetContentHash()) {
		return fmt.Errorf("chunk hashes do not reach cur")
	}
	return nil
}
