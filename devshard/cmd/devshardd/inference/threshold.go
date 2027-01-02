package inference

import (
	"context"
	"fmt"
	"sync"
	"time"

	commrc "common/runtimeconfig"
	commonvalidation "common/validation"
	"devshard/bridge"
)

type thresholdSnapshotSource interface {
	Snapshot() commrc.Snapshot
}

type ValidationThresholdResolver interface {
	Resolve(ctx context.Context, epochID uint64, model string) (float64, error)
}

const validationThresholdCacheTTL = 10 * time.Minute

type thresholdCacheKey struct {
	epochID uint64
	model   string
}

type thresholdCacheEntry struct {
	value     float64
	expiresAt time.Time
}

type snapshotThresholdResolver struct {
	source thresholdSnapshotSource
	bridge bridge.MainnetBridge
	ttl    time.Duration

	mu    sync.Mutex
	cache map[thresholdCacheKey]thresholdCacheEntry
}

func NewValidationThresholdResolver(source thresholdSnapshotSource, br bridge.MainnetBridge) ValidationThresholdResolver {
	return &snapshotThresholdResolver{
		source: source,
		bridge: br,
		ttl:    validationThresholdCacheTTL,
		cache:  make(map[thresholdCacheKey]thresholdCacheEntry),
	}
}

func (r *snapshotThresholdResolver) Resolve(ctx context.Context, epochID uint64, model string) (float64, error) {
	if r == nil {
		return 0, fmt.Errorf("validation threshold resolver is nil")
	}

	if r.source != nil {
		snap := r.source.Snapshot()
		if snap.CurrentEpochID == epochID {
			for _, t := range snap.ModelValidationThresholds {
				if t.ModelID == model {
					return commonvalidation.DecimalToFloat(t.Value, t.Exponent), nil
				}
			}
		}
	}

	return r.resolveFromBridge(epochID, model)
}

func (r *snapshotThresholdResolver) resolveFromBridge(epochID uint64, model string) (float64, error) {
	key := thresholdCacheKey{epochID: epochID, model: model}
	now := time.Now()

	r.mu.Lock()
	if entry, ok := r.cache[key]; ok && now.Before(entry.expiresAt) {
		value := entry.value
		r.mu.Unlock()
		return value, nil
	}
	r.mu.Unlock()

	if r.bridge == nil {
		return 0, fmt.Errorf("validation threshold missing for epoch %d model %s and no chain fallback", epochID, model)
	}

	dec, err := r.bridge.GetValidationThreshold(epochID, model)
	if err != nil {
		return 0, fmt.Errorf("fetch validation threshold epoch=%d model=%s: %w", epochID, model, err)
	}
	if dec == nil {
		return 0, fmt.Errorf("validation threshold missing for epoch %d model %s", epochID, model)
	}
	value := commonvalidation.DecimalToFloat(dec.Value, dec.Exponent)

	r.mu.Lock()
	r.cache[key] = thresholdCacheEntry{value: value, expiresAt: now.Add(r.ttl)}
	r.mu.Unlock()

	return value, nil
}
