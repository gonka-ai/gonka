package bridge

import (
	"log/slog"
	"time"

	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/storage"
)

type EscrowCacheStore interface {
	GetEscrowCache(escrowID string) (*storage.EscrowCacheInfo, error)
}

// See devshard/docs/devshardd.md#escrow-cache-fallback.
type CachingEscrowBridge struct {
	bridge.MainnetBridge
	store EscrowCacheStore
	log   *slog.Logger
	ttl   time.Duration
	now   func() time.Time
}

const DefaultEscrowCacheTTL = storage.EscrowCacheMaxAge

func NewCachingEscrowBridge(inner bridge.MainnetBridge, store EscrowCacheStore, log *slog.Logger) *CachingEscrowBridge {
	if log == nil {
		log = slog.Default()
	}
	return &CachingEscrowBridge{
		MainnetBridge: inner,
		store:         store,
		log:           log,
		ttl:           DefaultEscrowCacheTTL,
		now:           time.Now,
	}
}

func (b *CachingEscrowBridge) GetEscrow(escrowID string) (*bridge.EscrowInfo, error) {
	if err := devshardpkg.ValidateEscrowID(escrowID); err != nil {
		return nil, err
	}
	info, err := b.MainnetBridge.GetEscrow(escrowID)
	if err == nil {
		return info, nil
	}
	if b.store == nil {
		return nil, err
	}
	cached, cacheErr := b.store.GetEscrowCache(escrowID)
	if cacheErr != nil || cached == nil {
		return nil, err
	}
	if age, stale := b.staleness(cached); stale {
		b.log.Warn("escrow: warm cache row too old to stand in for chain, refusing fallback",
			"escrow_id", escrowID, "age", age, "ttl", b.ttl, "live_err", err)
		return nil, err
	}
	b.log.Info("escrow: serving from long-poll warm cache (live fetch failed)",
		"escrow_id", escrowID, "live_err", err)
	return EscrowInfoFromCache(cached), nil
}

func (b *CachingEscrowBridge) staleness(cached *storage.EscrowCacheInfo) (time.Duration, bool) {
	if b.ttl <= 0 {
		return 0, false
	}
	if cached.CachedAt <= 0 {
		return 0, true
	}
	age := b.clock().Sub(time.Unix(cached.CachedAt, 0))
	return age, age > b.ttl
}

func (b *CachingEscrowBridge) clock() time.Time {
	if b.now == nil {
		return time.Now()
	}
	return b.now()
}

// See devshard/docs/devshardd.md#escrow-cache-fallback.
func EscrowCacheFromInfo(e *bridge.EscrowInfo) storage.EscrowCacheInfo {
	return storage.EscrowCacheInfo{
		EscrowID:                  e.EscrowID,
		Amount:                    e.Amount,
		CreatorAddress:            e.CreatorAddress,
		AppHash:                   e.AppHash,
		Slots:                     e.Slots,
		TokenPrice:                e.TokenPrice,
		CreateDevshardFee:         e.CreateDevshardFee,
		FeePerNonce:               e.FeePerNonce,
		InferenceSealGraceNonces:  e.InferenceSealGraceNonces,
		InferenceSealGraceSeconds: e.InferenceSealGraceSeconds,
		AutoSealEveryNNonces:      e.AutoSealEveryNNonces,
		ValidationRate:            e.ValidationRate,
		VoteThresholdFactor:       e.VoteThresholdFactor,
		RefusalTimeout:            e.RefusalTimeout,
		ExecutionTimeout:          e.ExecutionTimeout,
		HeightsyncTimeoutClock:    e.HeightsyncTimeoutClock,
		ChatFrameJoin:             e.ChatFrameJoin,
		ChatFrameSignEvery:        e.ChatFrameSignEvery,
		EpochID:                   e.EpochID,
	}
}

// See devshard/docs/devshardd.md#escrow-cache-fallback.
func EscrowInfoFromCache(c *storage.EscrowCacheInfo) *bridge.EscrowInfo {
	return &bridge.EscrowInfo{
		EscrowID:                  c.EscrowID,
		Amount:                    c.Amount,
		CreatorAddress:            c.CreatorAddress,
		AppHash:                   c.AppHash,
		Slots:                     c.Slots,
		TokenPrice:                c.TokenPrice,
		CreateDevshardFee:         c.CreateDevshardFee,
		FeePerNonce:               c.FeePerNonce,
		InferenceSealGraceNonces:  c.InferenceSealGraceNonces,
		InferenceSealGraceSeconds: c.InferenceSealGraceSeconds,
		AutoSealEveryNNonces:      c.AutoSealEveryNNonces,
		ValidationRate:            c.ValidationRate,
		VoteThresholdFactor:       c.VoteThresholdFactor,
		RefusalTimeout:            c.RefusalTimeout,
		ExecutionTimeout:          c.ExecutionTimeout,
		HeightsyncTimeoutClock:    c.HeightsyncTimeoutClock,
		ChatFrameJoin:             c.ChatFrameJoin,
		ChatFrameSignEvery:        c.ChatFrameSignEvery,
		EpochID:                   c.EpochID,
	}
}
