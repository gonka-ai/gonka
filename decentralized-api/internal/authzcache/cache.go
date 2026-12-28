package authzcache

import (
	"common/logging"
	"context"
	"decentralized-api/cosmosclient"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/productscience/inference/x/inference/types"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	authzCacheTTL      = 2 * time.Minute
	negativeCacheTTL   = 30 * time.Second
	maxCacheEntries    = 8192
	chainLookupTimeout = 10 * time.Second

	prioritySlots   = 16
	priorityWait    = 10 * time.Second
	priorityWaiters = 256
	otherSlots      = 4
	otherWait       = time.Second
	otherWaiters    = 64

	slotAbandonAfter  = time.Minute
	maxAbandonedSlots = 64
)

var (
	// ErrLookupBusy is returned when too many chain lookups are already in flight.
	ErrLookupBusy = errors.New("authz lookup capacity exceeded")
	// ErrLookupTimeout is returned when the chain did not answer a lookup in time.
	ErrLookupTimeout = errors.New("authz lookup timed out")
	// ErrScanFailed is a cached failure of the granter's grantee scan.
	ErrScanFailed = errors.New("authz grantee scan failed")
)

// SignerInfo holds address and pubkey for an authorized signer.
type SignerInfo struct {
	Address string
	PubKey  string
}

type cachedEntry struct {
	signers   []SignerInfo // all authorized signers (granter + grantees); empty for an unknown granter
	err       error        // failed grantee scan, replayed until expiresAt
	expiresAt time.Time
	granter   string
}

type lane struct {
	slots      chan struct{}
	wait       time.Duration
	maxWaiters int64
	waiters    atomic.Int64
}

func newLane(slots int, wait time.Duration, maxWaiters int64) *lane {
	return &lane{slots: make(chan struct{}, slots), wait: wait, maxWaiters: maxWaiters}
}

func (l *lane) acquire() bool {
	select {
	case l.slots <- struct{}{}:
		return true
	default:
	}
	if l.maxWaiters > 0 {
		if l.waiters.Add(1) > l.maxWaiters {
			l.waiters.Add(-1)
			return false
		}
		defer l.waiters.Add(-1)
	}
	wait := time.NewTimer(l.wait)
	defer wait.Stop()
	select {
	case l.slots <- struct{}{}:
		return true
	case <-wait.C:
		return false
	}
}

func (l *lane) release() { <-l.slots }

// AuthzCache caches authorized signers for granter addresses to avoid repeated chain queries.
// Keys are cached with TTL since authz grants can change.
type AuthzCache struct {
	mu            sync.RWMutex
	cache         map[string]*cachedEntry // "granterAddress|msgTypeUrl" -> entry
	inflight      map[string]*fetchState  // key -> newest running fetch; older ones must not publish
	recorder      cosmosclient.CosmosMessageClient
	lookups       singleflight.Group
	priorityLane  *lane
	otherLane     *lane
	lookupTimeout time.Duration
	abandonAfter  time.Duration
	abandoned     atomic.Int64
	isPriority    func(granterAddress string) bool
}

func NewAuthzCache(recorder cosmosclient.CosmosMessageClient) *AuthzCache {
	return &AuthzCache{
		cache:         make(map[string]*cachedEntry),
		inflight:      make(map[string]*fetchState),
		recorder:      recorder,
		priorityLane:  newLane(prioritySlots, priorityWait, priorityWaiters),
		otherLane:     newLane(otherSlots, otherWait, otherWaiters),
		lookupTimeout: chainLookupTimeout,
		abandonAfter:  slotAbandonAfter,
	}
}

// SetPriority marks granters that get their own lane and are never cached as unknown; it must not block.
func (c *AuthzCache) SetPriority(isPriority func(granterAddress string) bool) {
	c.isPriority = isPriority
}

// GetPubKeys returns all public keys authorized to sign on behalf of granterAddress.
// Includes granter's own key plus any grantee keys via authz.
// Results are cached with TTL.
func (c *AuthzCache) GetPubKeys(ctx context.Context, granterAddress, msgTypeUrl string) ([]string, error) {
	signers, err := c.getSigners(ctx, granterAddress, msgTypeUrl)
	if err != nil {
		return nil, err
	}

	pubkeys := make([]string, len(signers))
	for i, s := range signers {
		pubkeys[i] = s.PubKey
	}
	return pubkeys, nil
}

// GetPubKeyForSigner returns the pubkey for a specific signer address, if authorized.
// Returns empty string and no error if the signer is not authorized.
// This enables verifying signatures against a specific validator_signer_address.
func (c *AuthzCache) GetPubKeyForSigner(ctx context.Context, granterAddress, signerAddress, msgTypeUrl string) (string, error) {
	signers, err := c.getSigners(ctx, granterAddress, msgTypeUrl)
	if err != nil {
		return "", err
	}

	for _, s := range signers {
		if s.Address == signerAddress {
			return s.PubKey, nil
		}
	}

	return "", nil // not found, but not an error
}

// getSigners returns all authorized signers for the granter/msgType combination.
func (c *AuthzCache) getSigners(ctx context.Context, granterAddress, msgTypeUrl string) ([]SignerInfo, error) {
	cacheKey := granterAddress + "|" + msgTypeUrl

	if signers, ok, err := c.cached(cacheKey); ok {
		return signers, err
	}

	result := c.lookups.DoChan(cacheKey, func() (interface{}, error) {
		return c.fetchSigners(cacheKey, granterAddress, msgTypeUrl)
	})

	select {
	case res := <-result:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]SignerInfo), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *AuthzCache) cached(cacheKey string) ([]SignerInfo, bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.cache[cacheKey]
	if !ok || !time.Now().Before(entry.expiresAt) {
		return nil, false, nil
	}
	return entry.signers, true, entry.err
}

// scanRunning reports a query for the key that is still running on the node and not yet given up on.
func (c *AuthzCache) scanRunning(cacheKey string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	prev := c.inflight[cacheKey]
	return prev != nil && !prev.abandoned
}

type fetchResult struct {
	signers []SignerInfo
	err     error
}

func (c *AuthzCache) fetchSigners(cacheKey, granterAddress, msgTypeUrl string) ([]SignerInfo, error) {
	if signers, ok, err := c.cached(cacheKey); ok {
		return signers, err
	}
	if c.scanRunning(cacheKey) {
		return nil, ErrLookupBusy
	}

	priority := c.priority(granterAddress)
	lane := c.otherLane
	if priority {
		lane = c.priorityLane
	}
	if !lane.acquire() {
		return nil, ErrLookupBusy
	}

	// A new fetch supersedes an earlier hung one for this key, so a late
	// stale answer from the abandoned query cannot overwrite a fresher cache entry.
	state := &fetchState{}
	c.mu.Lock()
	if prev := c.inflight[cacheKey]; prev != nil {
		prev.superseded = true
	}
	c.inflight[cacheKey] = state
	c.mu.Unlock()

	// The chain client ignores deadlines: callers stop waiting, the query keeps its slot.
	hold := c.holdSlot(lane, granterAddress, state)
	done := make(chan fetchResult, 1)
	go func() {
		defer hold.finish()
		defer c.clearInflight(cacheKey, state)
		defer func() {
			if r := recover(); r != nil {
				done <- fetchResult{err: fmt.Errorf("authz lookup panic: %v", r)}
			}
		}()
		signers, ttl, err := c.queryChain(granterAddress, msgTypeUrl, priority)
		if err == nil {
			c.store(cacheKey, granterAddress, signers, nil, ttl, state)
		} else if ttl > 0 {
			logging.Warn("Authz grantee scan failed, cached", types.Validation,
				"granterAddress", granterAddress, "error", err)
			err = fmt.Errorf("%w: %v", ErrScanFailed, err)
			c.store(cacheKey, granterAddress, nil, err, ttl, state)
		}
		done <- fetchResult{signers: signers, err: err}
	}()

	timeout := time.NewTimer(c.lookupTimeout)
	defer timeout.Stop()
	select {
	case res := <-done:
		return res.signers, res.err
	case <-timeout.C:
		return nil, ErrLookupTimeout
	}
}

func (c *AuthzCache) priority(granterAddress string) (priority bool) {
	if c.isPriority == nil {
		return false
	}
	defer func() {
		if r := recover(); r != nil {
			priority = false
		}
	}()
	return c.isPriority(granterAddress)
}

// slotHold frees a lane slot when its query returns, or earlier if the query hangs.
type slotHold struct {
	cache     *AuthzCache
	lane      *lane
	state     *fetchState
	timer     *time.Timer
	mu        sync.Mutex
	released  bool
	abandoned bool
}

func (c *AuthzCache) holdSlot(l *lane, granterAddress string, state *fetchState) *slotHold {
	h := &slotHold{cache: c, lane: l, state: state}
	h.timer = time.AfterFunc(c.abandonAfter, func() { h.abandon(granterAddress) })
	return h
}

func (h *slotHold) abandon(granterAddress string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return
	}
	// The key may be retried from now on, even if the slot itself cannot be given back yet.
	h.cache.mu.Lock()
	h.state.abandoned = true
	h.cache.mu.Unlock()
	if h.cache.abandoned.Add(1) > maxAbandonedSlots {
		h.cache.abandoned.Add(-1)
		// Retry later: a one-shot timer would otherwise never reclaim this slot.
		h.timer.Reset(h.cache.abandonAfter)
		return
	}
	h.released, h.abandoned = true, true
	h.lane.release()
	logging.Error("Authz chain lookup is hung, slot released", types.Validation,
		"granterAddress", granterAddress, "hungLookups", h.cache.abandoned.Load())
}

func (h *slotHold) finish() {
	h.timer.Stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.released {
		h.released = true
		h.lane.release()
	}
	if h.abandoned {
		h.abandoned = false
		h.cache.abandoned.Add(-1)
	}
}

func (c *AuthzCache) queryChain(granterAddress, msgTypeUrl string, priority bool) ([]SignerInfo, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.lookupTimeout)
	defer cancel()

	logging.Debug("Fetching authz signers", types.Validation,
		"granterAddress", granterAddress, "msgTypeUrl", msgTypeUrl)

	queryClient := c.recorder.NewInferenceQueryClient()

	// Granter's own public key first: an unknown granter ends the lookup after one query.
	participant, err := queryClient.AccountByAddress(ctx, &types.QueryAccountByAddressRequest{
		Address: granterAddress,
	})
	if err != nil {
		if status.Code(err) == codes.NotFound && !priority {
			return []SignerInfo(nil), negativeCacheTTL, nil
		}
		return nil, 0, err
	}

	// Grantees (warm keys) for this message type
	grantees, err := queryClient.GranteesByMessageType(ctx, &types.QueryGranteesByMessageTypeRequest{
		GranterAddress: granterAddress,
		MessageTypeUrl: msgTypeUrl,
	})
	if err != nil {
		return nil, failedScanTTL(err), err
	}

	signers := make([]SignerInfo, 0, len(grantees.Grantees)+1)
	for _, grantee := range grantees.Grantees {
		signers = append(signers, SignerInfo{
			Address: grantee.Address,
			PubKey:  grantee.PubKey,
		})
	}
	signers = append(signers, SignerInfo{
		Address: granterAddress,
		PubKey:  participant.Pubkey,
	})

	logging.Debug("Fetched authz signers", types.Validation,
		"granterAddress", granterAddress, "count", len(signers))

	return signers, authzCacheTTL, nil
}

// failedScanTTL is non-zero only for a scan that ran out of query gas: the granter has too many grants,
// and that does not change within the TTL. Every other failure reaches this client as codes.Unknown
// and may be the node, so it is not cached.
func failedScanTTL(err error) time.Duration {
	if strings.Contains(err.Error(), "out of gas") {
		return authzCacheTTL
	}
	return 0
}

func (c *AuthzCache) store(cacheKey, granterAddress string, signers []SignerInfo, err error, ttl time.Duration, state *fetchState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, exists := c.cache[cacheKey]
	// A late answer from a superseded fetch may fill an empty key but never replaces a live entry.
	if state.superseded && exists && time.Now().Before(entry.expiresAt) {
		return
	}
	if !exists && len(c.cache) >= maxCacheEntries {
		c.evictLocked()
	}
	c.cache[cacheKey] = &cachedEntry{signers: signers, err: err, expiresAt: time.Now().Add(ttl), granter: granterAddress}
}

// clearInflight drops the key's fetch marker once its owning fetch ends.
func (c *AuthzCache) clearInflight(cacheKey string, state *fetchState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[cacheKey] == state {
		delete(c.inflight, cacheKey)
	}
}

// fetchState tracks one running chain fetch. abandoned is set once its slot was given up on;
// only then may a newer fetch for the key start, which marks this one superseded so its late answer is not cached.
type fetchState struct{ superseded, abandoned bool }

// evictLocked frees half of the cache: expired entries, then unknown granters, then non-priority signers,
// then non-priority failed scans (the costliest to redo), then any.
func (c *AuthzCache) evictLocked() {
	target := maxCacheEntries / 2
	now := time.Now()
	passes := []func(*cachedEntry) bool{
		func(e *cachedEntry) bool { return now.After(e.expiresAt) },
		func(e *cachedEntry) bool { return len(e.signers) == 0 && e.err == nil },
		func(e *cachedEntry) bool { return e.err == nil && !c.priority(e.granter) },
		func(e *cachedEntry) bool { return !c.priority(e.granter) },
		func(e *cachedEntry) bool { return true },
	}
	for i, evictable := range passes {
		for key, entry := range c.cache {
			if i > 0 && len(c.cache) <= target {
				return
			}
			if evictable(entry) {
				delete(c.cache, key)
			}
		}
	}
}
