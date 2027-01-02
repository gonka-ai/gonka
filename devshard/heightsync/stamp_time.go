package heightsync

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"devshard/chainoracle/blocks/headertime"
)

var ErrStampTimeMismatch = errors.New("height-sync stamp time disagrees with the local header map")

type StoredStampTime interface {
	StoredAt(height uint64) (headertime.Record, bool)
}

// See devshard/docs/height-sync-implementation.md#stamp-time-never-blocks-or-fetches.
func ResolveObservedTimeMs(src StoredStampTime, height uint64, stampHash []byte, candidate int64) (int64, error) {
	if height == 0 || src == nil {
		return candidate, nil
	}
	row, ok := src.StoredAt(height)
	if !ok || row.TimeMs <= 0 {
		return candidate, nil
	}
	if len(stampHash) > 0 && len(row.Hash) > 0 && !bytes.Equal(stampHash, row.Hash) {
		return candidate, nil
	}
	if candidate > 0 && candidate != row.TimeMs {
		return 0, fmt.Errorf("%w: height %d map=%d stamp=%d", ErrStampTimeMismatch, height, row.TimeMs, candidate)
	}
	return row.TimeMs, nil
}

func HeaderTimeMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	ms := t.UnixMilli()
	if ms <= 0 {
		return 0
	}
	return ms
}
