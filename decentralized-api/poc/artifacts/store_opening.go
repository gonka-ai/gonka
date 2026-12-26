package artifacts

import (
	"errors"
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

	lookup, register := m.getCachedStore, m.putStoreIfAbsent
	if forServing {
		lookup, register = m.getServableStore, m.putServingIfAbsent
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

	registered, loaded, err := register(key, store)
	if err != nil || loaded {
		_ = store.Close()
	}
	return registered, err
}
