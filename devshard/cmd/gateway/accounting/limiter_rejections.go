package accounting

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// ModelLimiterRejections is what the gateway's own limiter turned away for one model in one epoch, counted per reason. See docs/accounting.md, "Limiter rejections".
type ModelLimiterRejections struct {
	Model   string            `json:"model"`
	Reasons map[string]uint64 `json:"reasons"`
}

// PersistedLimiterRejection is one stored counter of the limiter's rejections.
type PersistedLimiterRejection struct {
	EpochIndex uint64 `json:"epoch_index"`
	Model      string `json:"model"`
	Reason     string `json:"reason"`
	Count      uint64 `json:"count"`
}

const (
	epochUnreported uint64 = 0
	allEpochs       uint64 = 0
)

// AllModels as a model filter matches every model.
const AllModels = ""

type limiterRejectionKey struct {
	epoch  uint64
	model  string
	reason string
}

// RecordLimiterRejection counts one refusal of the gateway's own limiter against its epoch; one before the chain reported an epoch has none to count against and is dropped.
func (b *Book) RecordLimiterRejection(epoch uint64, model, reason string) {
	if b == nil || epoch == epochUnreported {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limiterRejections[limiterRejectionKey{epoch: epoch, model: model, reason: reason}]++
	b.rejectionsUnsaved = true
}

// LimiterRejectionsFor is one epoch's refusals of the gateway's own limiter, counted per reason; AllModels sums every model, and a nil book has no count to give.
func (b *Book) LimiterRejectionsFor(epoch uint64, model string) map[string]uint64 {
	if b == nil {
		return nil
	}
	counts := make(map[string]uint64)
	if epoch == epochUnreported {
		return counts
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, entry := range b.limiterRejectionsByModel(QueryFilter{EpochIndex: epoch, Model: model})[epoch] {
		for reason, count := range entry.Reasons {
			counts[reason] += count
		}
	}
	return counts
}

func (b *Book) persistedLimiterRejectionsLocked() []PersistedLimiterRejection {
	stored := make([]PersistedLimiterRejection, 0, len(b.limiterRejections))
	for key, count := range b.limiterRejections {
		stored = append(stored, PersistedLimiterRejection{EpochIndex: key.epoch, Model: key.model, Reason: key.reason, Count: count})
	}
	slices.SortFunc(stored, func(left, right PersistedLimiterRejection) int {
		return cmp.Or(
			cmp.Compare(left.EpochIndex, right.EpochIndex),
			strings.Compare(left.Model, right.Model),
			strings.Compare(left.Reason, right.Reason),
		)
	})
	return stored
}

func (b *Book) restoreLimiterRejectionsLocked(stored []PersistedLimiterRejection) {
	b.limiterRejections = make(map[limiterRejectionKey]uint64, len(stored))
	for _, rejection := range stored {
		b.limiterRejections[limiterRejectionKey{epoch: rejection.EpochIndex, model: rejection.Model, reason: rejection.Reason}] += rejection.Count
	}
}

func (b *Book) dropLimiterRejectionsLocked(drop func(epoch uint64) bool) {
	for key := range b.limiterRejections {
		if drop(key.epoch) {
			delete(b.limiterRejections, key)
			b.rejectionsUnsaved = true
		}
	}
}

func (b *Book) limiterRejectionsByModel(filter QueryFilter) map[uint64][]ModelLimiterRejections {
	entries := make(map[uint64]map[string]*ModelLimiterRejections)
	for key, count := range b.limiterRejections {
		if (filter.EpochIndex != allEpochs && key.epoch != filter.EpochIndex) || (filter.Model != AllModels && key.model != filter.Model) {
			continue
		}
		if entries[key.epoch] == nil {
			entries[key.epoch] = make(map[string]*ModelLimiterRejections)
		}
		entry, known := entries[key.epoch][key.model]
		if !known {
			entry = &ModelLimiterRejections{Model: key.model, Reasons: make(map[string]uint64)}
			entries[key.epoch][key.model] = entry
		}
		entry.Reasons[key.reason] += count
	}
	byEpoch := make(map[uint64][]ModelLimiterRejections, len(entries))
	for epoch, models := range entries {
		for _, model := range slices.Sorted(maps.Keys(models)) {
			byEpoch[epoch] = append(byEpoch[epoch], *models[model])
		}
	}
	return byEpoch
}
