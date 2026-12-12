package types

import sdk "github.com/cosmos/cosmos-sdk/types"

// The ante decorator reads the epoch base record for every MsgSubmitDealerPart
// and MsgSubmitVerificationVector. The handler of the same message can reuse
// that read. Each entry is taken once, so a later message of the tx reads the
// store and sees what earlier handlers wrote.
type epochBaseCacheKey struct{}

type epochBaseCache map[uint64]EpochBLSData

// WithEpochBaseCache attaches an empty per-tx cache of epoch base records.
func WithEpochBaseCache(ctx sdk.Context) sdk.Context {
	return ctx.WithValue(epochBaseCacheKey{}, epochBaseCache{})
}

// CacheEpochBase stores a base record the ante check has just read.
func CacheEpochBase(ctx sdk.Context, data EpochBLSData) {
	if c, ok := ctx.Value(epochBaseCacheKey{}).(epochBaseCache); ok {
		c[data.EpochId] = data
	}
}

// TakeEpochBase returns and drops the base record cached for epochID.
func TakeEpochBase(ctx sdk.Context, epochID uint64) (EpochBLSData, bool) {
	c, ok := ctx.Value(epochBaseCacheKey{}).(epochBaseCache)
	if !ok {
		return EpochBLSData{}, false
	}
	data, ok := c[epochID]
	delete(c, epochID)
	return data, ok
}
