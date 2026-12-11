package engine

import "time"

const (
	// outputTokensPerMinuteFloor is the slowest content rate that still counts as a live stream.
	outputTokensPerMinuteFloor = 10
	// outputRateWindow is the sliding minute the rate is read from.
	outputRateWindow = time.Minute
)

// outputSlot is the content tokens forwarded during one wall second, on the host clock.
type outputSlot struct {
	second int64
	count  int
}

// outputWindow keeps content-token times for the last minute and freezes a sample on each minute boundary.
// The first partial minute is not a sample. A sample stays until the next boundary.
type outputWindow struct {
	origin  time.Time
	slots   [60]outputSlot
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

// hostClock pauses while the client holds a write, so that hold is not the host's rate.
func (s *attemptState) hostClock(at time.Time) time.Time {
	return at.Add(-s.clientHold)
}

func (w *outputWindow) add(at time.Time, n int) {
	if w.origin.IsZero() {
		w.origin = at
	}
	sec := at.Unix()
	index := int(sec % 60)
	if w.slots[index].second != sec {
		w.slots[index] = outputSlot{second: sec, count: n}
		return
	}
	w.slots[index].count += n
}

// finalize freezes the token count in the minute ending at the latest closed boundary.
func (w *outputWindow) finalize(at time.Time) {
	if w.origin.IsZero() || at.Sub(w.origin) < outputRateWindow {
		return
	}
	minutes := at.Sub(w.origin) / outputRateWindow
	boundary := w.origin.Add(minutes * outputRateWindow)
	if w.sampled && !boundary.After(w.closed) {
		return
	}
	w.sample = w.tokensInMinuteEnding(boundary)
	w.sampled = true
	w.closed = boundary
}

// tokensInMinuteEnding counts tokens in the 60 seconds ending at boundary, including the token at the start of that minute.
// A token in the boundary's own second reuses the ring slot of the token 60 seconds earlier, so that older second is dropped.
func (w *outputWindow) tokensInMinuteEnding(boundary time.Time) int {
	end := boundary.Unix()
	cutoff := end - int64(outputRateWindow/time.Second)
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
