package heightsync

import (
	"sync"
	"time"
)

type CloseReadyView interface {
	Armed() (armed bool, armedAtHeight uint64)
	TimeoutEvidence() UserTimeoutEvidence
}

type UserTimeoutEvidence struct {
	Slot                  uint32
	LastSignalHeight      uint64
	ArmedAtHeight         uint64
	LastUserHeightClaim   uint64
	LastCompleteTurnStart uint64
	DegradedTurns         []uint64

	LastSignalAt time.Time
	ArmedAt      time.Time
	SilentFor    time.Duration
}

type ArmedInterval struct {
	ArmedAt        uint64
	DisarmedAt     uint64
	ArmedAtTime    time.Time
	DisarmedAtTime time.Time
	SilentFor      time.Duration
}

// See devshard/docs/height-sync-implementation.md#close-ready.
type CloseReady struct {
	mu sync.Mutex

	cfg  HeartbeatConfig
	slot uint32
	now  func() time.Time

	contacted             bool
	lastSignalAt          time.Time
	lastSignalHeight      uint64
	lastKnownHeight       uint64
	lastUserHeightClaim   uint64
	lastCompleteTurnStart uint64
	degradedTurns         []uint64

	armed         bool
	armedAt       time.Time
	armedAtHeight uint64
	intervals     []ArmedInterval

	forceArmed bool
}

func NewCloseReady(slot uint32, cfg HeartbeatConfig) *CloseReady {
	return &CloseReady{cfg: cfg.withDefaults(), slot: slot, now: time.Now}
}

func (c *CloseReady) SetClock(now func() time.Time) {
	if c == nil || now == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

func (c *CloseReady) NoteContact(hNow, userClaim uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	at := c.nowLocked()
	c.contacted = true
	if userClaim > c.lastUserHeightClaim {
		c.lastUserHeightClaim = userClaim
	}
	if hNow > c.lastKnownHeight {
		c.lastKnownHeight = hNow
	}
	if c.armed {
		c.intervals = append(c.intervals, ArmedInterval{
			ArmedAt:        c.armedAtHeight,
			DisarmedAt:     hNow,
			ArmedAtTime:    c.armedAt,
			DisarmedAtTime: at,
			SilentFor:      at.Sub(c.lastSignalAt),
		})
		c.armed = false
		c.armedAt = time.Time{}
		c.armedAtHeight = 0
	}
	c.lastSignalAt = at
	if hNow > c.lastSignalHeight {
		c.lastSignalHeight = hNow
	}
}

func (c *CloseReady) SetTurnContext(lastCompleteTurnStart uint64, degraded []uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastCompleteTurnStart = lastCompleteTurnStart
	c.degradedTurns = append([]uint64(nil), degraded...)
}

func (c *CloseReady) Evaluate(hNow uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if hNow > c.lastKnownHeight {
		c.lastKnownHeight = hNow
	}
	c.evaluateLocked()
}

func (c *CloseReady) evaluateLocked() {
	if c.forceArmed {
		c.armed = true
		if c.armedAt.IsZero() {
			c.armedAt = c.nowLocked()
		}
		if c.armedAtHeight == 0 {
			c.armedAtHeight = c.lastKnownHeight
		}
		return
	}
	if !c.contacted || c.armed {
		return
	}
	now := c.nowLocked()
	if now.Sub(c.lastSignalAt) > c.cfg.IdleTimeout {
		c.armed = true
		c.armedAt = now
		c.armedAtHeight = c.lastKnownHeight
	}
}

func (c *CloseReady) nowLocked() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now()
}

func (c *CloseReady) Armed() (bool, uint64) {
	if c == nil {
		return false, 0
	}
	c.mu.Lock()
	c.evaluateLocked()
	armed := c.armed
	at := c.armedAtHeight
	c.mu.Unlock()
	SetCloseReadyArmed(armed)
	return armed, at
}

func (c *CloseReady) SilentFor() time.Duration {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.contacted {
		return 0
	}
	return c.nowLocked().Sub(c.lastSignalAt)
}

func (c *CloseReady) TimeoutEvidence() UserTimeoutEvidence {
	if c == nil {
		return UserTimeoutEvidence{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evaluateLocked()
	var silent time.Duration
	if c.contacted {
		end := c.armedAt
		if end.IsZero() {
			end = c.nowLocked()
		}
		silent = end.Sub(c.lastSignalAt)
	}
	return UserTimeoutEvidence{
		Slot:                  c.slot,
		LastSignalHeight:      c.lastSignalHeight,
		ArmedAtHeight:         c.armedAtHeight,
		LastUserHeightClaim:   c.lastUserHeightClaim,
		LastCompleteTurnStart: c.lastCompleteTurnStart,
		DegradedTurns:         append([]uint64(nil), c.degradedTurns...),
		LastSignalAt:          c.lastSignalAt,
		ArmedAt:               c.armedAt,
		SilentFor:             silent,
	}
}

func (c *CloseReady) Intervals() []ArmedInterval {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ArmedInterval(nil), c.intervals...)
}

func (c *CloseReady) ForceArmed(armed bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forceArmed = armed
	if !armed {
		c.armed = false
		c.armedAt = time.Time{}
		c.armedAtHeight = 0
	}
}
