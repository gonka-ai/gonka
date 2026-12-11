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
	s.output.add(s.hostClock(at), n)
	s.output.finalize(s.hostClock(at))
}

func (s *attemptState) hostClock(at time.Time) time.Time {
	return at.Add(-s.clientHold)
}

func (w *outputWindow) add(at time.Time, n int) {
	if w.origin.IsZero() {
		w.origin = at
	}
	sec := at.Unix()
	index := int(sec % outputRateWindowSeconds)
	if w.slots[index].second != sec {
		w.slots[index] = outputSlot{second: sec, count: n}
		return
	}
	w.slots[index].count += n
}

func (w *outputWindow) finalize(at time.Time) {
	if w.origin.IsZero() || at.Sub(w.origin) < outputRateWindow {
		return
	}
	minutes := int(at.Sub(w.origin) / outputRateWindow)
	boundary := w.origin.Add(time.Duration(minutes) * outputRateWindow)
	if w.sampled && !boundary.After(w.closed) {
		return
	}
	w.sample = w.tokensInMinuteEnding(boundary)
	w.sampled = true
	w.closed = boundary
}

func (w *outputWindow) tokensInMinuteEnding(boundary time.Time) int {
	end := boundary.Unix()
	cutoff := end - int64(outputRateWindowSeconds)
	total := 0
	for _, slot := range w.slots {
		if slot.second >= cutoff && slot.second <= end {
			total += slot.count
		}
	}
	return total
}

func (w *outputWindow) slow() bool {
	return w.sampled && w.sample < outputTokensPerMinuteFloor
}
