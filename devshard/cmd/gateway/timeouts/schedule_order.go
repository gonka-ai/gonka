package timeouts

import (
	"math"
	"time"
)

func readyBefore(a, b *entry) bool {
	if a.retry != b.retry {
		return !a.retry
	}
	if oa, ob := a.orderMs(), b.orderMs(); oa != ob {
		return oa < ob
	}
	if a.action.Nonce != b.action.Nonce {
		return a.action.Nonce < b.action.Nonce
	}
	if a.action.EscrowID != b.action.EscrowID {
		return a.action.EscrowID < b.action.EscrowID
	}
	return a.action.Kind < b.action.Kind
}

func floorBefore(a, b *entry) bool {
	if a.action.MarkMs != b.action.MarkMs {
		return a.action.MarkMs < b.action.MarkMs
	}
	if a.action.Nonce != b.action.Nonce {
		return a.action.Nonce < b.action.Nonce
	}
	return a.action.Kind < b.action.Kind
}

func entryIndex(e *entry) *int { return &e.index }

func millis(ms int64) time.Duration {
	if ms <= 0 {
		return 0
	}
	if ms > int64(time.Duration(math.MaxInt64)/time.Millisecond) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ms) * time.Millisecond
}
