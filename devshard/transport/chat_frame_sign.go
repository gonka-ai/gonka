package transport

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"time"

	"devshard/host"
	"devshard/signing"
	"devshard/sseclass"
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
		DefaultChatFrameSignEvery != int(types.DefaultChatFrameSignEvery) ||
		MaxChatFrameJoin != int(types.MaxChatFrameJoin) {
		panic("transport chat-frame defaults drifted from types")
	}
}

func chatFrameJoin(s *host.ChatFrameSchedule) int {
	var join uint32
	if s != nil {
		join = s.Join
	}
	return int(types.ClampedChatFrameJoin(join))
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

func chatFramePreimage(escrowID string, inferenceID uint64, contentHash []byte, tokenCount uint64, endOfStream bool) ([]byte, error) {
	return types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId:    escrowID,
		InferenceId: inferenceID,
		ContentHash: contentHash,
		TokenCount:  tokenCount,
		EndOfStream: endOfStream,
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
	EndOfStream bool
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
	return chatFramePreimage(e.EscrowID, e.InferenceID, e.ContentHash, e.TokenCount, e.EndOfStream)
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
func (s *ChatFrameSigner) sign(tokenCount uint64, timestampUnixMs int64, endOfStream bool) ([]byte, uint64, error) {
	s.endChunk(timestampUnixMs)
	if len(s.group) == 0 {
		return nil, 0, fmt.Errorf("sign chat frame: no chunk")
	}
	contentHash := types.ChatFrameCombine(s.prev, s.group)
	preimage, err := chatFramePreimage(s.escrowID, s.inferenceID, contentHash, tokenCount, endOfStream)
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
	windowTimes      []int64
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
	// errorSpan opens the chunk that contains the first terminal error.
	// errorPending waits until that chunk's signature has rolled.
	errorSpan       *types.ChatFrameSpanEvidence
	errorPending    bool
	errorEventStart uint64
	errorOversized  bool
	// notedBytes is how much of the stream NoteEvent has classified. A
	// signature's token count waits until the events in its prefix are noted.
	notedBytes    uint64
	pendingCounts []pendingTokenCount

	// spanBudget caps the bytes kept since the previous verified signature.
	// chatFrameJoin is the session schedule. Zero is the default join, and
	// it is the cap on an opened empty-chunk proof.
	spanBudget    int
	chatFrameJoin uint32
	// stopped is set by the first cancel proof. Later bytes are not parsed.
	stopped      bool
	windowBytes  int
	prevEvidence *types.ChatFrameEvidence
	prevMid      []byte
	spanFault    string
	faultChunk   int
	spanContent  uint64
	closedSpans  []closedChatSpan
	violations   []*types.ChatFrameSpanEvidence
	countSpans   []*types.ChatFrameSpanEvidence
	falseEnd     *types.ChatFrameSpanEvidence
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
	times  []int64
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
	end               bool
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

// SetChatFrameJoin records the schedule join that caps an opened empty chunk.
// Zero keeps the default join.
func (v *ChatFrameVerifier) SetChatFrameJoin(join uint32) {
	if v == nil {
		return
	}
	v.chatFrameJoin = join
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
func (v *ChatFrameVerifier) Frame(sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, endOfStream bool) {
	if v == nil || v.stopped {
		return
	}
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
		v.pending = append(v.pending, pendingFrameSig{frame: v.check.Frames, at: streamBytes, tokens: tokenCount, sig: sig, end: endOfStream})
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
	v.windowTimes = append(v.windowTimes, timestampUnixMs)
	v.chunk = sha256.New()
	v.chunkBuf = nil
	v.chunkOpen = 0
}

// Write folds decompressed stream bytes into the prefix hash, stopping at
// each byte a pending signature names. It does not parse the events. The
// reader that already has a finished event reports it with NoteEvent, and the
// token count is compared once those events cover the signature's prefix.
func (v *ChatFrameVerifier) Write(p []byte) {
	if v == nil || v.stopped || len(p) == 0 {
		return
	}
	v.absorb(p)
}

func (v *ChatFrameVerifier) absorb(p []byte) {
	for len(p) > 0 && v.check.Invalid == "" && !v.stopped {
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
	if v == nil || v.stopped || len(ev) == 0 {
		return
	}
	// A signature that closes before this event's last byte was signed while
	// the event was still open. It attests the count without this token.
	// Settle it before the token is recorded. One NoteEvent otherwise jumps
	// notedBytes over every signature inside the event and charges them all.
	if len(ev) > 1 {
		v.notedBytes += uint64(len(ev) - 1)
		v.settleCounts()
		v.notedBytes++
	} else {
		v.notedBytes += uint64(len(ev))
	}
	sc := scanSSE(ev)
	if sc.Finish {
		v.sawFinishReason = true
	}
	if sc.Failed {
		v.sawError = true
		if v.errorAt == 0 {
			v.errorAt = v.notedBytes
			v.noteErrorSpan(uint64(len(ev)))
		}
	}
	if sc.Kind == sseContent {
		v.contentTokens++
		v.spanContent++
	}
	// [DONE] with no finish_reason is a bad close. An error object is its
	// own close, so that stream is not this fault. The strike itself is the
	// chunk that contains this event, not the flags for the whole stream.
	if sc.CompletionKnown {
		v.completionTokens = sc.CompletionTokens
		v.completionKnown = true
	}
	if sc.Done {
		v.sawDone = true
		v.doneAt = v.notedBytes
	}
	if sc.Done && !v.sawFinishReason && !v.sawError {
		v.check.DoneWithoutFinish = true
	}
	// Settle the signed count before an empty-chunk reveal drops chunk
	// bytes. The count proof needs every chunk in the span.
	v.settleCounts()
	if chunkLooksEmpty(sc, ev) {
		fault := sseclass.ClassifyChunk(v.chunkBytes(v.notedBytes - uint64(len(ev))))
		if fault.Rule1 || fault.Rule2 {
			v.markEmptyChunk()
		}
	}
	if v.spanFault != "" {
		v.noteSpanFault(uint64(len(ev)))
	}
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
		if v.check.TokenCountMismatch && !tail {
			v.noteCountViolation(c.at)
		}
		if v.check.TokenCountMismatch {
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
	if v == nil || v.closed {
		return
	}
	if v.stopped {
		v.closed = true
		v.releaseProofBuffers()
		v.noteVerifiedSigner()
		return
	}
	v.closed = true
	// A trailing partial event is not a content token. The events NoteEvent
	// already classified are the whole count.
	v.notedBytes = v.streamBytes
	v.settleCounts()
	v.releaseSettledChunks()
	v.tailPending = true
	v.flushTail()
	if len(v.pending) > 0 {
		v.fail("the stream ended at %d bytes, before the %d a signature covers", v.streamBytes, v.pending[0].at)
	}
	v.noteVerifiedSigner()
}

// noteVerifiedSigner records the key that signed the frames already checked.
// A proof cut calls it without reading the rest of the stream.
func (v *ChatFrameVerifier) noteVerifiedSigner() {
	if v == nil || v.check.Signed > 0 {
		return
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
	if !v.stopped {
		v.fail("the signer is not the executor")
	}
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
	preimage, err := chatFramePreimage(v.escrowID, v.inferenceID, contentHash, p.tokens, p.end)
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

type sseKind = sseclass.Kind

const (
	sseIgnore   = sseclass.Ignore
	sseContent  = sseclass.Content
	sseTerminal = sseclass.Terminal
	sseProtocol = sseclass.Protocol
	// sseFinish is a finish_reason or usage event with no content token.
	sseFinish = sseclass.Finish
)

type sseClass = sseclass.Class
type sseFold = sseclass.Fold

func classifySSE(event []byte) sseKind {
	return scanSSE(event).Kind
}

func scanSSE(event []byte) sseClass {
	return sseclass.Scan(event)
}

func foldSSELine(f sseFold, line string) sseFold {
	return sseclass.FoldLine(f, line)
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

// chunkLooksEmpty reports an event that can make its chunk an empty-chunk
// strike. Content events skip the second read of the chunk.
func chunkLooksEmpty(sc sseClass, ev []byte) bool {
	if sc.Done {
		return true
	}
	return sc.Kind == sseIgnore && bytes.Contains(ev, []byte("data:")) && len(ev) <= chatGzipCoalesceMax
}
