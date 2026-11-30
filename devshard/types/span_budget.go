package types

import (
	"fmt"
	"math"
	"math/bits"
)

const (
	// ChatGzipCoalesceMax is the largest plaintext chunk the sink signs.
	// An honest signature covers at most SignEvery of these chunks.
	ChatGzipCoalesceMax = 16 << 10
	// MaxSignedErrorProofBytes is the largest terminal-error event that may
	// sit in a diff. A larger signed error keeps the MsgErrorMiss vote.
	MaxSignedErrorProofBytes = ChatGzipCoalesceMax
	// SpanEvidenceSlack covers the finish, usage, and [DONE] tail on the last chunk.
	SpanEvidenceSlack = 64 << 10
	// MaxSpanEvidenceAbsolute is the admission ceiling. A schedule whose
	// derived budget exceeds it is rejected. Capture, queue, apply, and the
	// fault compare against SpanEvidenceBudget.
	MaxSpanEvidenceAbsolute = 2 << 20
	// MaxRequestEvidenceBytes is the largest request or response body a
	// challenge admits. An empty-response payload over this cap cannot cancel.
	MaxRequestEvidenceBytes = 1 << 20
)

// spanEvidenceBudget is signEvery * ChatGzipCoalesceMax + slack.
// Join is not part of the product: the sink cuts every chunk at
// ChatGzipCoalesceMax. A zero signEvery uses the compiled default. ok is
// false when the product does not fit in uint64.
func spanEvidenceBudget(join, signEvery uint32) (uint64, bool) {
	_ = join
	if signEvery == 0 {
		signEvery = DefaultChatFrameSignEvery
	}
	hi, lo := bits.Mul64(uint64(signEvery), uint64(ChatGzipCoalesceMax))
	if hi != 0 {
		return 0, false
	}
	if lo > ^uint64(0)-uint64(SpanEvidenceSlack) {
		return 0, false
	}
	return lo + uint64(SpanEvidenceSlack), true
}

// SpanEvidenceBudget is the retention and wire cap for one schedule.
// A product that overflows returns one past MaxSpanEvidenceAbsolute so a
// caller that compares with that ceiling still rejects the schedule.
func SpanEvidenceBudget(join, signEvery uint32) int {
	budget, ok := spanEvidenceBudget(join, signEvery)
	if !ok || budget > uint64(math.MaxInt) {
		return MaxSpanEvidenceAbsolute + 1
	}
	return int(budget)
}

// AdmitChatFrameSchedule rejects a schedule that cannot retain its span.
func AdmitChatFrameSchedule(join, signEvery uint32) error {
	budget, ok := spanEvidenceBudget(join, signEvery)
	if !ok || budget > uint64(MaxSpanEvidenceAbsolute) {
		return fmt.Errorf("chat frame schedule join=%d sign_every=%d exceeds evidence budget", join, signEvery)
	}
	return nil
}

// SetChatFrameSchedule stores the schedule when it fits the evidence budget.
// A rejected update leaves cfg unchanged.
func SetChatFrameSchedule(cfg *SessionConfig, join, signEvery uint32) error {
	if cfg == nil {
		return fmt.Errorf("nil session config")
	}
	if err := AdmitChatFrameSchedule(join, signEvery); err != nil {
		return err
	}
	cfg.ChatFrameJoin = join
	cfg.ChatFrameSignEvery = signEvery
	return nil
}
