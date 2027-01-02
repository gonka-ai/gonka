package state

import (
	"bytes"
	"time"

	"devshard/chainoracle/blocks/headertime"
	"devshard/types"
)

type HeaderTimeSource interface {
	HeaderTimeMs(height uint64, hash []byte) (int64, error)
}

type HeaderTimeWatch interface {
	Watch(fn func()) (cancel func())
}

type HeaderAckView interface {
	StoredHash(height uint64) ([]byte, bool)
	HostAckHash(height uint64) ([]byte, bool)
	NoteHostAck(height uint64, hash []byte)
}

var fallbackHeaderTimes HeaderTimeSource

func SetFallbackHeaderTimes(src HeaderTimeSource) {
	fallbackHeaderTimes = src
}

func (sm *StateMachine) VerifierNow() time.Time { return time.Now() }

func (sm *StateMachine) HasHeaderFeed() bool {
	if sm == nil {
		return false
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	_, ok := sm.storedHeadersLocked()
	return ok
}

func (sm *StateMachine) StampHeaderTime(height uint64, hash []byte) (int64, bool) {
	if sm == nil || height == 0 {
		return 0, false
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	src, ok := sm.storedHeadersLocked()
	if !ok {
		return 0, false
	}
	row, ok := src.StoredAt(height)
	if !ok || row.TimeMs <= 0 {
		return 0, false
	}
	if len(hash) > 0 && !bytes.Equal(row.Hash, hash) {
		return 0, false
	}
	return row.TimeMs, true
}

func (sm *StateMachine) TimeoutInterval(reason types.TimeoutReason) time.Duration {
	if sm == nil {
		return 0
	}
	seconds := sm.Config().RefusalTimeout
	if reason == types.TimeoutReason_TIMEOUT_REASON_EXECUTION {
		seconds = sm.Config().ExecutionTimeout
	}
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

type storedHeaderReader interface {
	StoredAt(height uint64) (headertime.Record, bool)
}

// See docs/state-machine.md, "Locking and hot-path reads".
func (sm *StateMachine) storedHeadersLocked() (storedHeaderReader, bool) {
	if sm == nil {
		return nil, false
	}
	src, ok := sm.headerTimes.(storedHeaderReader)
	if !ok || src == nil {
		return nil, false
	}
	return src, true
}

type headerCatchUp interface {
	EnsureFrom(height uint64)
}

func (sm *StateMachine) LowestUnfinishedStartHeight() uint64 {
	if sm == nil {
		return 0
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var lowest uint64
	for _, rec := range sm.state.Inferences {
		if rec == nil {
			continue
		}
		switch rec.Status {
		case types.StatusPending, types.StatusStarted, types.StatusChallenged:
		default:
			continue
		}
		if rec.StartedAtHeight == 0 {
			continue
		}
		if lowest == 0 || rec.StartedAtHeight < lowest {
			lowest = rec.StartedAtHeight
		}
	}
	return lowest
}

func (sm *StateMachine) WarmUnfinishedHeaders() {
	height := sm.LowestUnfinishedStartHeight()
	if height == 0 {
		return
	}
	sm.mu.RLock()
	src, ok := sm.headerTimes.(headerCatchUp)
	sm.mu.RUnlock()
	if !ok || src == nil {
		return
	}
	src.EnsureFrom(height)
}
