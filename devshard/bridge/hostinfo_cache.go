package bridge

import (
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const DefaultHostInfoCacheTTL = time.Minute

const maxHostInfoCacheEntries = 4096

type hostInfoCacheEntry struct {
	info      *HostInfo
	err       error
	expiresAt time.Time
}

// See README.md, "Host information cache".
type CachingHostInfoBridge struct {
	MainnetBridge
	ttl    time.Duration
	now    func() time.Time
	mu     sync.Mutex
	byAddr map[string]hostInfoCacheEntry
	flight singleflight.Group
}

func NewCachingHostInfo(inner MainnetBridge) *CachingHostInfoBridge {
	return &CachingHostInfoBridge{
		MainnetBridge: inner,
		ttl:           DefaultHostInfoCacheTTL,
		now:           time.Now,
		byAddr:        make(map[string]hostInfoCacheEntry),
	}
}

func (b *CachingHostInfoBridge) clock() time.Time {
	if b == nil || b.now == nil {
		return time.Now()
	}
	return b.now()
}

func (b *CachingHostInfoBridge) GetHostInfo(address string) (*HostInfo, error) {
	if info, err, ok := b.cached(address); ok {
		return info, err
	}
	v, err, _ := b.flight.Do(address, func() (any, error) {
		if info, err, ok := b.cached(address); ok {
			return info, err
		}
		info, err := b.MainnetBridge.GetHostInfo(address)
		if err != nil && !errors.Is(err, ErrParticipantNotFound) {
			return info, err
		}
		now := b.clock()
		b.mu.Lock()
		defer b.mu.Unlock()
		b.evictLocked(now)
		b.byAddr[address] = hostInfoCacheEntry{
			info:      cloneHostInfo(info),
			err:       err,
			expiresAt: now.Add(b.ttl),
		}
		return info, err
	})
	info, _ := v.(*HostInfo)
	return cloneHostInfo(info), err
}

func (b *CachingHostInfoBridge) cached(address string) (*HostInfo, error, bool) {
	now := b.clock()
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.byAddr[address]
	if !ok || !now.Before(e.expiresAt) {
		return nil, nil, false
	}
	return cloneHostInfo(e.info), e.err, true
}

func (b *CachingHostInfoBridge) evictLocked(now time.Time) {
	for addr, e := range b.byAddr {
		if !now.Before(e.expiresAt) {
			delete(b.byAddr, addr)
		}
	}
	if len(b.byAddr) < maxHostInfoCacheEntries {
		return
	}
	for addr := range b.byAddr {
		delete(b.byAddr, addr)
		if len(b.byAddr) < maxHostInfoCacheEntries {
			return
		}
	}
}

func cloneHostInfo(h *HostInfo) *HostInfo {
	if h == nil {
		return nil
	}
	cp := *h
	return &cp
}
