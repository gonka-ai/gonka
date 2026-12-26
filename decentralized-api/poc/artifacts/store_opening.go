package artifacts

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// refusedStoreRetryInterval spaces the replays of a store that recovery refuses.
const refusedStoreRetryInterval = time.Minute

// storeOpening admits one open of a store at a time and keeps a refusal until retryAt.
type storeOpening struct {
	mu      sync.Mutex
	refusal error
	retryAt time.Time
}

func (m *ManagedArtifactStore) openingFor(key storeKey) *storeOpening {
	var opening *storeOpening
	m.withWriteLock(func() {
		opening = m.openings[key]
		if opening == nil {
			opening = &storeOpening{}
			m.openings[key] = opening
		}
	})
	return opening
}

// openOnce replays the files of a store for one caller while the others wait for its result.
// See proposals/poc/commitment-depth-growth.md.
func (m *ManagedArtifactStore) openOnce(key storeKey, forServing bool) (ArtifactStore, error) {
	opening := m.openingFor(key)
	opening.mu.Lock()
	defer opening.mu.Unlock()

	lookup := m.getCachedStore
	if forServing {
		lookup = m.getServableStore
	} else if err := m.requireActiveStage(key.stage); err != nil {
		return nil, err
	}
	if store, ok := lookup(key); ok {
		return store, nil
	}
	if opening.refusal != nil && time.Now().Before(opening.retryAt) {
		return nil, opening.refusal
	}

	opening.refusal = nil
	store, err := m.openStore(m.modelDir(key.stage, key.modelID))
	if err != nil {
		if errors.Is(err, errStoreRefused) {
			opening.refusal = err
			opening.retryAt = time.Now().Add(refusedStoreRetryInterval)
		}
		return nil, err
	}
	return m.registerStore(key, opening, store, forServing)
}

// registerStore adds an opened store to the active stage, or to the serving stores when a proof request opened it.
// It closes the store when nothing may use it: the stage was switched or pruned.
func (m *ManagedArtifactStore) registerStore(key storeKey, opening *storeOpening, store ArtifactStore, forServing bool) (ArtifactStore, error) {
	var err error
	m.withWriteLock(func() {
		switch {
		case m.openings[key] != opening:
			err = fmt.Errorf("%w: stage %d model %q", ErrStoreNotFound, key.stage, key.modelID)
		case m.activeStage == key.stage:
			m.stores[key] = store
		case forServing:
			m.serving[key] = store
		default:
			err = fmt.Errorf("%w: requested %d active %d", ErrStageNotActive, key.stage, m.activeStage)
		}
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}
