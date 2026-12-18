package transport

import (
	"context"
	"crypto/sha256"
	"fmt"
	"hash"
	"math/bits"
	"time"

	json "github.com/goccy/go-json"

	"devshard/gatewayprotocol/sseclass"
	"devshard/gatewayprotocol/sseframe"
	"devshard/host"
	"devshard/logging"
	"devshard/signing"
	"devshard/types"
)

const (
	// DefaultChatFrameJoin is how many content tokens share one gzip chunk
	// after the first chunk, when the gateway asks for nothing else.
	// Must match types.DefaultChatFrameJoin.
	DefaultChatFrameJoin = 5
	// DefaultChatFrameSignEvery is how many content tokens share one signature.
	// Must match types.DefaultChatFrameSignEvery.
	DefaultChatFrameSignEvery = 61
	// MaxChatFrameJoin bounds Join. Must match types.MaxChatFrameJoin.
	MaxChatFrameJoin = 64
	// MinChatFrameSignEvery is the fewest content tokens per signature.
	// Must match types.MinChatFrameSignEvery. Eleven shortest events clear
	// the 512-byte cadence.
	MinChatFrameSignEvery = 11
	// MaxChatFrameSignEvery bounds SignEvery. Must match types.MaxChatFrameSignEvery.
	MaxChatFrameSignEvery = 4096
)

func init() {
	if DefaultChatFrameJoin != int(types.DefaultChatFrameJoin) ||
		DefaultChatFrameSignEvery != int(types.DefaultChatFrameSignEvery) ||
		MaxChatFrameJoin != int(types.MaxChatFrameJoin) ||
		MinChatFrameSignEvery != int(types.MinChatFrameSignEvery) ||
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
	n := s.SignEvery
	if n < MinChatFrameSignEvery {
		n = MinChatFrameSignEvery
	}
	return int(min(n, MaxChatFrameSignEvery))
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

func sumUint64Checked(vals []uint64) (uint64, bool) {
	var n uint64
	for _, v := range vals {
		var carry uint64
		n, carry = bits.Add64(n, v, 0)
		if carry != 0 {
			return 0, false
		}
	}
	return n, true
}

func copyUint64(vals []uint64) []uint64 {
	if len(vals) == 0 {
		return nil
	}
	return append([]uint64(nil), vals...)
}

// ChatFrameEvidence is the cleartext a check needs for one signed Chat frame:
// the two ids, the event-hash chain of the prefix, the content-token count in
// that prefix, the per-event 0/1 counts since the previous signature, and the
// compact signature. The gzip chunk is not one of the values, so the check
// does not inflate it.
type ChatFrameEvidence struct {
	EscrowID         string
	InferenceID      uint64
	ContentHash      []byte
	TokenCount       uint64
	EventTokenCounts []uint64
	Sig              []byte
}

// NewChatFrameEvidence copies the hash, per-event counts, and the signature.
func NewChatFrameEvidence(escrowID string, inferenceID uint64, contentHash []byte, tokenCount uint64, eventTokenCounts []uint64, sig []byte) ChatFrameEvidence {
	return ChatFrameEvidence{
		EscrowID:         escrowID,
		InferenceID:      inferenceID,
		ContentHash:      append([]byte(nil), contentHash...),
		TokenCount:       tokenCount,
		EventTokenCounts: copyUint64(eventTokenCounts),
		Sig:              append([]byte(nil), sig...),
	}
}

// Preimage returns the bytes the executor signs for these values.
func (e ChatFrameEvidence) Preimage() ([]byte, error) {
	return chatFramePreimage(e.EscrowID, e.InferenceID, e.ContentHash, e.TokenCount, e.EventTokenCounts)
}

// Validate reports whether the signed cleartext is a structurally legal
// attestation (32-byte content hash, non-empty bounded 0/1 event counts whose
// sum does not exceed TokenCount). It does not check the signature — use
// Verify for authenticity. Verify && !Validate is a malformed signed claim:
// usable as a strike against the executor (see residual plan), not as a
// CountMismatch open.
func (e ChatFrameEvidence) Validate() error {
	if len(e.ContentHash) != sha256.Size {
		return fmt.Errorf("content hash is %d bytes, want %d", len(e.ContentHash), sha256.Size)
	}
	n := len(e.EventTokenCounts)
	if n == 0 {
		return fmt.Errorf("event token counts are empty")
	}
	if n > maxEventsPerSig {
		return fmt.Errorf("%d event token counts exceed limit %d", n, maxEventsPerSig)
	}
	for i, c := range e.EventTokenCounts {
		if c > 1 {
			return fmt.Errorf("event token count[%d] = %d, want 0 or 1", i, c)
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

// Verify reports whether pubkey signed Preimage. Authenticity only; call
// Validate for structural soundness of the cleartext.
func (e ChatFrameEvidence) Verify(pubkey []byte) bool {
	preimage, err := e.Preimage()
	if err != nil {
		return false
	}
	return signing.VerifyCompact(pubkey, preimage, e.Sig)
}

// ChatFrameSigner signs finished SSE events of one Chat stream. Gzip frames
// are transport only. Each finished event is hashed on its own; a signature
// covers the chain of those hashes back to the previous signature. Per-event
// 0/1 content-token counts for the same window are signed beside token_count.
type ChatFrameSigner struct {
	signer         signing.Signer
	escrowID       string
	inferenceID    uint64
	event          hash.Hash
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
		event:       sha256.New(),
		prev:        types.ChatFrameSeed(escrowID, inferenceID, promptHash),
	}
}

// add advances the uncompressed byte cursor and absorbs bytes into the open
// event digest. Spilled mid-event frames call this without endEvent; the
// event is finalized once when it finishes.
func (s *ChatFrameSigner) add(p []byte) {
	if len(p) == 0 {
		return
	}
	s.event.Write(p)
	s.eventOpen += uint64(len(p))
	s.streamBytes += uint64(len(p))
}

// endEvent finalizes the open event digest (including any spilled prefix)
// and records its 0/1 content count.
func (s *ChatFrameSigner) endEvent(contentTokens uint64) {
	if s == nil || s.eventOpen == 0 {
		return
	}
	sum := s.event.Sum(make([]byte, 0, sha256.Size))
	s.group = append(s.group, sum)
	s.groupCounts = append(s.groupCounts, contentTokens)
	s.event.Reset()
	s.eventOpen = 0
}

// hasUnsignedEvents reports finished events the last signature does not cover.
func (s *ChatFrameSigner) hasUnsignedEvents() bool {
	return len(s.group) > 0
}

// sign returns the compact signature over finished events since the previous
// signature, the uncompressed byte cursor, and the per-event 0/1 counts.
// tokenCount is the cumulative content tokens in that prefix.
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
// Attestation is per finished SSE event (NoteEvent). Write only advances the
// uncompressed cursor so a signature's stream_bytes can be matched. Failures
// do not stop the stream; Check reports the first.
type ChatFrameVerifier struct {
	escrowID            string
	inferenceID         uint64
	authorized          func(address string) bool
	authorizedAny       func(ctx context.Context, addrs []string) bool
	group               [][]byte
	eventCounts         []uint64
	eventEnds           []uint64
	coverageIncomplete  bool
	prev                []byte
	streamBytes         uint64
	candidates          [][]byte
	verified            uint64
	pending             []pendingFrameSig
	lastAt              uint64
	check               host.ChatFrameCheck
	closed              bool
	settledActualTokens uint64
	sawFinishReason     bool
	sawError            bool
	// notedBytes is how much of the stream NoteEvent has classified. CloseAborted
	// uses it to ignore signatures whose cursors still sit in the unread buffer.
	notedBytes            uint64
	signedTokens          uint64
	eventWindowOverflowed bool
}

func chatFrameNow() int64 { return time.Now().UnixMilli() }

type pendingFrameSig struct {
	frame, at, tokens uint64
	eventCounts       []uint64
	sig               []byte
}

const (
	// maxPendingFrameSigs bounds signatures the reader has not reached yet. A
	// frame's bytes inflate as the next frames are read, so only a few wait.
	maxPendingFrameSigs = 64
	// maxEventsPerSig bounds the per-event counts carried by one signature and
	// the unverified event hashes retained between signatures. It accommodates
	// MaxChatFrameSignEvery (4096) content tokens plus ample non-content role,
	// comment, protocol, and finish events in a single window.
	maxEventsPerSig = MaxChatFrameSignEvery * 4
	// chatFrameSigInitialSlack allows a small initial burst of signatures
	// (receipt, first event, error, tail) before the byte-rate cadence cap
	// applies.
	chatFrameSigInitialSlack = 4
	// chatFrameSigMinBytesPerSig bounds steady-state signature cadence to at
	// most one signature per 512 uncompressed bytes beyond the initial slack.
	chatFrameSigMinBytesPerSig = 512
	// maxVerifiedChatFrameSigs bounds total verified signatures per stream.
	maxVerifiedChatFrameSigs = 4096
	// maxChatFrameStreamLookahead is how far a signature cursor may sit ahead
	// of bytes already written. The frame is recorded before its gzip member
	// is decompressed, and one member can hold a finished event up to the
	// scan cap.
	maxChatFrameStreamLookahead = maxChatFrameNewlineFreeScan
)

func (v *ChatFrameVerifier) pendingEventCounts() int {
	n := 0
	for i := range v.pending {
		n += len(v.pending[i].eventCounts)
	}
	return n
}

func (v *ChatFrameVerifier) checkSigBudget(frame, next, streamBytes uint64) bool {
	if next > maxVerifiedChatFrameSigs {
		v.fail("frame %d: more than %d signatures on stream", frame, maxVerifiedChatFrameSigs)
		return false
	}
	if next > chatFrameSigInitialSlack+streamBytes/chatFrameSigMinBytesPerSig {
		v.fail("frame %d: signature cadence exceeds budget (%d sigs for %d bytes)", frame, next, streamBytes)
		return false
	}
	return true
}

// NewChatFrameVerifier starts the event-hash chain the executor keeps.
// authorized reports whether a recovered address may sign for the executor's
// slot; it is called at most once, from Close.
func NewChatFrameVerifier(escrowID string, inferenceID uint64, promptHash []byte, authorized func(string) bool) *ChatFrameVerifier {
	return &ChatFrameVerifier{
		escrowID:    escrowID,
		inferenceID: inferenceID,
		authorized:  authorized,
		prev:        types.ChatFrameSeed(escrowID, inferenceID, promptHash),
	}
}

// SetAuthorizedAny installs a multi-candidate authorization hook. When set,
// CloseWithContext invokes it once with all recovered candidate addresses
// instead of checking candidates one by one via authorized.
func (v *ChatFrameVerifier) SetAuthorizedAny(fn func(ctx context.Context, addrs []string) bool) {
	if v == nil {
		return
	}
	v.authorizedAny = fn
}

// Frame records one received frame. tokenCount is the content-token count
// the signature claims for the prefix streamBytes names. eventTokenCounts
// is the per-event 0/1 claim for the same window; an empty signature carries
// neither. timestampUnixMs is transport metadata and is not attested.
func (v *ChatFrameVerifier) Frame(sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, eventTokenCounts []uint64) {
	v.check.Frames++
	if len(sig) != 0 && v.check.Invalid == "" {
		if len(sig) != signing.CompactSignatureSize {
			v.fail("frame %d: its signature is %d bytes, not %d", v.check.Frames, len(sig), signing.CompactSignatureSize)
			return
		}
		if streamBytes <= v.lastAt || streamBytes < v.streamBytes {
			v.fail("frame %d: its signature covers %d bytes, behind the stream", v.check.Frames, streamBytes)
			return
		}
		if len(eventTokenCounts) == 0 {
			v.fail("frame %d: it covers no event", v.check.Frames)
			return
		}
		if len(eventTokenCounts) > maxEventsPerSig {
			v.fail("frame %d: its %d event counts exceed limit %d", v.check.Frames, len(eventTokenCounts), maxEventsPerSig)
			return
		}
		if v.eventWindowOverflowed {
			v.fail("frame %d: more than %d events before signature", v.check.Frames, maxEventsPerSig)
			return
		}
		if streamBytes > uint64(DefaultMaxSSEStreamBytes) {
			v.fail("frame %d: its signature covers %d bytes, past the stream limit", v.check.Frames, streamBytes)
			return
		}
		if streamBytes > v.streamBytes+maxChatFrameStreamLookahead {
			v.fail("frame %d: its signature covers %d bytes, ahead of the %d read", v.check.Frames, streamBytes, v.streamBytes)
			return
		}
		if v.pendingEventCounts()+len(eventTokenCounts) > maxEventsPerSig {
			v.fail("frame %d: pending event counts exceed limit %d", v.check.Frames, maxEventsPerSig)
			return
		}
		if !v.checkSigBudget(v.check.Frames, v.verified+uint64(len(v.pending))+1, streamBytes) {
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
			eventCounts: copyUint64(eventTokenCounts),
			sig:         append([]byte(nil), sig...),
		})
		v.checkReached()
	}
}

// Write advances the uncompressed byte cursor. Event hashes come from
// NoteEvent. A pending signature verifies once the cursor has reached
// stream_bytes and enough finished events cover the claimed window.
func (v *ChatFrameVerifier) Write(p []byte) {
	if v == nil || len(p) == 0 || v.check.Invalid != "" {
		return
	}
	v.streamBytes += uint64(len(p))
	v.checkReached()
}

// maxChatFrameEventScan is the unfinished-event size where the executor stops
// retaining a line's body. A complete line is classified, the class is kept
// until the blank line, and the body is dropped. Later events are still
// counted. The gateway classifies the finished event NoteEvent already holds,
// so a line of this size is counted here too.
const maxChatFrameEventScan = 1 << 20

// NoteEvent classifies one finished SSE event with the same predicate the
// executor used, hashes it into the attestation chain, and records its 0/1
// content count. A line longer than the executor's scan cap is still
// classified: the reader already has the finished event.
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
	var count uint64
	if sc.kind == sseContent {
		count = 1
	}
	// [DONE] with no finish_reason is a bad close. An error object is its
	// own close, so that stream is not this fault.
	if sc.done && !v.sawFinishReason && !v.sawError {
		v.check.DoneWithoutFinish = true
	}
	if v.check.Invalid != "" {
		return
	}
	if !v.eventWindowOverflowed {
		if len(v.group) >= maxEventsPerSig {
			v.eventWindowOverflowed = true
			v.group = nil
			v.eventCounts = nil
			v.eventEnds = nil
			if len(v.pending) > 0 {
				v.fail("more than %d events before pending signature", maxEventsPerSig)
				return
			}
		} else {
			v.group = append(v.group, types.ChatFrameEventHash(ev))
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
	rem := copy(v.group, v.group[n:])
	clear(v.group[rem:])
	v.group = v.group[:rem]
	remCounts := copy(v.eventCounts, v.eventCounts[n:])
	v.eventCounts = v.eventCounts[:remCounts]
	remEnds := copy(v.eventEnds, v.eventEnds[n:])
	v.eventEnds = v.eventEnds[:remEnds]
}

// Close reports a signature whose bytes never arrived, and whether the key
// that signed the stream may sign for the executor.
func (v *ChatFrameVerifier) Close() {
	v.CloseWithContext(context.Background())
}

// CloseWithContext is Close with a caller context passed to the multi-candidate
// authorization hook when one is installed.
func (v *ChatFrameVerifier) CloseWithContext(ctx context.Context) {
	v.close(ctx, false)
}

// CloseAborted closes the verifier after an early stream abort before the SSE
// reader drained its buffer to EOF. Signatures whose cursors lie beyond
// notedBytes (unread in the reader buffer) are not failed as missing bytes,
// while any signatures that already verified are still authorized against the
// executor.
func (v *ChatFrameVerifier) CloseAborted(ctx context.Context) {
	v.close(ctx, true)
}

func (v *ChatFrameVerifier) close(ctx context.Context, aborted bool) {
	if v == nil || v.closed {
		return
	}
	v.closed = true
	if ctx == nil {
		ctx = context.Background()
	}
	if !aborted {
		// A trailing partial event is not a content token. The events NoteEvent
		// already classified are the whole count.
		v.notedBytes = v.streamBytes
		v.checkReached()
		if len(v.pending) > 0 {
			if v.pending[0].at > v.streamBytes {
				v.fail("the stream ended at %d bytes, before the %d a signature covers", v.streamBytes, v.pending[0].at)
			} else {
				v.fail("frame %d: the stream ended with %d events, before the %d a signature covers", v.pending[0].frame, len(v.group), len(v.pending[0].eventCounts))
			}
		} else if v.check.Invalid == "" && v.verified > 0 && (len(v.group) > 0 || v.eventWindowOverflowed) {
			// a signature was accepted, then finished events arrived with
			// no later signature (typical: sign event 1, leave the answer unsigned).
			// Local classify only — serve the client; do not treat as a slash.
			v.coverageIncomplete = true
			if v.eventWindowOverflowed {
				v.fail("unsigned events after last signature (event window overflowed)")
			} else {
				v.fail("unsigned events after last signature (%d finished events remain)", len(v.group))
			}
		}
	} else {
		if len(v.pending) > 0 && v.pending[0].at <= v.notedBytes && v.pending[0].at <= v.streamBytes {
			v.fail("frame %d: the stream ended with %d events, before the %d a signature covers", v.pending[0].frame, len(v.group), len(v.pending[0].eventCounts))
		} else {
			v.pending = nil
			v.group = nil
			v.eventCounts = nil
			v.eventEnds = nil
		}
	}
	// Two candidates are left only after a single signature, or when the
	// second did not verify under either; the latter already failed, and
	// its candidates are keys no one signed with. Incomplete coverage
	// still authorizes so Signed reflects the frames that did verify.
	if len(v.candidates) == 0 || (len(v.candidates) > 1 && v.check.Invalid != "" && !v.coverageIncomplete) {
		return
	}
	addrs := make([]string, 0, len(v.candidates))
	for _, key := range v.candidates {
		if addr, err := signing.AddressFromPubKey(key); err == nil {
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) > 0 {
		if v.authorizedAny != nil {
			if v.authorizedAny(ctx, addrs) {
				v.check.Signed = v.verified
				return
			}
		} else if v.authorized != nil {
			for _, addr := range addrs {
				if v.authorized(addr) {
					v.check.Signed = v.verified
					return
				}
			}
		}
	}
	v.fail("the signer is not the executor")
}

func (v *ChatFrameVerifier) checkReached() {
	for len(v.pending) > 0 && v.check.Invalid == "" {
		if v.eventWindowOverflowed {
			v.fail("frame %d: more than %d events before signature", v.pending[0].frame, maxEventsPerSig)
			return
		}
		p := v.pending[0]
		if p.at > v.streamBytes {
			return
		}
		if len(v.group) < len(p.eventCounts) {
			return
		}
		v.pending[0] = pendingFrameSig{}
		v.pending = v.pending[1:]
		if len(v.pending) == 0 {
			v.pending = nil
		}
		v.verify(p)
	}
}

func (v *ChatFrameVerifier) verify(p pendingFrameSig) {
	if !v.checkSigBudget(p.frame, v.verified+1, p.at) {
		return
	}
	if len(p.eventCounts) == 0 {
		v.fail("frame %d: it covers no event", p.frame)
		return
	}
	if p.tokens < v.signedTokens {
		v.fail("frame %d: its token count %d is behind signed %d", p.frame, p.tokens, v.signedTokens)
		return
	}
	window := p.tokens - v.signedTokens
	n := len(p.eventCounts)
	if n > len(v.eventEnds) {
		v.fail("frame %d: the stream ended with %d events, before the %d a signature covers", p.frame, len(v.eventEnds), n)
		return
	}
	end := v.eventEnds[n-1]
	if p.at < end {
		v.fail("frame %d: signature covers %d bytes, before the %d-event prefix ending at %d", p.frame, p.at, n, end)
		return
	}
	// eventEnds is classified-event bytes (no inter-event stray blanks). A
	// cursor may sit in that gap; it must not reach the end of the next
	// finished event (inflated stream_bytes swallowing a later window).
	if n < len(v.eventEnds) && p.at >= v.eventEnds[n] {
		v.fail("frame %d: signature covers %d bytes, past event %d ending at %d", p.frame, p.at, n+1, v.eventEnds[n])
		return
	}
	events := v.group[:n]
	sum, ok := sumUint64Checked(p.eventCounts)
	if !ok {
		v.fail("frame %d: event counts overflow uint64", p.frame)
		return
	}
	if sum != window {
		v.fail("frame %d: event counts sum to %d, not window %d", p.frame, sum, window)
		return
	}
	contentHash := types.ChatFrameCombine(v.prev, events)
	preimage, err := chatFramePreimage(v.escrowID, v.inferenceID, contentHash, p.tokens, p.eventCounts)
	if err != nil {
		v.fail("%v", err)
		return
	}
	// RecoverCompactPubKeys filters through VerifySignature, so the first
	// signature already rejects high-S just like VerifyCompact.
	first := v.candidates == nil
	var kept [][]byte
	if first {
		kept = signing.RecoverCompactPubKeys(preimage, p.sig)
	} else {
		for _, key := range v.candidates {
			if signing.VerifyCompact(key, preimage, p.sig) {
				kept = append(kept, key)
			}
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
	v.noteVerifiedCount(p.tokens, p.eventCounts, v.eventCounts[:n])
	v.discardConsumedEvents(n)
	v.signedTokens = p.tokens
}

func (v *ChatFrameVerifier) fail(format string, args ...any) {
	if v.check.Invalid == "" {
		v.check.Invalid = fmt.Sprintf(format, args...)
	}
	v.pending = nil
	v.group = nil
	v.eventCounts = nil
	v.eventEnds = nil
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
	// It is held until [DONE] and written into that same tail.
	sseFinish = sseclass.Finish
)

// sseClass is one finished SSE event (alias of sseclass.Class field layout).
type sseClass struct {
	kind   sseKind
	finish bool
	done   bool
	failed bool
}

func toSSEClass(c sseclass.Class) sseClass {
	return sseClass{kind: c.Kind, finish: c.Finish, done: c.Done, failed: c.Failed}
}

// sseFold is the class of an event built one complete line at a time, plus
// transport-only mid-event carry state for ChatFrameSink.
type sseFold struct {
	class          sseClass
	sawFinish      bool
	active         bool
	carryNewline   bool
	carryCRLF      bool
	oversizeLine   bool
	oversizeLastCR bool
	stop           bool
}

func (f sseFold) lineFold() sseclass.LineFold {
	return sseclass.LineFold{
		Class:     sseclass.Class{Kind: f.class.kind, Finish: f.class.finish, Done: f.class.done, Failed: f.class.failed},
		SawFinish: f.sawFinish,
		Stop:      f.stop,
	}
}

func (f sseFold) withLineFold(lf sseclass.LineFold) sseFold {
	f.class = toSSEClass(lf.Class)
	f.sawFinish = lf.SawFinish
	f.stop = lf.Stop
	return f
}

func (f sseFold) resolved() sseClass {
	return toSSEClass(f.lineFold().Resolved())
}

// classifySSE reads one finished SSE event via the shared sseclass grammar.
func classifySSE(event []byte) sseKind {
	return sseclass.Classify(event).Kind
}

func scanSSE(event []byte) sseClass {
	return toSSEClass(sseclass.Classify(event))
}

func foldSSEBytes(f sseFold, data []byte) sseFold {
	return f.withLineFold(sseclass.FoldBytes(f.lineFold(), data))
}

func foldSSELine(f sseFold, line string) sseFold {
	return foldSSELineBytes(f, []byte(line))
}

func foldSSELineBytes(f sseFold, line []byte) sseFold {
	return f.withLineFold(sseclass.FoldLine(f.lineFold(), line))
}

func jsonArrayHasElements(raw json.RawMessage) bool {
	return sseclass.JSONArrayHasElements(raw)
}

func sseEventContentToken(event []byte) bool {
	return sseclass.ContentToken(event)
}

// indexSSEEventEnd returns the end index (exclusive) of the first finished
// SSE event in p. Shared with filters and live parse via gatewayprotocol/sseframe
// so attestation, schedule, and recount never diverge on blank-line shape.
func indexSSEEventEnd(p []byte) int {
	return sseframe.IndexEventEnd(p)
}

// ContentTokens counts finished SSE events in p that the signature schedule
// counts as content tokens. A trailing partial event is not a token.
func ContentTokens(p []byte) int {
	n := 0
	for len(p) > 0 {
		i := indexSSEEventEnd(p)
		if i < 0 {
			return n
		}
		if sseEventContentToken(p[:i]) {
			n++
		}
		p = p[i:]
	}
	return n
}

// ChatFrameEventCountEvidence opens one finished SSE event against a signed
// per-event count claim. Sibling events stay as 32-byte hashes. A checker
// rebuilds content_hash, confirms sum(claimed counts) matches the signed
// window, and shows the opened event's recount disagrees with claimedCounts[i].
type ChatFrameEventCountEvidence struct {
	PrevContentHash  []byte
	EventHashes      [][]byte
	OpenIndex        int
	OpenEvent        []byte
	ClaimedCounts    []uint64
	WindowTokenCount uint64 // sum of ClaimedCounts; the signature window
}

// ChatFrameChunkCountEvidence is a deprecated alias during the event-attest
// migration; prefer ChatFrameEventCountEvidence.
type ChatFrameChunkCountEvidence = ChatFrameEventCountEvidence

// Validate reports whether this open is a structurally legal single-event
// count proof. It does not classify content vs claim — that is CountMismatch
// after Validate succeeds. A Validate error means a bad challenger open or
// illegal claimed window shape, not a count strike by itself.
func (e ChatFrameEventCountEvidence) Validate() error {
	n := len(e.EventHashes)
	if n == 0 {
		return fmt.Errorf("event hashes are empty")
	}
	if n > maxEventsPerSig {
		return fmt.Errorf("%d event hashes exceed limit %d", n, maxEventsPerSig)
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
	for i, h := range e.EventHashes {
		if i == e.OpenIndex {
			continue
		}
		if len(h) != sha256.Size {
			return fmt.Errorf("event hash[%d] is %d bytes, want %d", i, len(h), sha256.Size)
		}
	}
	for i, c := range e.ClaimedCounts {
		if c > 1 {
			return fmt.Errorf("claimed count[%d] = %d, want 0 or 1", i, c)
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

// ContentHash rebuilds the signed content hash by hashing the opened event
// in place of EventHashes[OpenIndex].
func (e ChatFrameEventCountEvidence) ContentHash() ([]byte, error) {
	if err := e.Validate(); err != nil {
		warnInvalidChatFrameEvidence(err)
		return nil, err
	}
	hashes := make([][]byte, len(e.EventHashes))
	copy(hashes, e.EventHashes)
	hashes[e.OpenIndex] = types.ChatFrameEventHash(e.OpenEvent)
	return types.ChatFrameCombine(e.PrevContentHash, hashes), nil
}

// CountMismatch reports whether the opened event's content-token recount
// disagrees with the claimed count for that event. Malformed opens fail
// closed (false) after a warn log — they are not count strikes.
func (e ChatFrameEventCountEvidence) CountMismatch() bool {
	if err := e.Validate(); err != nil {
		warnInvalidChatFrameEvidence(err)
		return false
	}
	actual := uint64(0)
	if sseEventContentToken(e.OpenEvent) {
		actual = 1
	}
	return actual != e.ClaimedCounts[e.OpenIndex]
}

func warnInvalidChatFrameEvidence(err error) {
	logging.Warn("chat_frame_evidence_invalid", "subsystem", "transport", "error", err)
}

func sseEventTerminal(event []byte) bool {
	return classifySSE(event) == sseTerminal
}

// sseEventCarriesOutput reports whether a finished SSE event is something the
// client waits for: a content token, an error, or [DONE].
func sseEventCarriesOutput(event []byte) bool {
	return sseEventContentToken(event) || sseEventTerminal(event)
}
