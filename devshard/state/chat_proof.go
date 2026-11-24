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
	"devshard/types"
)

// ErrSignedErrorOversize is a terminal error larger than the diff cap.
// The gateway keeps MsgErrorMiss for it.
var ErrSignedErrorOversize = fmt.Errorf("signed error exceeds %d bytes", types.MaxSignedErrorProofBytes)

const contextLengthMarker = "maximum context length is "

// CheckSignedError reports whether prefix is a chat-frame-signed terminal
// error for this inference. prefix is the raw SSE the frame covers.
// envelope is the stored response, and sha256(envelope) agrees with
// ResponseHash or ServedHash. The envelope's events are the payload lines
// of that prefix. A context-window error is refused. allowed reports whether
// a recovered address may sign for the executor.
func CheckSignedError(escrow string, promptHash, responseHash, servedHash, prefix, envelope []byte, frame *types.ChatFrameEvidence, allowed func(string) bool) error {
	if len(prefix) > types.MaxSignedErrorProofBytes || len(envelope) > types.MaxSignedErrorProofBytes {
		return ErrSignedErrorOversize
	}
	if len(prefix) == 0 {
		return fmt.Errorf("signed error has no event")
	}
	if len(envelope) == 0 {
		return fmt.Errorf("signed error has no response")
	}
	if frame == nil || frame.GetEscrowId() != escrow {
		return fmt.Errorf("signed error frame does not bind the escrow")
	}
	if err := frameSignerAllowed(frame, allowed); err != nil {
		return err
	}
	chunkHash := types.ChatFrameChunkHash(prefix)
	contentHash := types.ChatFrameCombine(types.ChatFrameSeed(escrow, frame.GetInferenceId(), promptHash), [][]byte{chunkHash})
	if !bytes.Equal(contentHash, frame.GetContentHash()) {
		return fmt.Errorf("signed error event does not match the frame hash")
	}
	sum := sha256.Sum256(envelope)
	if !bytes.Equal(sum[:], responseHash) && !bytes.Equal(sum[:], servedHash) {
		return fmt.Errorf("signed error event does not match the finish hash")
	}
	if err := envelopeMatchesPrefix(envelope, prefix); err != nil {
		return err
	}
	details, ok := completionapi.IsTerminalErrorResponse(envelope)
	if !ok {
		return fmt.Errorf("signed error event is not a terminal error")
	}
	if strings.Contains(details.Message, contextLengthMarker) {
		return fmt.Errorf("context-window error is not a signed-error miss")
	}
	return nil
}

// envelopeMatchesPrefix reports that the stored envelope's events are the
// payload data lines of the hashed SSE prefix. Protocol lines stay in the
// hash and out of the envelope.
func envelopeMatchesPrefix(envelope, prefix []byte) error {
	var body completionapi.SerializedStreamedResponse
	if err := json.Unmarshal(envelope, &body); err != nil || len(body.Events) == 0 {
		return fmt.Errorf("signed error response is not an event envelope")
	}
	lines := signedErrorPayloadLines(prefix)
	if len(lines) != len(body.Events) {
		return fmt.Errorf("signed error envelope events are not the hashed prefix")
	}
	for i := range lines {
		if lines[i] != body.Events[i] {
			return fmt.Errorf("signed error envelope events are not the hashed prefix")
		}
	}
	return nil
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

// EmptyChunkFault classifies a signed span. A bad signature or a broken hash
// chain is an error. A span that does not start at the stream hash must carry
// the executor's signature on prev. STRIKE is a Rule 1 event that fits under
// the spill cap, or a zero-content only-[DONE] span. Anything else, including
// an oversized ignorable event, is NONE.
func EmptyChunkFault(span *types.ChatFrameSpanEvidence, promptHash []byte, allowed func(string) bool) (types.ChallengeFault, error) {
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
	var content, rule1 int
	var done, finish, failed bool
	for _, ev := range splitSSEEvents(body) {
		c := classifyProofEvent(ev)
		if c.content {
			content++
		}
		if c.done {
			done = true
		}
		if c.finish {
			finish = true
		}
		if c.failed {
			failed = true
		}
		if c.ignoreData {
			if len(ev) <= types.ChatGzipCoalesceMax {
				rule1++
			}
		}
	}
	if failed {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE
	}
	if rule1 > 0 {
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE
	}
	if content == 0 && done && !finish {
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE
	}
	return types.ChallengeFault_CHALLENGE_FAULT_NONE
}

type proofEvent struct {
	content    bool
	done       bool
	finish     bool
	failed     bool
	ignoreData bool
}

func classifyProofEvent(event []byte) proofEvent {
	var out proofEvent
	var sawFinish bool
	kind := proofIgnore
	for _, line := range strings.Split(string(event), "\n") {
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" {
			out.ignoreData = true
			continue
		}
		if data == "[DONE]" {
			out.done = true
			kind = proofTerminal
			break
		}
		var chunk struct {
			Error   json.RawMessage `json:"error"`
			Usage   json.RawMessage `json:"usage"`
			Choices []struct {
				FinishReason json.RawMessage `json:"finish_reason"`
				Delta        proofDelta      `json:"delta"`
				Message      proofDelta      `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			kind = proofContent
			continue
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			out.failed = true
			kind = proofTerminal
			break
		}
		if proofJSONPresent(chunk.Usage) {
			sawFinish = true
		}
		if len(chunk.Choices) == 0 {
			if kind != proofContent && !sawFinish {
				kind = proofProtocol
			}
			continue
		}
		for _, choice := range chunk.Choices {
			if proofJSONPresent(choice.FinishReason) {
				sawFinish = true
			}
			if choice.Delta.output() || choice.Message.output() {
				kind = proofContent
				break
			}
		}
	}
	switch kind {
	case proofContent:
		out.content = true
		out.ignoreData = false
	case proofTerminal:
		out.ignoreData = false
	default:
		if sawFinish {
			out.finish = true
			out.ignoreData = false
		} else if kind == proofIgnore && bytes.Contains(event, []byte("data:")) {
			out.ignoreData = true
		}
	}
	return out
}

type proofKind int

const (
	proofIgnore proofKind = iota
	proofContent
	proofTerminal
	proofProtocol
)

type proofDelta struct {
	Content          string          `json:"content"`
	Reasoning        string          `json:"reasoning"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
}

func (d proofDelta) output() bool {
	if d.Content != "" || d.Reasoning != "" || d.ReasoningContent != "" {
		return true
	}
	calls := strings.TrimSpace(string(d.ToolCalls))
	return calls != "" && calls != "null" && calls != "[]"
}

func proofJSONPresent(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != `""`
}

func splitSSEEvents(p []byte) [][]byte {
	var out [][]byte
	for len(p) > 0 {
		i := bytes.Index(p, []byte("\n\n"))
		if i < 0 {
			return out
		}
		out = append(out, p[:i+2])
		p = p[i+2:]
	}
	return out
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
	if len(span.GetSpanBytes()) > types.RevealedChunkCap(64) {
		return fmt.Errorf("span revealed chunk exceeds the chunk cap")
	}
	if !bytes.Equal(types.ChatFrameChunkHash(span.GetSpanBytes()), hashes[idx]) {
		return fmt.Errorf("span bytes do not match the revealed chunk hash")
	}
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
