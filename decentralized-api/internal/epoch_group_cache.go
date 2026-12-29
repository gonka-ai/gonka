package internal

import (
	"common/logging"
	"context"
	"decentralized-api/cosmosclient"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/productscience/inference/x/inference/types"
	"golang.org/x/sync/singleflight"
)

// EpochModelThreshold is a per-model inference validation threshold for an epoch,
// encoded as Value * 10^Exponent (cosmos LegacyDec coefficient/exponent).
type EpochModelThreshold struct {
	ModelID  string
	Value    int64
	Exponent int32
}

const (
	cachedEpochSpan   = 2
	epochFetchTimeout = 30 * time.Second
	// maxEpochFetches caps concurrent chain queries so a hung chain plus the warm
	// loop cannot accumulate outstanding fetches without bound.
	maxEpochFetches = 6
	// epochFetchAbandon reclaims a slot whose query is stuck despite cancellation,
	// so capacity recovers without a restart.
	epochFetchAbandon = time.Minute
	// maxAbandonedEpochFetches caps stuck queries whose slot was reclaimed, so a
	// chain that ignores cancellation cannot accumulate queries without bound.
	maxAbandonedEpochFetches = 64
)

// ErrEpochFetchTimeout is returned when the chain did not answer an epoch group query in time.
var ErrEpochFetchTimeout = errors.New("epoch group data query timed out")

type cachedEpochData struct {
	data       *types.EpochGroupData
	addressSet map[string]struct{} // O(1) lookup for active participants
}

type EpochGroupDataCache struct {
	mu sync.RWMutex

	// Legacy single-epoch cache for GetCurrentEpochGroupData
	cachedEpochIndex uint64
	cachedGroupData  *types.EpochGroupData

	// Multi-epoch cache for GetEpochGroupData
	epochCache map[uint64]*cachedEpochData
	fetches    singleflight.Group
	fetchSlots chan struct{} // bounds concurrent chain queries
	abandoned  atomic.Int64  // stuck queries whose slot was reclaimed

	recorder cosmosclient.CosmosMessageClient
}

func NewEpochGroupDataCache(recorder cosmosclient.CosmosMessageClient) *EpochGroupDataCache {
	return &EpochGroupDataCache{
		recorder:   recorder,
		epochCache: make(map[uint64]*cachedEpochData),
		fetchSlots: make(chan struct{}, maxEpochFetches),
	}
}

func (c *EpochGroupDataCache) GetCurrentEpochGroupData(currentEpochIndex uint64) (*types.EpochGroupData, error) {
	c.mu.RLock()
	if c.cachedGroupData != nil && c.cachedEpochIndex == currentEpochIndex {
		defer c.mu.RUnlock()
		return c.cachedGroupData, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.cachedGroupData != nil && c.cachedEpochIndex == currentEpochIndex {
		return c.cachedGroupData, nil
	}

	logging.Info("Fetching new epoch group data", types.Config,
		"cachedEpochIndex", c.cachedEpochIndex, "currentEpochIndex", currentEpochIndex)

	queryClient := c.recorder.NewInferenceQueryClient()
	req := &types.QueryCurrentEpochGroupDataRequest{}
	resp, err := queryClient.CurrentEpochGroupData(context.Background(), req)
	if err != nil {
		logging.Warn("Failed to query current epoch group data", types.Config, "error", err)
		return nil, err
	}

	c.cachedEpochIndex = currentEpochIndex
	c.cachedGroupData = &resp.EpochGroupData

	logging.Info("Updated epoch group data cache", types.Config,
		"epochIndex", currentEpochIndex,
		"validationWeights", len(resp.EpochGroupData.ValidationWeights))

	return c.cachedGroupData, nil
}

// GetEpochGroupData returns epoch group data, querying the chain on a cache miss.
// An empty member set is never cached: members may not be assigned yet at epoch start.
func (c *EpochGroupDataCache) GetEpochGroupData(ctx context.Context, epochIndex uint64) (*types.EpochGroupData, error) {
	c.mu.RLock()
	if cached, ok := c.epochCache[epochIndex]; ok && len(cached.addressSet) > 0 {
		c.mu.RUnlock()
		return cached.data, nil
	}
	c.mu.RUnlock()

	key := strconv.FormatUint(epochIndex, 10)
	result := c.fetches.DoChan(key, func() (interface{}, error) {
		// Cap concurrent queries; a stuck one's slot is reclaimed after
		// epochFetchAbandon so the warm loop cannot pile up fetches without bound.
		hold, ok := c.acquireFetchSlot()
		if !ok {
			return nil, ErrEpochFetchTimeout
		}
		defer hold.release()
		qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), epochFetchTimeout)
		defer cancel()
		return c.fetchEpochGroupData(qctx, epochIndex)
	})
	timeout := time.NewTimer(epochFetchTimeout)
	defer timeout.Stop()
	select {
	case res := <-result:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*types.EpochGroupData), nil
	case <-timeout.C:
		// A hung query must not block later attempts for this epoch.
		c.fetches.Forget(key)
		return nil, fmt.Errorf("epoch group data epoch=%d: %w", epochIndex, ErrEpochFetchTimeout)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// epochFetchHold owns one fetch slot and frees it when the query returns, or
// after epochFetchAbandon if the query is stuck, whichever comes first.
type epochFetchHold struct {
	cache     *EpochGroupDataCache
	timer     *time.Timer
	mu        sync.Mutex
	released  bool
	abandoned bool
}

func (c *EpochGroupDataCache) acquireFetchSlot() (*epochFetchHold, bool) {
	select {
	case c.fetchSlots <- struct{}{}:
	default:
		return nil, false
	}
	h := &epochFetchHold{cache: c}
	h.mu.Lock()
	h.timer = time.AfterFunc(epochFetchAbandon, h.abandon)
	h.mu.Unlock()
	return h, true
}

// abandon frees a stuck query's slot so fetches recover, but only while fewer than
// maxAbandonedEpochFetches are outstanding; otherwise it holds the slot and retries,
// bounding the queries a cancellation-ignoring chain can accumulate.
func (h *epochFetchHold) abandon() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return
	}
	if h.cache.abandoned.Add(1) > maxAbandonedEpochFetches {
		h.cache.abandoned.Add(-1)
		h.timer.Reset(epochFetchAbandon)
		return
	}
	h.released, h.abandoned = true, true
	<-h.cache.fetchSlots
}

func (h *epochFetchHold) release() {
	h.timer.Stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.released {
		h.released = true
		<-h.cache.fetchSlots
	}
	if h.abandoned {
		h.abandoned = false
		h.cache.abandoned.Add(-1)
	}
}

func (c *EpochGroupDataCache) fetchEpochGroupData(ctx context.Context, epochIndex uint64) (*types.EpochGroupData, error) {
	logging.Debug("Fetching epoch group data", types.Config, "epochIndex", epochIndex)

	queryClient := c.recorder.NewInferenceQueryClient()
	resp, err := queryClient.EpochGroupData(ctx, &types.QueryGetEpochGroupDataRequest{
		EpochIndex: epochIndex,
	})
	if err != nil {
		return nil, err
	}

	// Build address set for O(1) lookups
	addressSet := make(map[string]struct{}, len(resp.EpochGroupData.ValidationWeights))
	for _, vw := range resp.EpochGroupData.ValidationWeights {
		addressSet[vw.MemberAddress] = struct{}{}
	}

	// An empty member set is not authoritative and must not displace cached epochs.
	if len(addressSet) == 0 {
		return &resp.EpochGroupData, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.epochCache[epochIndex] = &cachedEpochData{
		data:       &resp.EpochGroupData,
		addressSet: addressSet,
	}
	c.pruneLocked()

	logging.Debug("Cached epoch group data", types.Config,
		"epochIndex", epochIndex,
		"participants", len(addressSet))

	return &resp.EpochGroupData, nil
}

// HasEpochMembers reports whether the member set of the epoch is cached.
func (c *EpochGroupDataCache) HasEpochMembers(epochIndex uint64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cached, ok := c.epochCache[epochIndex]
	return ok && len(cached.addressSet) > 0
}

// IsCachedActiveParticipant checks the cached epochs only and never queries the chain.
func (c *EpochGroupDataCache) IsCachedActiveParticipant(address string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, cached := range c.epochCache {
		if _, ok := cached.addressSet[address]; ok {
			return true
		}
	}
	return false
}

// LookupActiveParticipant answers from cache only. cached=false means the epoch's
// members are not loaded, and the caller must not fall back to a chain query.
func (c *EpochGroupDataCache) LookupActiveParticipant(epochIndex uint64, address string) (active, cached bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.epochCache[epochIndex]
	if !ok || len(e.addressSet) == 0 {
		return false, false
	}
	_, active = e.addressSet[address]
	return active, true
}

// IsActiveParticipant checks if address is active at given epoch.
func (c *EpochGroupDataCache) IsActiveParticipant(ctx context.Context, epochIndex uint64, address string) (bool, error) {
	c.mu.RLock()
	if cached, ok := c.epochCache[epochIndex]; ok && len(cached.addressSet) > 0 {
		_, exists := cached.addressSet[address]
		c.mu.RUnlock()
		return exists, nil
	}
	c.mu.RUnlock()

	// Cache miss: answer from the fetched data, which may be too old to stay cached.
	data, err := c.GetEpochGroupData(ctx, epochIndex)
	if err != nil {
		return false, err
	}
	for _, vw := range data.ValidationWeights {
		if vw.MemberAddress == address {
			return true, nil
		}
	}
	return false, nil
}

// GetModelValidationThresholds returns the per-model validation thresholds for
// the epoch's models. It reads the parent epoch group (cached) for the model
// list, then queries each model sub-group for its ModelSnapshot threshold.
// Intended to be called on epoch change (N+1 queries per epoch), so devshardd
// can read thresholds from the long-poll snapshot instead of querying chain.
func (c *EpochGroupDataCache) GetModelValidationThresholds(ctx context.Context, epochIndex uint64) ([]EpochModelThreshold, error) {
	parent, err := c.GetEpochGroupData(ctx, epochIndex)
	if err != nil {
		return nil, err
	}

	qc := c.recorder.NewInferenceQueryClient()
	out := make([]EpochModelThreshold, 0, len(parent.SubGroupModels))
	for _, model := range parent.SubGroupModels {
		resp, err := qc.EpochGroupData(ctx, &types.QueryGetEpochGroupDataRequest{
			EpochIndex: epochIndex,
			ModelId:    model,
		})
		if err != nil {
			return nil, fmt.Errorf("epoch group data epoch=%d model=%s: %w", epochIndex, model, err)
		}
		ms := resp.EpochGroupData.ModelSnapshot
		if ms == nil || ms.ValidationThreshold == nil {
			logging.Warn("model snapshot missing validation threshold", types.Config,
				"epoch", epochIndex, "model", model)
			continue
		}
		out = append(out, EpochModelThreshold{
			ModelID:  model,
			Value:    ms.ValidationThreshold.Value,
			Exponent: ms.ValidationThreshold.Exponent,
		})
	}
	return out, nil
}

// pruneLocked keeps the newest cached epoch and the cachedEpochSpan epochs before it.
func (c *EpochGroupDataCache) pruneLocked() {
	var newest uint64
	for epochId := range c.epochCache {
		if epochId > newest {
			newest = epochId
		}
	}
	for epochId := range c.epochCache {
		if epochId+cachedEpochSpan < newest {
			delete(c.epochCache, epochId)
			logging.Debug("Pruned old epoch from cache", types.Config, "epochId", epochId)
		}
	}
}
