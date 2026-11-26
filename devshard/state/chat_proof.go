package state

import (
	"bytes"
	"crypto/sha256"
	"encoding"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"strings"

	"common/completionapi"

	"devshard/signing"
	"devshard/sseclass"
	"devshard/types"
)

// gradeSpanBudget is the schedule cap the fault scans. A non-positive budget
// is the default schedule. A longer span returns before CountTokens.
func gradeSpanBudget(budget int) int {
	if budget > 0 {
		return budget
	}
	return types.SpanEvidenceBudget(0, 0)
}

// SignedCountFault compares a signature's token-count delta with the content
// events in that span. A bad signature or a broken chunk chain is an error.
// A tail — [DONE], an error, or a Close bump to the reported completion
// total — is NONE. Any other difference is a strike. budget is the schedule
// cap; a longer span is an error before CountTokens. The span is not applied
// from the log; voters return this grade.
func SignedCountFault(span *types.ChatFrameSpanEvidence, promptHash []byte, budget int, allowed func(string) bool) (types.ChallengeFault, error) {
	if span == nil || span.GetCur() == nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("span has no cur")
	}
	if len(span.GetSpanBytes()) > gradeSpanBudget(budget) {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("span exceeds the evidence budget")
	}
	if err := signedCountChain(span, promptHash); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	curFrame := span.GetCur()
	if err := frameSignerAllowed(curFrame, allowed); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	if err := requirePrevSignature(span, promptHash, allowed); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	counted := sseclass.CountTokens(span.GetSpanBytes())
	if counted.Done || counted.Failed {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
	}
	cur := curFrame.GetTokenCount()
	var prev uint64
	if earlier := span.GetPrev(); earlier != nil && len(earlier.GetContentHash()) > 0 {
		prev = earlier.GetTokenCount()
	}
	if cur < prev {
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	}
	delta := cur - prev
	// Close signs the remaining bytes and raises the count to the engine
	// total. That span has no [DONE]. The raise is not an intermediate miss.
	if counted.CompletionKnown && cur == counted.CompletionTokens && delta >= counted.Content {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
	}
	if delta == counted.Content {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
	}
	return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
}

func signedCountChain(span *types.ChatFrameSpanEvidence, promptHash []byte) error {
	hashes := span.GetChunkHashes()
	if len(hashes) == 0 {
		return fmt.Errorf("span has no chunk hashes")
	}
	body := span.GetSpanBytes()
	lengths := span.GetChunkLengths()
	times := span.GetChunkTimestampUnixMs()
	if len(lengths) == 0 {
		if len(hashes) != 1 {
			return fmt.Errorf("span is missing chunk lengths")
		}
		if !bytes.Equal(types.ChatFrameChunkHash(body, span.GetRevealedTimestampUnixMs()), hashes[0]) {
			return fmt.Errorf("span bytes do not match the chunk hash")
		}
		return chunkHashesReachCur(span, promptHash, hashes)
	}
	if len(lengths) != len(hashes) || len(times) != len(hashes) {
		return fmt.Errorf("span chunk lengths do not match the hashes")
	}
	off := 0
	for i, n := range lengths {
		if n == 0 || off > len(body) || int(n) > len(body)-off {
			return fmt.Errorf("span chunk lengths do not cover the bytes")
		}
		if !bytes.Equal(types.ChatFrameChunkHash(body[off:off+int(n)], times[i]), hashes[i]) {
			return fmt.Errorf("span bytes do not match the chunk hash")
		}
		off += int(n)
	}
	if off != len(body) {
		return fmt.Errorf("span bytes do not match the chunk hash")
	}
	return chunkHashesReachCur(span, promptHash, hashes)
}

func chunkHashesReachCur(span *types.ChatFrameSpanEvidence, promptHash []byte, hashes [][]byte) error {
	var prev []byte
	if earlier := span.GetPrev(); earlier != nil && len(earlier.GetContentHash()) > 0 {
		prev = earlier.GetContentHash()
	} else {
		cur := span.GetCur()
		prev = types.ChatFrameSeed(cur.GetEscrowId(), cur.GetInferenceId(), promptHash)
	}
	if !bytes.Equal(types.ChatFrameCombine(prev, hashes), span.GetCur().GetContentHash()) {
		return fmt.Errorf("chunk hashes do not reach cur")
	}
	return nil
}

// ErrSignedErrorOversize is a terminal error larger than the diff cap.
// The gateway keeps MsgErrorMiss for it.
var ErrSignedErrorOversize = fmt.Errorf("signed error exceeds %d bytes", types.MaxSignedErrorProofBytes)

// CheckSignedError reports whether span is a chat-frame-signed terminal
// error for this inference. The opened chunk is span.span_bytes. Its hash
// chains from span.prev — the previous signature, or the stream seed when
// prev is absent — through chunk_hashes to span.cur. A receipt signed before
// execution is that prev; the error is not hashed as chunk 0.
// envelope is the stored response, and sha256(envelope) agrees with
// ResponseHash or ServedHash. The envelope's events cover the payload lines
// of the opened chunk. A context-window error is a valid error. allowed
// reports whether a recovered address may sign for the executor.
func CheckSignedError(escrow string, promptHash, responseHash, servedHash []byte, span *types.ChatFrameSpanEvidence, envelope []byte, allowed func(string) bool) error {
	event := span.GetSpanBytes()
	if len(event) > types.MaxSignedErrorProofBytes || len(envelope) > types.MaxSignedErrorProofBytes {
		return ErrSignedErrorOversize
	}
	if len(event) == 0 {
		return fmt.Errorf("signed error has no event")
	}
	if len(envelope) == 0 {
		return fmt.Errorf("signed error has no response")
	}
	cur := span.GetCur()
	if cur.GetEscrowId() != escrow {
		return fmt.Errorf("signed error frame does not bind the escrow")
	}
	if err := spanChainHolds(span, promptHash); err != nil {
		return fmt.Errorf("signed error event does not match the frame hash")
	}
	if err := frameSignerAllowed(cur, allowed); err != nil {
		return err
	}
	if err := requirePrevSignature(span, promptHash, allowed); err != nil {
		return err
	}
	if !sseclass.ClassifyChunk(event).Failed {
		return fmt.Errorf("signed error event is not a terminal error")
	}
	sum := sha256.Sum256(envelope)
	if !bytes.Equal(sum[:], responseHash) && !bytes.Equal(sum[:], servedHash) {
		return fmt.Errorf("signed error event does not match the finish hash")
	}
	if err := envelopeMatchesPrefix(envelope, event); err != nil {
		return err
	}
	if _, ok := completionapi.IsTerminalErrorResponse(envelope); !ok {
		return fmt.Errorf("signed error event is not a terminal error")
	}
	return nil
}

// envelopeMatchesPrefix reports that the stored envelope's events cover the
// payload data lines of the opened chunk, in order. Earlier chunks may add
// lines before that run. Protocol lines stay in the hash and out of the
// envelope.
func envelopeMatchesPrefix(envelope, prefix []byte) error {
	var body completionapi.SerializedStreamedResponse
	if err := json.Unmarshal(envelope, &body); err != nil || len(body.Events) == 0 {
		return fmt.Errorf("signed error response is not an event envelope")
	}
	lines := signedErrorPayloadLines(prefix)
	if len(lines) == 0 || !contiguousLines(body.Events, lines) {
		return fmt.Errorf("signed error envelope events are not the hashed prefix")
	}
	return nil
}

func contiguousLines(hay, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(hay) {
		return false
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		match := true
		for j := range needle {
			if hay[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func signedErrorPayloadLines(p []byte) []string {
	if len(p) == 0 {
		return nil
	}
	var lines []string
	for raw := range bytes.SplitSeq(p, []byte("\n")) {
		line := strings.TrimRight(string(raw), "\r")
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if strings.Contains(data, `"devshard_receipt"`) || strings.Contains(data, `"devshard_meta"`) {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// FalseEndFault reports a signature that sets end_of_stream on chunks that
// contain neither [DONE] nor a terminal error. A missing flag, a bad
// signature, or a broken chunk chain is an error. [DONE] or an error in the
// span is NONE.
func FalseEndFault(span *types.ChatFrameSpanEvidence, promptHash []byte, budget int, allowed func(string) bool) (types.ChallengeFault, error) {
	if span == nil || span.GetCur() == nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("false end has no cur")
	}
	if len(span.GetSpanBytes()) > gradeSpanBudget(budget) {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("false end exceeds the evidence budget")
	}
	if err := signedCountChain(span, promptHash); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	cur := span.GetCur()
	if err := frameSignerAllowed(cur, allowed); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	if err := requirePrevSignature(span, promptHash, allowed); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	if !cur.GetEndOfStream() {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("false end frame is not marked")
	}
	counted := sseclass.CountTokens(span.GetSpanBytes())
	if counted.Done || counted.Failed {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
	}
	return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
}

// EmptyChunkFault classifies a signed span. A bad signature, a broken hash
// chain, or an opened chunk past RevealedChunkCap(join) is an error. A span
// that does not start at the stream hash must carry the executor's signature
// on prev. STRIKE is a Rule 1 event that fits under the spill cap, or a
// zero-content only-[DONE] span. Anything else, including an oversized
// ignorable event, is NONE. join 0 is the default schedule.
func EmptyChunkFault(span *types.ChatFrameSpanEvidence, promptHash []byte, join uint32, allowed func(string) bool) (types.ChallengeFault, error) {
	if len(span.GetSpanBytes()) > types.RevealedChunkCap(join) {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("empty chunk exceeds the chunk cap")
	}
	if err := spanChainHolds(span, promptHash); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	cur := span.GetCur()
	if err := frameSignerAllowed(cur, allowed); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	if err := requirePrevSignature(span, promptHash, allowed); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	return classifyEmptySpan(span.GetSpanBytes()), nil
}

// requirePrevSignature demands the executor's signature on prev when the
// span begins after the stream hash. A present signature is checked either
// way, so a stream-start span cannot carry a signature that does not recover.
func requirePrevSignature(span *types.ChatFrameSpanEvidence, _ []byte, allowed func(string) bool) error {
	cur := span.GetCur()
	prev := span.GetPrev()
	if prev == nil || len(prev.GetContentHash()) == 0 {
		if prev != nil && len(prev.GetSig()) > 0 {
			return frameSignerAllowed(prev, allowed)
		}
		return nil
	}
	if len(prev.GetSig()) == 0 {
		return fmt.Errorf("span prev signature required")
	}
	if prev.GetEscrowId() != cur.GetEscrowId() || prev.GetInferenceId() != cur.GetInferenceId() {
		return fmt.Errorf("span prev does not match cur")
	}
	return frameSignerAllowed(prev, allowed)
}

func classifyEmptySpan(body []byte) types.ChallengeFault {
	c := sseclass.ClassifyChunk(body)
	// Rule 1 stands when the same chunk also has an error. Rule 2 does not:
	// an error is its own close. A signed-error miss is chosen by the gateway
	// before this strike is queued.
	if c.Rule1 || c.Rule2 {
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE
	}
	return types.ChallengeFault_CHALLENGE_FAULT_NONE
}

func frameSignerAllowed(frame *types.ChatFrameEvidence, allowed func(string) bool) error {
	if frame == nil || len(frame.GetSig()) == 0 {
		return fmt.Errorf("frame has no signature")
	}
	if allowed == nil {
		return fmt.Errorf("frame signer is not the executor")
	}
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId:    frame.GetEscrowId(),
		InferenceId: frame.GetInferenceId(),
		ContentHash: frame.GetContentHash(),
		TokenCount:  frame.GetTokenCount(),
		EndOfStream: frame.GetEndOfStream(),
	})
	if err != nil {
		return err
	}
	for _, key := range signing.RecoverCompactPubKeys(preimage, frame.GetSig()) {
		addr, err := signing.AddressFromPubKey(key)
		if err != nil {
			continue
		}
		if allowed(addr) {
			return nil
		}
	}
	return fmt.Errorf("frame signer is not the executor")
}

func chatStreamHash(escrowID string, inferenceID uint64, promptHash []byte) hash.Hash {
	h := sha256.New()
	writeLengthPrefixed(h, []byte(types.DomainChatFrame))
	writeLengthPrefixed(h, []byte(escrowID))
	h.Write(binary.BigEndian.AppendUint64(nil, inferenceID))
	writeLengthPrefixed(h, promptHash)
	return h
}

func writeLengthPrefixed(h hash.Hash, b []byte) {
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(b))))
	h.Write(b)
}

func spanChainHolds(span *types.ChatFrameSpanEvidence, promptHash []byte) error {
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
	if len(span.GetSpanBytes()) > types.RevealedChunkCap(types.MaxChatFrameJoin) {
		return fmt.Errorf("span revealed chunk exceeds the chunk cap")
	}
	if !bytes.Equal(types.ChatFrameChunkHash(span.GetSpanBytes(), span.GetRevealedTimestampUnixMs()), hashes[idx]) {
		return fmt.Errorf("span bytes do not match the revealed chunk hash")
	}
	return chunkHashesReachCur(span, promptHash, hashes)
}

func midstateSum(raw []byte) ([]byte, error) {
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
