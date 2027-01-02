package engine

import (
	"sync"
	"time"
)

type streamStep struct {
	content  bool
	progress bool
	final    bool
	logprobs bool
}

func stepOf(facts chunkFacts, done bool) streamStep {
	return streamStep{
		content:  facts.Content,
		progress: facts.Content || facts.ContentEvents > 0 || facts.LogprobTokens > 0,
		final:    done || facts.Error || facts.FinishReason != "",
		logprobs: facts.LogprobTokens > 0,
	}
}

type progressMeter struct {
	mu                sync.Mutex
	generating        func() bool
	silentSince       time.Time
	enteredAt         time.Time
	longest           time.Duration
	silentBeganInPoC  bool
	longestBeganInPoC bool
	sawLogprobs       bool
	ended             bool
}

type silenceReading struct {
	longest     time.Duration
	beganInPoC  bool
	sawLogprobs bool
}

func (m *progressMeter) observe(now time.Time, step streamStep) {
	if m == nil {
		return
	}
	beginsInPoC := step.progress && m.generating()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ended {
		return
	}
	m.sawLogprobs = m.sawLogprobs || step.logprobs
	if m.silentSince.IsZero() {
		if !step.content {
			m.ended = step.final
			return
		}
		m.silentSince = now
		m.silentBeganInPoC = beginsInPoC
	}
	if step.progress {
		m.keepLongestLocked(now)
		m.silentSince = now
		m.silentBeganInPoC = beginsInPoC
	}
	if step.final {
		m.stopLocked(now)
	}
}

func (m *progressMeter) enter(now time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enteredAt = now
}

func (m *progressMeter) leave(now time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.enteredAt.IsZero() {
		return
	}
	held := max(now.Sub(m.enteredAt), 0)
	m.enteredAt = time.Time{}
	if !m.ended && !m.silentSince.IsZero() {
		m.silentSince = m.silentSince.Add(held)
	}
}

func (m *progressMeter) end(now time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked(now)
}

func (m *progressMeter) read(now time.Time) silenceReading {
	m.mu.Lock()
	defer m.mu.Unlock()
	longest, beganInPoC := m.longestLocked(now)
	return silenceReading{longest: longest, beganInPoC: beganInPoC, sawLogprobs: m.sawLogprobs}
}

func (m *progressMeter) due(now time.Time, threshold time.Duration) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.silentSince.IsZero():
		return time.Time{}
	case m.longest >= threshold:
		return m.silentSince
	case m.ended:
		return time.Time{}
	case m.enteredAt.IsZero():
		return m.silentSince.Add(threshold)
	}
	silent := m.enteredAt.Sub(m.silentSince)
	if silent >= threshold {
		return m.silentSince
	}
	return now.Add(max(threshold-silent, minimumStallRecheck))
}

func (m *progressMeter) stopLocked(now time.Time) {
	m.keepLongestLocked(now)
	m.ended = true
}

func (m *progressMeter) hostNow(now time.Time) time.Time {
	if !m.enteredAt.IsZero() && m.enteredAt.Before(now) {
		return m.enteredAt
	}
	return now
}

func (m *progressMeter) keepLongestLocked(now time.Time) {
	m.longest, m.longestBeganInPoC = m.longestLocked(now)
}

func (m *progressMeter) longestLocked(now time.Time) (time.Duration, bool) {
	if !m.ended && !m.silentSince.IsZero() {
		if silent := m.hostNow(now).Sub(m.silentSince); silent > m.longest {
			return silent, m.silentBeganInPoC
		}
	}
	return m.longest, m.longestBeganInPoC
}
