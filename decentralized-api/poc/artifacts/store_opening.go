package artifacts

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// refusedStoreRetryInterval spaces the replays of a store that recovery refuses.
const refusedStoreRetryInterval = time.Minute

// storeOpening admits one open of a store at a time.
// It keeps a failure for the callers that waited for it and a refusal until a background retry succeeds.
type storeOpening struct {
	mu         sync.Mutex
	failure    error
	failedAt   time.Time
	refusal    error
	retryAt    time.Time
	isRetrying bool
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
// Callers of a refused store get the refusal at once, and its retry runs in the background.
// See proposals/poc/commitment-depth-growth.md.
func (m *ManagedArtifactStore) openOnce(key storeKey, forServing bool) (ArtifactStore, error) {
	askedAt := time.Now()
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
	if opening.refusal != nil {
		if !opening.isRetrying && !time.Now().Before(opening.retryAt) {
			opening.isRetrying = true
			go m.retryRefusedStore(key, opening, forServing)
		}
		return nil, opening.refusal
	}
	if !askedAt.After(opening.failedAt) {
		return nil, opening.failure
	}

	store, err := m.openStore(m.modelDir(key.stage, key.modelID))
	if err != nil {
		opening.failure, opening.failedAt = err, time.Now()
		if errors.Is(err, errStoreRefused) {
			opening.refusal, opening.retryAt = err, opening.failedAt.Add(refusedStoreRetryInterval)
		}
		return nil, err
	}
	return m.registerStore(key, opening, store, forServing)
}

// retryRefusedStore replays a refused store. Any error of the open keeps it refused for another interval.
func (m *ManagedArtifactStore) retryRefusedStore(key storeKey, opening *storeOpening, forServing bool) {
	store, err := m.openStore(m.modelDir(key.stage, key.modelID))
	if err == nil {
		_, _ = m.registerStore(key, opening, store, forServing)
	}

	opening.mu.Lock()
	defer opening.mu.Unlock()
	opening.isRetrying = false
	opening.refusal, opening.retryAt = err, time.Now().Add(refusedStoreRetryInterval)
}

// registerStore adds an opened store to the active stage, or to the serving stores when a proof request opened it.
// It closes the store when nothing may use it: the stage was switched or pruned, or the manager was closed.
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
