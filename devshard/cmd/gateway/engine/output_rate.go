package engine

import "time"

// Content-token throughput: one-minute window, floor of ten tokens.
// SlowOutput trips after 30s sustained under-floor or the 3rd under-floor episode (D2 o4).
// See README, "Content-token throughput".
const (
	outputTokensPerMinuteFloor   = 10
	outputRateWindow             = time.Minute
	outputRateWindowSeconds      = 60
	outputUnderFloorGrace        = 30 * time.Second
	outputUnderFloorStrikesToTrip = 3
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

	underFloor      bool
	underFloorSince time.Time
	strikes         int
	tripped         bool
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
	// Finalize+evaluate before add so a boundary write cannot overwrite the
	// prior minute's slots before the under-floor reading is taken; evaluate
	// again after add so a recovering burst can clear under-floor (D2 o4).
	s.output.finalize(hostAt)
	s.output.evaluate(hostAt)
	s.output.add(hostAt, n)
	s.output.evaluate(hostAt)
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

// rateAt reports tokens in the trailing minute ending at at. ok is false until a full
// host-clock minute has elapsed since the first content token.
func (w *outputWindow) rateAt(at time.Time) (tokens int, ok bool) {
	if w.origin.IsZero() {
		return 0, false
	}
	elapsed := at.Sub(w.origin)
	if elapsed < outputRateWindow {
		return 0, false
	}
	endRel := int64(elapsed / time.Second)
	return w.tokensInMinuteEnding(endRel), true
}

// evaluate updates under-floor strike/grace state and may trip SlowOutput (D2 o4).
// While inside the minute after a finalize, the closed sample is the rate reading so a
// boundary write cannot false-trip; after that minute, the trailing window applies (silence).
func (w *outputWindow) evaluate(at time.Time) {
	if w.tripped || w.origin.IsZero() || at.Before(w.origin) {
		return
	}
	under, ok := w.underFloorReading(at)
	if !ok {
		return
	}
	switch {
	case under && !w.underFloor:
		w.underFloor = true
		if w.sampled && w.sample < outputTokensPerMinuteFloor && !w.closed.IsZero() && !at.Before(w.closed) {
			w.underFloorSince = w.closed
		} else {
			w.underFloorSince = at
		}
		w.strikes++
		if w.strikes >= outputUnderFloorStrikesToTrip {
			w.tripped = true
		}
		if !w.tripped && !w.underFloorSince.IsZero() && !at.Before(w.underFloorSince.Add(outputUnderFloorGrace)) {
			w.tripped = true
		}
	case under && w.underFloor:
		if !w.underFloorSince.IsZero() && !at.Before(w.underFloorSince.Add(outputUnderFloorGrace)) {
			w.tripped = true
		}
	case !under && w.underFloor:
		w.underFloor = false
		w.underFloorSince = time.Time{}
	}
}

func (w *outputWindow) underFloorReading(at time.Time) (under, ok bool) {
	tokens, rateOK := w.rateAt(at)
	if rateOK && tokens >= outputTokensPerMinuteFloor {
		return false, true
	}
	if w.sampled && !w.closed.IsZero() && at.Before(w.closed.Add(outputRateWindow)) {
		return w.sample < outputTokensPerMinuteFloor, true
	}
	if !rateOK {
		return false, false
	}
	return tokens < outputTokensPerMinuteFloor, true
}

func (w *outputWindow) slow() bool {
	return w.tripped
}

// underFloorTripAt is when a sustained under-floor episode would trip if still under; zero if clear or already tripped.
func (w *outputWindow) underFloorTripAt() time.Time {
	if w.tripped || !w.underFloor || w.underFloorSince.IsZero() {
		return time.Time{}
	}
	return w.underFloorSince.Add(outputUnderFloorGrace)
}
