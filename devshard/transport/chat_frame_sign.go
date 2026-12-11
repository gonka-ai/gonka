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
	// MaxChatFrameJoin bounds Join. Must match types.MaxChatFrameJoin.
	MaxChatFrameJoin = 64
	// MaxChatFrameSignEvery bounds SignEvery. Must match types.MaxChatFrameSignEvery.
	MaxChatFrameSignEvery = 4096
)

func init() {
	if DefaultChatFrameJoin != int(types.DefaultChatFrameJoin) ||
		DefaultChatFrameSignEvery != int(types.DefaultChatFrameSignEvery) ||
		MaxChatFrameJoin != int(types.MaxChatFrameJoin) ||
		MaxChatFrameSignEvery != int(types.MaxChatFrameSignEvery) {
		panic("transport chat-frame schedule bounds drifted from types")
	}
}

func chatFrameJoin(s *host.ChatFrameSchedule) int {
	if s == nil || s.Join == types.ChatFrameUnset {
		return DefaultChatFrameJoin
	}
	return int(min(s.Join, MaxChatFrameJoin))
}

func chatFrameSignEvery(s *host.ChatFrameSchedule) int {
	if s == nil || s.SignEvery == types.ChatFrameUnset {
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

func chatFramePreimage(escrowID string, inferenceID uint64, contentHash []byte, tokenCount uint64, chunkTokenCounts []uint64) ([]byte, error) {
	return types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId:         escrowID,
		InferenceId:      inferenceID,
		ContentHash:      contentHash,
		TokenCount:       tokenCount,
		ChunkTokenCounts: chunkTokenCounts,
	})
}

func sumUint64(vals []uint64) uint64 {
	var n uint64
	for _, v := range vals {
		n += v
	}
	return n
}

func copyUint64(vals []uint64) []uint64 {
	if len(vals) == 0 {
		return nil
	}
	return append([]uint64(nil), vals...)
}

// ChatFrameEvidence is the cleartext a check needs for one signed Chat frame:
// the two ids, the running hash of the prefix, the content-token count in
// that prefix, the per-chunk counts since the previous signature, and the
// compact signature. The gzip chunk is not one of the values, so the check
// does not inflate it.
type ChatFrameEvidence struct {
	EscrowID         string
	InferenceID      uint64
	ContentHash      []byte
	TokenCount       uint64
	ChunkTokenCounts []uint64
	Sig              []byte
}

// NewChatFrameEvidence copies the hash, per-chunk counts, and the signature.
// The chunk stays with the caller.
func NewChatFrameEvidence(escrowID string, inferenceID uint64, contentHash []byte, tokenCount uint64, chunkTokenCounts []uint64, sig []byte) ChatFrameEvidence {
	return ChatFrameEvidence{
		EscrowID:         escrowID,
		InferenceID:      inferenceID,
		ContentHash:      append([]byte(nil), contentHash...),
		TokenCount:       tokenCount,
		ChunkTokenCounts: copyUint64(chunkTokenCounts),
		Sig:              append([]byte(nil), sig...),
	}
}

// Preimage returns the bytes the executor signs for these values.
func (e ChatFrameEvidence) Preimage() ([]byte, error) {
	return chatFramePreimage(e.EscrowID, e.InferenceID, e.ContentHash, e.TokenCount, e.ChunkTokenCounts)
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
// whole prefix and a proof can open one chunk. Per-chunk content-token
// counts for the same window are signed beside the cumulative token_count.
type ChatFrameSigner struct {
	signer         signing.Signer
	escrowID       string
	inferenceID    uint64
	chunk          hash.Hash
	chunkOpen      uint64
	group          [][]byte
	groupCounts    []uint64
	prev           []byte
	streamBytes    uint64
	signedBytes    uint64
	signedTokens   uint64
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
// previous chunk, closed at timestampUnixMs, and the content tokens in that
// chunk. A chunk with no new bytes is skipped, and its timestamp is not
// hashed.
func (s *ChatFrameSigner) endChunk(timestampUnixMs int64, contentTokens uint64) {
	if s == nil || s.chunkOpen == 0 {
		return
	}
	s.chunk.Write(binary.BigEndian.AppendUint64(nil, uint64(timestampUnixMs)))
	s.group = append(s.group, append([]byte(nil), s.chunk.Sum(nil)...))
	s.groupCounts = append(s.groupCounts, contentTokens)
	s.chunk = sha256.New()
	s.chunkOpen = 0
}

// hasUnsigned reports bytes the last signature does not cover.
func (s *ChatFrameSigner) hasUnsigned() bool {
	return s.streamBytes > s.signedBytes
}

// sign returns the compact signature over the prefix already absorbed, the
// number of uncompressed bytes it covers, and the per-chunk content-token
// counts in that window. tokenCount is the content tokens in that prefix.
// An open chunk is closed with the remaining window tokens. The token held
// back to open the next chunk is not part of it, because its bytes are not
// added until that chunk is sent.
func (s *ChatFrameSigner) sign(tokenCount uint64, timestampUnixMs int64) ([]byte, uint64, []uint64, error) {
	if tokenCount < s.signedTokens {
		return nil, 0, nil, fmt.Errorf("sign chat frame: token count %d behind signed %d", tokenCount, s.signedTokens)
	}
	window := tokenCount - s.signedTokens
	summed := sumUint64(s.groupCounts)
	if s.chunkOpen > 0 {
		if summed > window {
			return nil, 0, nil, fmt.Errorf("sign chat frame: chunk counts sum to %d, above window %d", summed, window)
		}
		s.endChunk(timestampUnixMs, window-summed)
	}
	if len(s.group) == 0 {
		return nil, 0, nil, fmt.Errorf("sign chat frame: no chunk")
	}
	if sumUint64(s.groupCounts) != window {
		return nil, 0, nil, fmt.Errorf("sign chat frame: chunk counts sum to %d, not window %d", sumUint64(s.groupCounts), window)
	}
	if len(s.groupCounts) != len(s.group) {
		return nil, 0, nil, fmt.Errorf("sign chat frame: %d chunk counts for %d chunks", len(s.groupCounts), len(s.group))
	}
	contentHash := types.ChatFrameCombine(s.prev, s.group)
	counts := copyUint64(s.groupCounts)
	preimage, err := chatFramePreimage(s.escrowID, s.inferenceID, contentHash, tokenCount, counts)
	if err != nil {
		return nil, 0, nil, err
	}
	full, err := s.signer.Sign(preimage)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("sign chat frame: %w", err)
	}
	sig, err := signing.CompactSignature(full)
	if err != nil {
		return nil, 0, nil, err
	}
	s.prev = append([]byte(nil), contentHash...)
	s.group = nil
	s.groupCounts = nil
	s.signedBytes = s.streamBytes
	s.signedTokens = tokenCount
	s.signedPreimage = preimage
	return sig, s.streamBytes, counts, nil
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
	escrowID        string
	inferenceID     uint64
	authorized      func(address string) bool
	chunk           hash.Hash
	chunkOpen       uint64
	chunkEnds       []chunkMark
	group           [][]byte
	prev            []byte
	streamBytes     uint64
	candidates      [][]byte
	verified        uint64
	pending         []pendingFrameSig
	lastAt          uint64
	check           host.ChatFrameCheck
	closed          bool
	contentTokens   uint64
	sawFinishReason bool
	sawError        bool
	// notedBytes is how much of the stream NoteEvent has classified. A
	// signature's token count waits until the events in its prefix are noted.
	notedBytes    uint64
	pendingCounts []pendingTokenCount
	// pendingActualEnds are chunk byte cursors waiting for NoteEvent to
	// catch up so the verifier can seal that chunk's content-token count.
	// contentEnds are the stream offsets where content events finished; a
	// token belongs to the chunk that contains that end, so a spilled body
	// that crosses an earlier chunk still counts in the chunk that closed
	// the event.
	pendingActualEnds []uint64
	contentEnds       []uint64
	actualCounts      []uint64
	signedTokens      uint64
	pendingChunkCheck []pendingChunkCount
}

type pendingTokenCount struct {
	at, claimed uint64
}

type pendingChunkCount struct {
	at      uint64
	claimed []uint64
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
	chunkCounts       []uint64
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

// Frame records one received frame. tokenCount is the content-token count
// the signature claims for the prefix streamBytes names. chunkTokenCounts
// is the per-chunk claim for the same window; an empty signature carries
// neither. timestampUnixMs closes the chunk streamBytes names and is part
// of that chunk's hash.
func (v *ChatFrameVerifier) Frame(sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, chunkTokenCounts []uint64) {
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
		v.pending = append(v.pending, pendingFrameSig{
			frame:       v.check.Frames,
			at:          streamBytes,
			tokens:      tokenCount,
			chunkCounts: copyUint64(chunkTokenCounts),
			sig:         sig,
		})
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
	last := v.streamBytes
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
	v.pendingActualEnds = append(v.pendingActualEnds, v.streamBytes)
	v.chunk = sha256.New()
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
		v.streamBytes += uint64(take)
		p = p[take:]
		if len(v.chunkEnds) > 0 && v.streamBytes == v.chunkEnds[0].at {
			v.finishChunk(v.chunkEnds[0].timestamp)
			v.chunkEnds = v.chunkEnds[1:]
			v.checkReached()
		}
	}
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
	}
	if sc.kind == sseContent {
		v.contentTokens++
		v.contentEnds = append(v.contentEnds, v.notedBytes)
	}
	// [DONE] with no finish_reason is a bad close. An error object is its
	// own close, so that stream is not this fault.
	if sc.done && !v.sawFinishReason && !v.sawError {
		v.check.DoneWithoutFinish = true
	}
	v.settleActualCounts()
	v.settleCounts()
	v.settleChunkCounts()
}

func (v *ChatFrameVerifier) noteVerifiedCount(claimed uint64, at uint64, chunkCounts []uint64) {
	v.check.TokenCounts = append(v.check.TokenCounts, claimed)
	if v.check.TokenCountMismatch {
		return
	}
	v.pendingCounts = append(v.pendingCounts, pendingTokenCount{at: at, claimed: claimed})
	v.pendingChunkCheck = append(v.pendingChunkCheck, pendingChunkCount{at: at, claimed: copyUint64(chunkCounts)})
	v.settleActualCounts()
	v.settleCounts()
	v.settleChunkCounts()
}

func (v *ChatFrameVerifier) settleActualCounts() {
	for len(v.pendingActualEnds) > 0 && v.notedBytes >= v.pendingActualEnds[0] {
		at := v.pendingActualEnds[0]
		v.pendingActualEnds = v.pendingActualEnds[1:]
		var n uint64
		for len(v.contentEnds) > 0 && v.contentEnds[0] <= at {
			v.contentEnds = v.contentEnds[1:]
			n++
		}
		v.actualCounts = append(v.actualCounts, n)
	}
}

func (v *ChatFrameVerifier) settleCounts() {
	for len(v.pendingCounts) > 0 && v.notedBytes >= v.pendingCounts[0].at {
		c := v.pendingCounts[0]
		v.pendingCounts = v.pendingCounts[1:]
		v.check.TokenCount = c.claimed
		v.check.ContentTokens = v.contentTokens
		v.check.TokenCountMismatch = c.claimed != v.contentTokens
		if v.check.TokenCountMismatch {
			v.pendingCounts = nil
			v.pendingChunkCheck = nil
			return
		}
	}
}

func (v *ChatFrameVerifier) settleChunkCounts() {
	if v.check.TokenCountMismatch {
		return
	}
	v.settleActualCounts()
	for len(v.pendingChunkCheck) > 0 && v.notedBytes >= v.pendingChunkCheck[0].at {
		c := v.pendingChunkCheck[0]
		if len(v.actualCounts) < len(c.claimed) {
			return
		}
		v.pendingChunkCheck = v.pendingChunkCheck[1:]
		actual := v.actualCounts[:len(c.claimed)]
		v.actualCounts = v.actualCounts[len(c.claimed):]
		for i := range c.claimed {
			if c.claimed[i] != actual[i] {
				v.check.ContentTokens = v.contentTokens
				v.check.TokenCountMismatch = true
				v.pendingCounts = nil
				v.pendingChunkCheck = nil
				return
			}
		}
	}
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
	v.settleActualCounts()
	v.settleCounts()
	v.settleChunkCounts()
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
	if p.tokens < v.signedTokens {
		v.fail("frame %d: its token count %d is behind signed %d", p.frame, p.tokens, v.signedTokens)
		return
	}
	window := p.tokens - v.signedTokens
	if len(p.chunkCounts) != len(v.group) {
		v.fail("frame %d: %d chunk counts for %d chunks", p.frame, len(p.chunkCounts), len(v.group))
		return
	}
	if sumUint64(p.chunkCounts) != window {
		v.fail("frame %d: chunk counts sum to %d, not window %d", p.frame, sumUint64(p.chunkCounts), window)
		return
	}
	contentHash := types.ChatFrameCombine(v.prev, v.group)
	preimage, err := chatFramePreimage(v.escrowID, v.inferenceID, contentHash, p.tokens, p.chunkCounts)
	if err != nil {
		v.fail("%v", err)
		return
	}
	// Recover accepts high-S; VerifyCompact rejects it. Filter so the live
	// path matches ChatFrameEvidence.Verify (and later signatures).
	keys := v.candidates
	first := keys == nil
	if first {
		keys = signing.RecoverCompactPubKeys(preimage, p.sig)
	}
	var kept [][]byte
	for _, key := range keys {
		if signing.VerifyCompact(key, preimage, p.sig) {
			kept = append(kept, key)
		}
	}
	if len(kept) == 0 {
		if first {
			v.fail("frame %d: no key recovers from it", p.frame)
		} else {
			v.fail("frame %d: it does not match the stream", p.frame)
		}
		return
	}
	v.candidates = kept
	v.verified++
	v.prev = append([]byte(nil), contentHash...)
	v.group = nil
	v.noteVerifiedCount(p.tokens, p.at, p.chunkCounts)
	v.signedTokens = p.tokens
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
// done is [DONE]. failed is an error object.
type sseClass struct {
	kind   sseKind
	finish bool
	done   bool
	failed bool
}

// sseFold is the class of an event built one complete line at a time.
// active means some of those lines were already sent and dropped. carryNewline
// means the dropped bytes ended on '\n', so the next '\n' ends the event.
// stop means a terminal line ended the classification.
type sseFold struct {
	class        sseClass
	sawFinish    bool
	active       bool
	carryNewline bool
	stop         bool
}

// resolved applies the finish-without-content rule once the event has ended.
func (f sseFold) resolved() sseClass {
	if f.stop {
		return f.class
	}
	out := f.class
	if out.kind == sseContent {
		return out
	}
	if f.sawFinish {
		out.kind = sseFinish
	}
	return out
}

// classifySSE reads one finished SSE event. A content token is a non-empty
// content, reasoning, or tool-call delta, or a data line that is not JSON.
// [DONE] and an error object are terminal. A finish_reason or usage object
// with no content token is sseFinish: it joins [DONE] and is not a token.
// JSON with no choices and no usage (the receipt, devshard_meta) is protocol
// and stays in the stream. A role-only delta, an empty delta, and a comment
// are not tokens: they stay on the wire for the served hash but do not join,
// sign, or count.
func classifySSE(event []byte) sseKind {
	return scanSSE(event).kind
}

func scanSSE(event []byte) sseClass {
	var f sseFold
	for _, line := range strings.Split(string(event), "\n") {
		f = foldSSELine(f, line)
		if f.stop {
			return f.class
		}
	}
	return f.resolved()
}

// foldSSELine updates the class with one SSE line. A later line can still
// change it: content wins over finish. The line itself is not retained.
func foldSSELine(f sseFold, line string) sseFold {
	if f.stop {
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
		f.class.kind = sseTerminal
		f.class.done = true
		f.stop = true
		return f
	}
	var chunk struct {
		Error   json.RawMessage `json:"error"`
		Usage   json.RawMessage `json:"usage"`
		Choices []struct {
			FinishReason json.RawMessage `json:"finish_reason"`
			Delta        sseDelta        `json:"delta"`
			Message      sseDelta        `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		f.class.kind = sseContent
		return f
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		f.class.kind = sseTerminal
		f.class.failed = true
		f.stop = true
		return f
	}
	if jsonPresent(chunk.Usage) {
		f.sawFinish = true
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

// ChatFrameChunkCountEvidence opens one chunk against a signed per-chunk
// count claim. Sibling chunks stay as 32-byte hashes. A checker rebuilds
// content_hash, confirms sum(claimed counts) matches the signed window, and
// shows the opened chunk's recount disagrees with claimedCounts[openIndex].
type ChatFrameChunkCountEvidence struct {
	PrevContentHash  []byte
	ChunkHashes      [][]byte
	OpenIndex        int
	OpenChunk        []byte
	OpenTimestampMs  int64
	ClaimedCounts    []uint64
	WindowTokenCount uint64 // sum of ClaimedCounts; the signature window
}

// ContentHash rebuilds the signed content hash by hashing the opened chunk
// in place of ChunkHashes[OpenIndex].
func (e ChatFrameChunkCountEvidence) ContentHash() ([]byte, error) {
	if e.OpenIndex < 0 || e.OpenIndex >= len(e.ChunkHashes) {
		return nil, fmt.Errorf("open index %d out of range for %d chunk hashes", e.OpenIndex, len(e.ChunkHashes))
	}
	if len(e.ClaimedCounts) != len(e.ChunkHashes) {
		return nil, fmt.Errorf("%d claimed counts for %d chunk hashes", len(e.ClaimedCounts), len(e.ChunkHashes))
	}
	if sumUint64(e.ClaimedCounts) != e.WindowTokenCount {
		return nil, fmt.Errorf("claimed counts sum to %d, not window %d", sumUint64(e.ClaimedCounts), e.WindowTokenCount)
	}
	hashes := make([][]byte, len(e.ChunkHashes))
	copy(hashes, e.ChunkHashes)
	hashes[e.OpenIndex] = types.ChatFrameChunkHash(e.OpenChunk, e.OpenTimestampMs)
	return types.ChatFrameCombine(e.PrevContentHash, hashes), nil
}

// CountMismatch reports whether the opened chunk's content-token recount
// disagrees with the claimed count for that chunk.
func (e ChatFrameChunkCountEvidence) CountMismatch() bool {
	if e.OpenIndex < 0 || e.OpenIndex >= len(e.ClaimedCounts) {
		return false
	}
	return uint64(ContentTokens(e.OpenChunk)) != e.ClaimedCounts[e.OpenIndex]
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
