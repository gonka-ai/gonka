package transport

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"strings"
	"time"

	"devshard/host"
	"devshard/signing"
	"devshard/types"
)

const (
	// DefaultChatFrameJoin is how many content tokens share one gzip chunk
	// after the first chunk, when the gateway asks for nothing else.
	// Must match types.DefaultChatFrameJoin.
	DefaultChatFrameJoin = 5
	// DefaultChatFrameSignEvery is how many chunks share one signature.
	// Must match types.DefaultChatFrameSignEvery.
	DefaultChatFrameSignEvery = 13
	// MaxChatFrameJoin bounds a gateway's request. A joined group holds tokens
	// until it fills. The gateway's inter-chunk stall allowance grows with
	// Join, so a group of this size is the same number of token intervals as
	// the default group is inside the base allowance.
	MaxChatFrameJoin = 64
	// MaxChatFrameSignEvery bounds how many chunks can pass between signatures.
	// The interval does not hold tokens.
	MaxChatFrameSignEvery = 4096
)

func init() {
	if DefaultChatFrameJoin != int(types.DefaultChatFrameJoin) ||
		DefaultChatFrameSignEvery != int(types.DefaultChatFrameSignEvery) {
		panic("transport chat-frame defaults drifted from types")
	}
}

func chatFrameJoin(s *host.ChatFrameSchedule) int {
	if s == nil || s.Join == 0 {
		return DefaultChatFrameJoin
	}
	return int(min(s.Join, MaxChatFrameJoin))
}

func chatFrameSignEvery(s *host.ChatFrameSchedule) int {
	if s == nil || s.SignEvery == 0 {
		return DefaultChatFrameSignEvery
	}
	return int(min(s.SignEvery, MaxChatFrameSignEvery))
}

// newChatStreamHash starts the running hash over a Chat stream's uncompressed
// bytes. The domain, escrow, inference and prompt hash come first, so a
// signature cannot be moved to another inference or another prompt.
func newChatStreamHash(escrowID string, inferenceID uint64, promptHash []byte) hash.Hash {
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

func chatFramePreimage(escrowID string, inferenceID uint64, contentHash []byte, tokenCount uint64) ([]byte, error) {
	return types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId:    escrowID,
		InferenceId: inferenceID,
		ContentHash: contentHash,
		TokenCount:  tokenCount,
	})
}

// ChatFrameEvidence is the cleartext a check needs for one signed Chat frame:
// the two ids, the running hash of the prefix, the content-token count in
// that prefix, and the compact signature. The gzip chunk is not one of the
// values, so the check does not inflate it.
type ChatFrameEvidence struct {
	EscrowID    string
	InferenceID uint64
	ContentHash []byte
	TokenCount  uint64
	Sig         []byte
}

// NewChatFrameEvidence copies the hash and the signature. The chunk stays
// with the caller.
func NewChatFrameEvidence(escrowID string, inferenceID uint64, contentHash []byte, tokenCount uint64, sig []byte) ChatFrameEvidence {
	return ChatFrameEvidence{
		EscrowID:    escrowID,
		InferenceID: inferenceID,
		ContentHash: append([]byte(nil), contentHash...),
		TokenCount:  tokenCount,
		Sig:         append([]byte(nil), sig...),
	}
}

// Preimage returns the bytes the executor signs for these values.
func (e ChatFrameEvidence) Preimage() ([]byte, error) {
	return chatFramePreimage(e.EscrowID, e.InferenceID, e.ContentHash, e.TokenCount)
}

// Verify reports whether pubkey signed Preimage.
func (e ChatFrameEvidence) Verify(pubkey []byte) bool {
	preimage, err := e.Preimage()
	if err != nil {
		return false
	}
	return signing.VerifyCompact(pubkey, preimage, e.Sig)
}

// ChatFrameSigner signs the uncompressed prefix of one Chat stream. Each
// chunk is hashed on its own. A signature covers the chain of those hashes
// back to the previous signature, so the newest signature still covers the
// whole prefix and a proof can open one chunk.
type ChatFrameSigner struct {
	signer         signing.Signer
	escrowID       string
	inferenceID    uint64
	chunk          hash.Hash
	chunkOpen      uint64
	group          [][]byte
	prev           []byte
	streamBytes    uint64
	signedBytes    uint64
	signedPreimage []byte
}

// NewChatFrameSigner starts the chunk-hash chain for one inference.
func NewChatFrameSigner(signer signing.Signer, escrowID string, inferenceID uint64, promptHash []byte) *ChatFrameSigner {
	return &ChatFrameSigner{
		signer:      signer,
		escrowID:    escrowID,
		inferenceID: inferenceID,
		chunk:       sha256.New(),
		prev:        types.ChatFrameSeed(escrowID, inferenceID, promptHash),
	}
}

func (s *ChatFrameSigner) add(p []byte) {
	if len(p) == 0 {
		return
	}
	s.chunk.Write(p)
	s.chunkOpen += uint64(len(p))
	s.streamBytes += uint64(len(p))
}

// endChunk records the hash of the uncompressed bytes added since the
// previous chunk, closed at timestampUnixMs. A chunk with no new bytes is
// skipped, and its timestamp is not hashed.
func (s *ChatFrameSigner) endChunk(timestampUnixMs int64) {
	if s == nil || s.chunkOpen == 0 {
		return
	}
	s.chunk.Write(binary.BigEndian.AppendUint64(nil, uint64(timestampUnixMs)))
	s.group = append(s.group, append([]byte(nil), s.chunk.Sum(nil)...))
	s.chunk = sha256.New()
	s.chunkOpen = 0
}

// hasUnsigned reports bytes the last signature does not cover.
func (s *ChatFrameSigner) hasUnsigned() bool {
	return s.streamBytes > s.signedBytes
}

// sign returns the compact signature over the prefix already absorbed, and
// the number of uncompressed bytes it covers. tokenCount is the content
// tokens in that prefix. The token held back to open the next chunk is not
// part of it, because its bytes are not added until that chunk is sent.
func (s *ChatFrameSigner) sign(tokenCount uint64, timestampUnixMs int64) ([]byte, uint64, error) {
	s.endChunk(timestampUnixMs)
	if len(s.group) == 0 {
		return nil, 0, fmt.Errorf("sign chat frame: no chunk")
	}
	contentHash := types.ChatFrameCombine(s.prev, s.group)
	preimage, err := chatFramePreimage(s.escrowID, s.inferenceID, contentHash, tokenCount)
	if err != nil {
		return nil, 0, err
	}
	full, err := s.signer.Sign(preimage)
	if err != nil {
		return nil, 0, fmt.Errorf("sign chat frame: %w", err)
	}
	sig, err := signing.CompactSignature(full)
	if err != nil {
		return nil, 0, err
	}
	s.prev = append([]byte(nil), contentHash...)
	s.group = nil
	s.signedBytes = s.streamBytes
	s.signedPreimage = preimage
	return sig, s.streamBytes, nil
}

// ChatFrameVerifier checks the frame signatures the gateway receives on one
// Chat stream. State holds the executor's addresses, not its key, and a
// compact signature recovers to one key per recovery id. Only the signer's key
// verifies the next signature too, so the candidates narrow by themselves, and
// Close asks whether the key left may sign. Nothing that can reach the chain
// runs while tokens are flowing, and no other key is ever asked about.
//
// The reader feeds every decompressed byte to Write in order. Each signature
// names how many uncompressed bytes it covers, and is checked as soon as the
// hash has reached exactly that many. Failures do not stop the stream; Check
// reports the first.
type ChatFrameVerifier struct {
	escrowID         string
	inferenceID      uint64
	authorized       func(address string) bool
	chunk            hash.Hash
	chunkOpen        uint64
	chunkEnds        []chunkMark
	group            [][]byte
	window           [][]byte
	chunkBuf         []byte
	prev             []byte
	streamBytes      uint64
	candidates       [][]byte
	verified         uint64
	pending          []pendingFrameSig
	lastAt           uint64
	check            host.ChatFrameCheck
	closed           bool
	contentTokens    uint64
	completionTokens uint64
	completionKnown  bool
	// doneAt is the stream offset of [DONE]. errorAt is the stream offset
	// of the first error. A signature that covers either is the tail, as
	// is the signature Close finds at the end of the hashed stream. Its
	// count is completion_tokens rather than the event count.
	doneAt          uint64
	errorAt         uint64
	sawFinishReason bool
	sawError        bool
	// notedBytes is how much of the stream NoteEvent has classified. A
	// signature's token count waits until the events in its prefix are noted.
	notedBytes    uint64
	pendingCounts []pendingTokenCount

	// spanBudget caps the bytes kept since the previous verified signature.
	spanBudget   int
	windowBytes  int
	prevEvidence *types.ChatFrameEvidence
	prevMid      []byte
	spanFault    string
	faultChunk   int
	spanContent  uint64
	closedSpans  []closedChatSpan
	violations   []*types.ChatFrameSpanEvidence
	tail         *types.ChatFrameEvidence
	sawDone      bool
	cut          bool
	overflow     string
	evidenceSink func(host.ChatEvidenceSnapshot)
	// tailPending is a tail update waiting for the next frame or Close.
	tailPending bool
	// evidenceSent is the last snapshot handed to the sink.
	evidenceSent bool
	sentComplete bool
	sentTailHash []byte
	// prefix is the hashed SSE from the start, kept while it fits in
	// MaxSignedErrorProofBytes. prefixDropped means a later byte would
	// pass that cap, so the prefix is not a signed-error proof.
	prefix        []byte
	prefixDropped bool
}

type closedChatSpan struct {
	at     uint64
	start  uint64
	span   *types.ChatFrameSpanEvidence
	chunks [][]byte
}

type pendingTokenCount struct {
	at, claimed uint64
	// events is the content-event count once the prefix at is fully noted.
	events uint64
	ready  bool
}

// chunkMark is one chunk the frame cursor closed, and the timestamp that
// entered its hash.
type chunkMark struct {
	at        uint64
	timestamp int64
}

func chatFrameNow() int64 { return time.Now().UnixMilli() }

type pendingFrameSig struct {
	frame, at, tokens uint64
	sig               []byte
}

// maxPendingFrameSigs bounds signatures the reader has not reached yet. A
// frame's bytes inflate as the next frames are read, so only a few wait.
const maxPendingFrameSigs = 64

// NewChatFrameVerifier starts the prefix hash the executor keeps. authorized
// reports whether a recovered address may sign for the executor's slot; it is
// called at most once, from Close.
func NewChatFrameVerifier(escrowID string, inferenceID uint64, promptHash []byte, authorized func(string) bool) *ChatFrameVerifier {
	return &ChatFrameVerifier{
		escrowID:    escrowID,
		inferenceID: inferenceID,
		authorized:  authorized,
		chunk:       sha256.New(),
		prev:        types.ChatFrameSeed(escrowID, inferenceID, promptHash),
	}
}

// SetSpanBudget caps the retained span. Zero keeps the default schedule budget.
func (v *ChatFrameVerifier) SetSpanBudget(n int) {
	if v == nil || n <= 0 {
		return
	}
	v.spanBudget = n
}

// NoteCut marks the stream as cut by the gateway, the client, or the transport.
// A cut stream is not complete.
func (v *ChatFrameVerifier) NoteCut() {
	if v == nil {
		return
	}
	v.cut = true
}

// SetEvidenceSink is called when a violation is snapshotted, when a coalesced
// tail is flushed at the next frame or at Close, and when the stream closes.
func (v *ChatFrameVerifier) SetEvidenceSink(fn func(host.ChatEvidenceSnapshot)) {
	if v == nil {
		return
	}
	v.evidenceSink = fn
}

// Frame records one received frame. tokenCount is the content-token count
// the signature claims for the prefix streamBytes names. An empty signature
// carries neither. timestampUnixMs closes the chunk streamBytes names and
// is part of that chunk's hash.
func (v *ChatFrameVerifier) Frame(sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64) {
	v.flushTail()
	v.check.Frames++
	if len(sig) != 0 && v.check.Invalid == "" {
		// Checked before queueing, so a signature waiting for its bytes holds at
		// most CompactSignatureSize of them.
		if len(sig) != signing.CompactSignatureSize {
			v.fail("frame %d: its signature is %d bytes, not %d", v.check.Frames, len(sig), signing.CompactSignatureSize)
			return
		}
		// Each signature covers new bytes. This also bounds the verification work
		// on a stream by its size.
		if streamBytes <= v.lastAt || streamBytes < v.streamBytes {
			v.fail("frame %d: its signature covers %d bytes, behind the stream", v.check.Frames, streamBytes)
			return
		}
		v.lastAt = streamBytes
		if len(v.pending) >= maxPendingFrameSigs {
			v.fail("frame %d: more than %d signatures ahead of the stream", v.check.Frames, maxPendingFrameSigs)
			return
		}
		v.pending = append(v.pending, pendingFrameSig{frame: v.check.Frames, at: streamBytes, tokens: tokenCount, sig: sig})
	}
	if streamBytes > 0 {
		v.noteChunkEnd(streamBytes, timestampUnixMs)
	}
}

// noteChunkEnd closes the uncompressed chunk that ends at. A frame whose
// cursor does not move, such as a trailer with no new bytes, adds nothing.
// The signature, when this frame has one, is queued before this runs so a
// chunk that has already arrived is checked immediately.
func (v *ChatFrameVerifier) noteChunkEnd(at uint64, timestampUnixMs int64) {
	if v == nil || at == 0 || v.check.Invalid != "" {
		return
	}
	var last uint64
	if n := len(v.chunkEnds); n > 0 {
		last = v.chunkEnds[n-1].at
	}
	if at < last {
		v.fail("frame %d: its chunk ends at %d, behind the stream", v.check.Frames, at)
		return
	}
	if at == last {
		return
	}
	v.chunkEnds = append(v.chunkEnds, chunkMark{at: at, timestamp: timestampUnixMs})
	if at == v.streamBytes {
		v.finishChunk(timestampUnixMs)
		v.chunkEnds = v.chunkEnds[:len(v.chunkEnds)-1]
		v.checkReached()
	}
}

func (v *ChatFrameVerifier) finishChunk(timestampUnixMs int64) {
	if v.chunkOpen == 0 {
		return
	}
	v.chunk.Write(binary.BigEndian.AppendUint64(nil, uint64(timestampUnixMs)))
	v.group = append(v.group, append([]byte(nil), v.chunk.Sum(nil)...))
	v.window = append(v.window, append([]byte(nil), v.chunkBuf...))
	v.chunk = sha256.New()
	v.chunkBuf = nil
	v.chunkOpen = 0
}

// Write folds decompressed stream bytes into the prefix hash, stopping at
// each byte a pending signature names. It does not parse the events. The
// reader that already has a finished event reports it with NoteEvent, and the
// token count is compared once those events cover the signature's prefix.
func (v *ChatFrameVerifier) Write(p []byte) {
	v.absorb(p)
}

func (v *ChatFrameVerifier) absorb(p []byte) {
	for len(p) > 0 && v.check.Invalid == "" {
		take := len(p)
		if len(v.chunkEnds) > 0 && v.chunkEnds[0].at > v.streamBytes {
			remain := v.chunkEnds[0].at - v.streamBytes
			if remain < uint64(take) {
				take = int(remain)
			}
		}
		if take == 0 {
			return
		}
		v.chunk.Write(p[:take])
		v.chunkOpen += uint64(take)
		v.chunkBuf = append(v.chunkBuf, p[:take]...)
		v.streamBytes += uint64(take)
		v.retainSpan(p[:take])
		v.retainPrefix(p[:take])
		p = p[take:]
		if len(v.chunkEnds) > 0 && v.streamBytes == v.chunkEnds[0].at {
			v.finishChunk(v.chunkEnds[0].timestamp)
			v.chunkEnds = v.chunkEnds[1:]
			v.checkReached()
		}
	}
}

func (v *ChatFrameVerifier) retainPrefix(p []byte) {
	if v.prefixDropped || len(p) == 0 {
		return
	}
	if len(v.prefix)+len(p) > types.MaxSignedErrorProofBytes {
		v.prefix = nil
		v.prefixDropped = true
		return
	}
	v.prefix = append(v.prefix, p...)
}

// maxChatFrameEventScan is the unfinished-event size where the executor stops
// retaining a line's body. A complete line is classified, the class is kept
// until the blank line, and the body is dropped. Later events are still
// counted. The gateway classifies the finished event NoteEvent already holds,
// so a line of this size is counted here too.
const maxChatFrameEventScan = 1 << 20

// NoteEvent classifies one finished SSE event with the same predicate the
// executor used to schedule it. Write has already hashed these bytes. A line
// longer than the executor's scan cap is still classified: the reader already
// has the finished event.
func (v *ChatFrameVerifier) NoteEvent(ev []byte) {
	if v == nil || len(ev) == 0 {
		return
	}
	v.notedBytes += uint64(len(ev))
	sc := scanSSE(ev)
	if sc.finish {
		v.sawFinishReason = true
	}
	if sc.failed {
		v.sawError = true
		if v.errorAt == 0 {
			v.errorAt = v.notedBytes
		}
	}
	if sc.kind == sseContent {
		v.contentTokens++
		v.spanContent++
	}
	// [DONE] with no finish_reason is a bad close. An error object is its
	// own close, so that stream is not this fault.
	if sc.completionKnown {
		v.completionTokens = sc.completionTokens
		v.completionKnown = true
	}
	if sc.done {
		v.sawDone = true
		v.doneAt = v.notedBytes
	}
	if sc.done && !v.sawFinishReason && !v.sawError {
		v.check.DoneWithoutFinish = true
		if v.spanContent == 0 {
			v.markEmptyChunk()
		}
	}
	if sc.kind == sseIgnore && bytes.Contains(ev, []byte("data:")) && len(ev) <= chatGzipCoalesceMax {
		v.markEmptyChunk()
	}
	if v.spanFault != "" {
		v.noteSpanFault(uint64(len(ev)))
	}
	v.settleCounts()
}

func (v *ChatFrameVerifier) markEmptyChunk() {
	if v.spanFault != "" {
		return
	}
	v.spanFault = "empty_chunk"
	if v.chunkOpen > 0 || len(v.window) == 0 {
		v.faultChunk = len(v.window)
		return
	}
	v.faultChunk = len(v.window) - 1
}

func (v *ChatFrameVerifier) noteVerifiedCount(claimed, at uint64) {
	v.check.TokenCounts = append(v.check.TokenCounts, claimed)
	if v.check.TokenCountMismatch {
		return
	}
	v.pendingCounts = append(v.pendingCounts, pendingTokenCount{at: at, claimed: claimed})
	v.settleCounts()
}

func (v *ChatFrameVerifier) settleCounts() {
	for len(v.pendingCounts) > 0 && v.notedBytes >= v.pendingCounts[0].at {
		c := v.pendingCounts[0]
		if !c.ready {
			c.events = v.contentTokens
			c.ready = true
			v.pendingCounts[0] = c
		}
		// The newest signature may be the one Close signs. Hold it until
		// another signature arrives, or until the stream ends.
		tail := v.countIsTail(c)
		if !tail && !v.closed && len(v.pendingCounts) == 1 {
			break
		}
		v.pendingCounts = v.pendingCounts[1:]
		v.check.TokenCount = c.claimed
		v.check.ContentTokens = v.contentTokens
		expected := SignedFrameTokenCount(c.events, v.completionTokens, v.completionKnown, tail)
		v.check.TokenCountMismatch = c.claimed != expected
		if v.check.TokenCountMismatch {
			v.noteCountViolation(c.at)
			v.pendingCounts = nil
			v.dropSettledSpanBytes()
			return
		}
	}
	v.dropSettledSpanBytes()
}

// countIsTail reports the signature that ends the hashed stream. That is
// the frame covering [DONE] or the first error, or the frame that reaches
// the end when the stream closes. The receipt flush is not one of these.
func (v *ChatFrameVerifier) countIsTail(c pendingTokenCount) bool {
	if v.doneAt > 0 && c.at >= v.doneAt {
		return true
	}
	if v.errorAt > 0 && c.at >= v.errorAt {
		return true
	}
	return v.closed && c.at >= v.streamBytes
}

// Close reports a signature whose bytes never arrived, and whether the key
// that signed the stream may sign for the executor.
func (v *ChatFrameVerifier) Close() {
	if v.closed {
		return
	}
	v.closed = true
	// A trailing partial event is not a content token. The events NoteEvent
	// already classified are the whole count.
	v.notedBytes = v.streamBytes
	v.settleCounts()
	v.tailPending = true
	v.flushTail()
	if len(v.pending) > 0 {
		v.fail("the stream ended at %d bytes, before the %d a signature covers", v.streamBytes, v.pending[0].at)
	}
	// Two candidates are left only after a single signature, or when the
	// second did not verify under either; the latter already failed, and
	// its candidates are keys no one signed with.
	if len(v.candidates) == 0 || (len(v.candidates) > 1 && v.check.Invalid != "") {
		return
	}
	for _, key := range v.candidates {
		if addr, err := signing.AddressFromPubKey(key); err == nil && v.authorized != nil && v.authorized(addr) {
			v.check.Signed = v.verified
			return
		}
	}
	v.fail("the signer is not the executor")
}

func (v *ChatFrameVerifier) checkReached() {
	for len(v.pending) > 0 && v.check.Invalid == "" && v.pending[0].at == v.streamBytes {
		p := v.pending[0]
		v.pending = v.pending[1:]
		v.verify(p)
	}
}

func (v *ChatFrameVerifier) verify(p pendingFrameSig) {
	if len(v.group) == 0 {
		v.fail("frame %d: it covers no chunk", p.frame)
		return
	}
	contentHash := types.ChatFrameCombine(v.prev, v.group)
	preimage, err := chatFramePreimage(v.escrowID, v.inferenceID, contentHash, p.tokens)
	if err != nil {
		v.fail("%v", err)
		return
	}
	if v.candidates == nil {
		v.candidates = signing.RecoverCompactPubKeys(preimage, p.sig)
		if len(v.candidates) == 0 {
			v.fail("frame %d: no key recovers from it", p.frame)
			return
		}
		v.verified++
		v.rollSpan(p, contentHash)
		v.prev = append([]byte(nil), contentHash...)
		v.group = nil
		v.noteVerifiedCount(p.tokens, p.at)
		return
	}
	var kept [][]byte
	for _, key := range v.candidates {
		if signing.VerifyCompact(key, preimage, p.sig) {
			kept = append(kept, key)
		}
	}
	if len(kept) == 0 {
		v.fail("frame %d: it does not match the stream", p.frame)
		return
	}
	v.candidates = kept
	v.verified++
	v.rollSpan(p, contentHash)
	v.prev = append([]byte(nil), contentHash...)
	v.group = nil
	v.noteVerifiedCount(p.tokens, p.at)
}

func (v *ChatFrameVerifier) fail(format string, args ...any) {
	if v.check.Invalid == "" {
		v.check.Invalid = fmt.Sprintf(format, args...)
	}
	v.pending = nil
}

// Check is the result. Signed is counted once Close has identified the
// signer.
func (v *ChatFrameVerifier) Check() host.ChatFrameCheck {
	return v.check
}

type sseKind int

const (
	sseIgnore sseKind = iota
	sseContent
	sseTerminal
	sseProtocol
	// sseFinish is a finish_reason or usage event with no content token.
	// It is held until [DONE] and written into that same tail.
	sseFinish
)

// sseClass is one finished SSE event. finish is a non-empty finish_reason.
// done is [DONE]. failed is an error object. completionTokens is
// usage.completion_tokens from the same parse that classified the event.
// A present zero counts as reported. The first data line that carries the
// field wins.
type sseClass struct {
	kind             sseKind
	finish           bool
	done             bool
	failed           bool
	completionTokens uint64
	completionKnown  bool
}

// sseFold is the class of an event built one complete line at a time.
// active means some of those lines were already sent and dropped. carryNewline
// means the dropped bytes ended on '\n', so the next '\n' ends the event.
// stop means a terminal line ended the classification.
type sseFold struct {
	class            sseClass
	sawFinish        bool
	active           bool
	carryNewline     bool
	stop             bool
	completionTokens uint64
	completionKnown  bool
}

// resolved applies the finish-without-content rule once the event has ended.
func (f sseFold) resolved() sseClass {
	if f.stop {
		return f.withCompletion(f.class)
	}
	out := f.class
	if out.kind != sseContent && f.sawFinish {
		out.kind = sseFinish
	}
	return f.withCompletion(out)
}

func (f sseFold) withCompletion(out sseClass) sseClass {
	out.completionTokens = f.completionTokens
	out.completionKnown = f.completionKnown
	return out
}

// classifySSE reads one finished SSE event. A content token is a non-empty
// content, reasoning, or tool-call delta, or a data line that is not JSON.
// [DONE] and an error object are terminal. A finish_reason or usage object
// with no content token is sseFinish: it joins [DONE] and is not a token.
// JSON with no choices and no usage (the receipt, devshard_meta) is protocol
// and stays in the stream. A role-only delta, an empty delta, and a comment
// are ignored: they do not join, sign, or count.
func classifySSE(event []byte) sseKind {
	return scanSSE(event).kind
}

func scanSSE(event []byte) sseClass {
	var f sseFold
	for _, line := range strings.Split(string(event), "\n") {
		f = foldSSELine(f, line)
	}
	return f.resolved()
}

// foldSSELine updates the class with one SSE line. A later line can still
// change it: content wins over finish. The line itself is not retained.
// usage.completion_tokens is read in this same decode. After a terminal line
// the class stays put, and a later line can still supply the first count.
func foldSSELine(f sseFold, line string) sseFold {
	if f.stop && f.completionKnown {
		return f
	}
	data, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return f
	}
	data = strings.TrimSpace(data)
	if data == "" {
		return f
	}
	if data == "[DONE]" {
		if f.stop {
			return f
		}
		f.class.kind = sseTerminal
		f.class.done = true
		f.stop = true
		return f
	}
	var chunk struct {
		Error   json.RawMessage `json:"error"`
		Usage   sseUsage        `json:"usage"`
		Choices []struct {
			FinishReason json.RawMessage `json:"finish_reason"`
			Delta        sseDelta        `json:"delta"`
			Message      sseDelta        `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		if f.stop {
			return f
		}
		f.class.kind = sseContent
		return f
	}
	f.noteUsage(chunk.Usage)
	if f.stop {
		return f
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		f.class.kind = sseTerminal
		f.class.failed = true
		f.stop = true
		return f
	}
	if len(chunk.Choices) == 0 {
		if f.class.kind != sseContent && !f.sawFinish {
			f.class.kind = sseProtocol
		}
		return f
	}
	for _, choice := range chunk.Choices {
		if jsonPresent(choice.FinishReason) {
			f.sawFinish = true
			f.class.finish = true
		}
		if choice.Delta.carriesOutput() || choice.Message.carriesOutput() {
			f.class.kind = sseContent
			break
		}
	}
	return f
}

// sseUsage is the usage object from the classify decode. present is a
// non-null usage value. known is a present completion_tokens, including zero.
// A non-object usage stays present and does not fail the chunk decode.
type sseUsage struct {
	present bool
	tokens  *uint64
	known   bool
}

func (u *sseUsage) UnmarshalJSON(data []byte) error {
	raw := bytes.TrimSpace(data)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	u.present = true
	if raw[0] != '{' {
		return nil
	}
	var body struct {
		CompletionTokens *uint64 `json:"completion_tokens"`
	}
	if json.Unmarshal(raw, &body) != nil || body.CompletionTokens == nil {
		return nil
	}
	u.tokens = body.CompletionTokens
	u.known = true
	return nil
}

func (f *sseFold) noteUsage(u sseUsage) {
	if u.present {
		f.sawFinish = true
	}
	if u.known && !f.completionKnown {
		f.completionTokens = *u.tokens
		f.completionKnown = true
	}
}

// jsonPresent reports a JSON value that is there and is not null or "".
func jsonPresent(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != `""`
}

func sseEventContentToken(event []byte) bool {
	return classifySSE(event) == sseContent
}

// ContentTokens counts finished SSE events in p that the signature schedule
// counts as content tokens. A trailing partial event is not a token. One
// joined frame can carry several events, so the count is not the chunk count.
func ContentTokens(p []byte) int {
	n := 0
	for len(p) > 0 {
		i := bytes.Index(p, []byte("\n\n"))
		if i < 0 {
			return n
		}
		if sseEventContentToken(p[:i+2]) {
			n++
		}
		p = p[i+2:]
	}
	return n
}

func sseEventTerminal(event []byte) bool {
	return classifySSE(event) == sseTerminal
}

// sseEventCarriesOutput reports whether a finished SSE event is something the
// client waits for: a content token, an error, or [DONE].
func sseEventCarriesOutput(event []byte) bool {
	return sseEventContentToken(event) || sseEventTerminal(event)
}

type sseDelta struct {
	Content          string          `json:"content"`
	Reasoning        string          `json:"reasoning"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
}

func (d sseDelta) carriesOutput() bool {
	if d.Content != "" || d.Reasoning != "" || d.ReasoningContent != "" {
		return true
	}
	calls := strings.TrimSpace(string(d.ToolCalls))
	return calls != "" && calls != "null" && calls != "[]"
}
