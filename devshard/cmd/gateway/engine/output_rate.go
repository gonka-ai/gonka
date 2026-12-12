package engine

import "time"

// Content-token throughput: one-minute window, floor of ten tokens. See README, "Content-token throughput".
const (
	outputTokensPerMinuteFloor = 10
	outputRateWindow           = time.Minute
	outputRateWindowSeconds    = 60
)

type outputSlot struct {
	second int64
	count  int
	used   bool
}

type outputWindow struct {
	origin  time.Time
	slots   [outputRateWindowSeconds]outputSlot
	sample  int
	sampled bool
	closed  time.Time
}

func (s *attemptState) noteFlushedTokens(spec AttemptSpec, n int) {
	if spec.Now == nil {
		return
	}
	s.noteOutputTokens(spec.Now(), n)
}

func (s *attemptState) noteOutputTokens(at time.Time, n int) {
	if n <= 0 {
		return
	}
	hostAt := s.hostClock(at)
	if s.output.origin.IsZero() {
		s.output.origin = hostAt
	}
	s.output.finalize(hostAt)
	s.output.add(hostAt, n)
}

func (s *attemptState) hostClock(at time.Time) time.Time {
	return at.Add(-s.clientHold)
}

func (w *outputWindow) add(at time.Time, n int) {
	if n <= 0 {
		return
	}
	if w.origin.IsZero() {
		w.origin = at
	}
	// Relative to the origin, so a wall-clock step back cannot mis-bucket a token.
	// A time before the origin (a clock step or a zero test clock) lands in second 0.
	rel := max(int64(at.Sub(w.origin)/time.Second), 0)
	index := int(rel % outputRateWindowSeconds)
	if !w.slots[index].used || w.slots[index].second != rel {
		w.slots[index] = outputSlot{second: rel, count: n, used: true}
		return
	}
	w.slots[index].count += n
}

func (w *outputWindow) finalize(at time.Time) {
	if w.origin.IsZero() {
		return
	}
	elapsed := at.Sub(w.origin)
	if elapsed < outputRateWindow {
		return
	}
	minutes := int64(elapsed / outputRateWindow)
	boundary := w.origin.Add(time.Duration(minutes) * outputRateWindow)
	if w.sampled && !boundary.After(w.closed) {
		return
	}
	endRel := minutes * outputRateWindowSeconds
	w.sample = w.tokensInMinuteEnding(endRel)
	w.sampled = true
	w.closed = boundary
}

func (w *outputWindow) tokensInMinuteEnding(endRel int64) int {
	cutoff := endRel - int64(outputRateWindowSeconds)
	total := 0
	for _, slot := range w.slots {
		if slot.used && slot.second >= cutoff && slot.second < endRel {
			total += slot.count
		}
	}
	return total
}

func (w *outputWindow) slow() bool {
	return w.sampled && w.sample < outputTokensPerMinuteFloor
}
