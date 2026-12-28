package transport

import (
	"context"
	"crypto/sha256"
	"fmt"

	"devshard/host"
	"devshard/signing"
	"devshard/types"
)

// Close reports a signature whose bytes never arrived and whether the signer may sign.
func (v *ChatFrameVerifier) Close() {
	v.CloseWithContext(context.Background())
}

// CloseWithContext is Close with a caller context for the multi-candidate hook.
func (v *ChatFrameVerifier) CloseWithContext(ctx context.Context) {
	v.close(ctx, false)
}

// CloseAborted closes after an early abort and ignores signatures still in the unread buffer.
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
		v.notedBytes = v.streamBytes
		v.checkReached()
		if len(v.pending) > 0 {
			if v.pending[0].streamBytes > v.streamBytes {
				v.fail("the stream ended at %d bytes, before the %d a signature covers", v.streamBytes, v.pending[0].streamBytes)
			} else {
				v.fail("frame %d: the stream ended with %d events, before the %d a signature covers", v.pending[0].frameIndex, len(v.group), len(v.pending[0].eventCounts))
			}
		} else if v.check.Invalid == "" && v.verified > 0 && (len(v.group) > 0 || v.eventWindowOverflowed) {
			v.coverageIncomplete = true
			if v.eventWindowOverflowed {
				v.fail("unsigned events after last signature (event window overflowed)")
			} else {
				v.fail("unsigned events after last signature (%d finished events remain)", len(v.group))
			}
		}
	} else {
		if len(v.pending) > 0 && v.pending[0].streamBytes <= v.notedBytes && v.pending[0].streamBytes <= v.streamBytes {
			v.fail("frame %d: the stream ended with %d events, before the %d a signature covers", v.pending[0].frameIndex, len(v.group), len(v.pending[0].eventCounts))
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
	addresses := make([]string, 0, len(v.candidates))
	for _, key := range v.candidates {
		if address, err := signing.AddressFromPubKey(key); err == nil {
			addresses = append(addresses, address)
		}
	}
	if len(addresses) > 0 {
		if v.authorizedAny != nil {
			if v.authorizedAny(ctx, addresses) {
				v.check.Signed = v.verified
				return
			}
		} else if v.authorized != nil {
			for _, address := range addresses {
				if v.authorized(address) {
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
			v.fail("frame %d: more than %d events before signature", v.pending[0].frameIndex, maxEventsPerSignature)
			return
		}
		p := v.pending[0]
		if p.streamBytes > v.streamBytes {
			return
		}
		if len(v.group) < len(p.eventCounts) {
			return
		}
		v.pending[0] = pendingFrameSignature{}
		v.pending = v.pending[1:]
		if len(v.pending) == 0 {
			v.pending = nil
		}
		v.verify(p)
	}
}

func (v *ChatFrameVerifier) verify(p pendingFrameSignature) {
	if !v.checkSigBudget(p.frameIndex, v.verified+1, p.streamBytes) {
		return
	}
	if len(p.eventCounts) == 0 {
		v.fail("frame %d: it covers no event", p.frameIndex)
		return
	}
	if p.tokenCount < v.signedTokens {
		v.fail("frame %d: its token count %d is behind signed %d", p.frameIndex, p.tokenCount, v.signedTokens)
		return
	}
	window := p.tokenCount - v.signedTokens
	n := len(p.eventCounts)
	if n > len(v.eventEnds) {
		v.fail("frame %d: the stream ended with %d events, before the %d a signature covers", p.frameIndex, len(v.eventEnds), n)
		return
	}
	end := v.eventEnds[n-1]
	if p.streamBytes < end {
		v.fail("frame %d: signature covers %d bytes, before the %d-event prefix ending at %d", p.frameIndex, p.streamBytes, n, end)
		return
	}
	// eventEnds is classified-event bytes (no inter-event stray blanks). A
	// cursor may sit in that gap; it must not reach the end of the next
	// finished event (inflated stream_bytes swallowing a later window).
	if n < len(v.eventEnds) && p.streamBytes >= v.eventEnds[n] {
		v.fail("frame %d: signature covers %d bytes, past event %d ending at %d", p.frameIndex, p.streamBytes, n+1, v.eventEnds[n])
		return
	}
	events := v.group[:n]
	sum, ok := sumUint64Checked(p.eventCounts)
	if !ok {
		v.fail("frame %d: event counts overflow uint64", p.frameIndex)
		return
	}
	if sum != window {
		v.fail("frame %d: event counts sum to %d, not window %d", p.frameIndex, sum, window)
		return
	}
	contentHash := types.ChatFrameCombine(v.prev, events)
	if contentHash == nil {
		v.fail("frame %d: content hash inputs are not %d-byte digests", p.frameIndex, sha256.Size)
		return
	}
	preimage, err := chatFramePreimage(v.escrowID, v.inferenceID, contentHash, p.tokenCount, p.eventCounts)
	if err != nil {
		v.fail("%v", err)
		return
	}
	// RecoverCompactPubKeys filters through VerifySignature, so the first
	// signature already rejects high-S just like VerifyCompact.
	first := v.candidates == nil
	var kept [][]byte
	if first {
		kept = signing.RecoverCompactPubKeys(preimage, p.signature)
	} else {
		for _, key := range v.candidates {
			if signing.VerifyCompact(key, preimage, p.signature) {
				kept = append(kept, key)
			}
		}
	}
	if len(kept) == 0 {
		if first {
			v.fail("frame %d: no key recovers from it", p.frameIndex)
		} else {
			v.fail("frame %d: it does not match the stream", p.frameIndex)
		}
		return
	}
	v.candidates = kept
	v.verified++
	v.prev = append([]byte(nil), contentHash...)
	v.noteVerifiedCount(p.tokenCount, p.eventCounts, v.eventCounts[:n])
	v.discardConsumedEvents(n)
	v.signedTokens = p.tokenCount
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

// Check returns the result, with Signed counted once Close has identified the signer.
func (v *ChatFrameVerifier) Check() host.ChatFrameCheck {
	return v.check
}
