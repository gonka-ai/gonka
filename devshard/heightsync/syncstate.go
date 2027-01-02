package heightsync

import (
	"context"

	"common/chainoracle/blocks"
	"devshard/types"
)

type staleChecker interface{ Stale() bool }

func oracleStale(oracle blocks.BlockOracle) bool {
	if so, ok := oracle.(staleChecker); ok {
		return so.Stale()
	}
	return false
}

// See devshard/docs/height-sync-implementation.md#sync-state-and-sync-vector.
func EvaluateSyncState(ctx context.Context, oracle blocks.BlockOracle, hRef uint64, cfg HeartbeatConfig) types.SyncState {
	cfg = cfg.withDefaults()
	if oracle == nil {
		return types.SyncState_ORACLE_UNAVAILABLE
	}
	hdr, err := oracle.Latest(ctx)
	return evaluateSyncState(oracleStale(oracle), hdr, err, hRef, cfg)
}

func EvaluateSyncStateFromHeader(oracle blocks.BlockOracle, hdr *blocks.Header, latestErr error, hRef uint64, cfg HeartbeatConfig) types.SyncState {
	cfg = cfg.withDefaults()
	if oracle == nil {
		return types.SyncState_ORACLE_UNAVAILABLE
	}
	return evaluateSyncState(oracleStale(oracle), hdr, latestErr, hRef, cfg)
}

func evaluateSyncState(stale bool, hdr *blocks.Header, latestErr error, hRef uint64, cfg HeartbeatConfig) types.SyncState {
	if latestErr != nil || hdr == nil {
		return types.SyncState_ORACLE_UNAVAILABLE
	}
	if stale {
		return types.SyncState_ORACLE_STALE
	}
	if hRef == 0 {
		return types.SyncState_SYNCED
	}
	local := uint64(hdr.Height)
	var delta uint64
	if hRef > local {
		delta = hRef - local
	} else {
		delta = local - hRef
	}
	if delta > cfg.DeltaBlocks {
		return types.SyncState_CATCHING_UP
	}
	return types.SyncState_SYNCED
}
